package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"
)

type RecoveryBackend interface {
	Owned(context.Context, string) ([]string, error)
}

func (s *Sandboxes) Recover(ctx context.Context, j *Journal, backend RecoveryBackend) error {
	if s.owner != "" && s.owner != j.owner {
		return errors.New("sandbox owner does not match state directory")
	}
	s.owner = j.owner
	j.metrics = &s.metrics
	entries, err := os.ReadDir(j.dir)
	if err != nil {
		return err
	}
	records, err := j.loadRecords(entries)
	if err != nil {
		return err
	}
	sandboxes, executions := records.sandboxes, records.executions
	logs, err := j.readEventLogs(entries, executions)
	if err != nil {
		return err
	}
	standbys, err := j.readStandbyIntents(entries, records.sandboxIDs, records.containers)
	if err != nil {
		return err
	}
	if len(sandboxes) > 0 {
		if err := j.syncDirectory(); err != nil {
			return fmt.Errorf("sync recovered manifests: %w", err)
		}
	}
	owned, err := backend.Owned(ctx, j.owner)
	if err != nil {
		return err
	}
	if err := s.openVolumes(j, entries); err != nil {
		return err
	}
	ownedSet := map[string]bool{}
	for _, id := range owned {
		ownedSet[id] = true
	}
	for _, value := range sandboxes {
		if !ownedSet[value.Container] && value.Sandbox.State != StatePending && value.VolumeCreatePhase != volumeDispatching && !strings.HasPrefix(value.Container, PendingVolumeCreatePrefix) {
			continue
		}
		for _, mount := range value.Sandbox.Mounts {
			if s.volumes == nil || s.volumes.records[mount.VolumeID].State != "ready" {
				return fmt.Errorf("recover sandbox %s: attached volume %s is missing or not ready", value.Sandbox.ID, mount.VolumeID)
			}
		}
	}
	s.journal = j
	s.jobs, _ = backend.(ReattachBackend)
	s.fingerprintKey = j.key
	slices.SortFunc(sandboxes, func(a, b storedSandbox) int { return a.Sandbox.CreatedAt.Compare(b.Sandbox.CreatedAt) })
	for _, value := range sandboxes {
		v := value.Sandbox
		opts, err := recoveredOptions(value)
		if err != nil {
			return errors.New("invalid recovered sandbox options")
		}
		if v.TimeoutSeconds != opts.timeoutSeconds || v.IdleTimeoutSeconds != opts.idleTimeoutSeconds {
			slog.WarnContext(ctx, "capped legacy sandbox durations", "sandbox_id", v.ID,
				"timeout_seconds", v.TimeoutSeconds, "idle_timeout_seconds", v.IdleTimeoutSeconds)
		}
		sb := &sandbox{id: v.ID, agentMode: v.AgentMode, protected: v.Protected, container: value.Container, opts: opts, createdAt: v.CreatedAt, state: v.State, killReason: v.KillReason, expiresAt: v.ExpiresAt, lastActivity: value.LastActivity, running: map[string]*execution{}, idempotency: map[string]*execution{}}
		unsafe := (value.HasTerminals && len(value.TerminalIDs) == 0) || v.Network == NetworkFiltered || sb.state == StatePending || sb.state == StateKilled
		items := executions[sb.id]
		slices.SortFunc(items, func(a, b storedExecution) int { return a.Execution.StartedAt.Compare(b.Execution.StartedAt) })
		for _, item := range items {
			v := item.Execution
			ex := &execution{id: v.ID, sandboxID: sb.id, command: v.Command, key: item.Key, envDigest: item.EnvDigest, envCount: item.EnvCount, stdinDigest: item.StdinDigest, timeoutMS: item.TimeoutMS, fingerprintKey: j.key, pid: v.PID, startedAt: v.StartedAt, finished: v.FinishedAt, state: v.State, exitCode: v.ExitCode, reason: v.TerminationReason, log: logs[sb.id+"-"+v.ID+".events"], done: make(chan struct{})}
			ex.log.metrics = &s.metrics
			s.metrics.retainedOutput.Add(int64(ex.log.retainedBytes()))
			if v.Cwd != nil {
				ex.cwd = *v.Cwd
			}
			s.bindExecutionPersistence(sb, ex)
			ex.recoveryToken = item.RecoveryToken
			ex.outputLost = item.OutputLost || (item.Version == 1 && v.State == ExecRunning)
			if v.State == ExecRunning {
				sb.running[ex.id] = ex
				unsafe = unsafe || !s.recoverRunning || s.jobs == nil || ex.recoveryToken == "" || ex.outputLost || sb.agentMode != "guest"
			} else {
				close(ex.done)
			}
			sb.executions = append(sb.executions, ex)
			if ex.key != "" {
				sb.idempotency[ex.key] = ex
			}
		}
		pendingVolume := sb.container == PendingVolumeCreatePrefix+sb.id || value.VolumeCreatePhase == volumeDispatching ||
			(len(opts.mounts) != 0 && sb.state == StatePending && sb.container == "" && value.VolumeCreatePhase == "")
		switch {
		case pendingVolume:
			sb.container = PendingVolumeCreatePrefix + sb.id
		case !ownedSet[sb.container]:
			unsafe = true
			sb.container = ""
		}
		pauseDue := false
		if !unsafe {
			live, err := s.backend.Liveness(ctx, sb.container)
			if err != nil {
				return err
			}
			unsafe = !live.Alive()
			if !unsafe {
				now := s.now()
				sb.restoreLifetimeLocked(live, now)
				if reason, due := sb.dueTimeout(now); due {
					if sb.timeoutAction(reason) == ActionKill {
						unsafe = true
						sb.killReason = &reason
					} else {
						pauseDue = true
					}
				}
			}
		}
		spec := ContainerSpec{Runtime: opts.runtime, Image: opts.image, MemoryMB: opts.memoryMB, PidsLimit: opts.pidsLimit, NanoCPUs: opts.nanoCPUs, Network: opts.network}
		if (!unsafe || pendingVolume) && len(opts.mounts) > 0 {
			access := volumeWritable
			if pendingVolume {
				access = volumeIdentity
			}
			spec.Mounts, err = s.volumes.bind(sb.id, opts.mounts, access)
			if err != nil {
				return fmt.Errorf("recover sandbox %s volume attachments: %w", sb.id, err)
			}
			unsafe = unsafe || sb.agentMode != "guest"
		}
		if !unsafe && sb.agentMode == "guest" {
			if restorer, ok := backend.(interface {
				RestoreGuest(context.Context, string, bool, string, []BindMount) error
			}); ok {
				if err := restorer.RestoreGuest(ctx, sb.container, sb.protected, sb.opts.runtime, spec.Mounts); err != nil {
					return err
				}
			}
		}
		if !unsafe && len(value.TerminalIDs) > 0 {
			sb.terminals = make(map[string]bool, len(value.TerminalIDs))
			for _, id := range value.TerminalIDs {
				sb.terminals[id] = true
			}
			if sb.state != StatePaused {
				unsafe = s.refreshTerminalsForRecovery(ctx, sb) != nil
				for _, running := range sb.terminals {
					unsafe = unsafe || running
				}
			}
		}
		if !unsafe {
			if adopter, ok := s.backend.(interface {
				Adopt(context.Context, string, ContainerSpec) error
			}); ok {
				unsafe = adopter.Adopt(ctx, sb.container, spec) != nil
			}
		}
		if !unsafe {
			safe, err := s.reconcileCompletedJobs(ctx, sb)
			if err != nil {
				return err
			}
			unsafe = !safe
		}
		if !unsafe && len(sb.running) != 0 {
			attached, err := s.reattachRunning(ctx, sb)
			if err != nil {
				return err
			}
			unsafe = !attached
		}
		if !unsafe && pauseDue {
			err := s.pauseLocked(ctx, sb, s.now())
			if err != nil && sb.state != StatePaused && !errors.Is(err, ErrNotFound) && ctx.Err() == nil {
				slog.WarnContext(ctx, "retrying unconfirmed pause during recovery", "sandbox_id", sb.id, "error_code", CodeOf(backendError(err)))
				err = s.pauseLocked(ctx, sb, s.now())
			}
			if err != nil && sb.state != StatePaused {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if !errors.Is(err, ErrNotFound) {
					slog.WarnContext(ctx, "will retry expired sandbox pause during reaping",
						"sandbox_id", sb.id, "error_code", CodeOf(backendError(err)), "error", backendError(err))
				} else {
					unsafe = true
				}
			}
		}
		if unsafe {
			sb.state = StateKilled
			sb.expiresAt = nil
			if sb.killReason == nil {
				sb.killReason = new(KillEvicted)
			}
		}
		if len(value.Env) == 0 {
			value.Env = nil
		}
		if !reflect.DeepEqual(value, sb.manifestLocked("")) {
			if err := s.saveSandboxLocked(sb); err != nil {
				return err
			}
		}
		if unsafe {
			if pendingVolume {
				err := s.resolveVolumeCreate(ctx, sb)
				pendingVolume = errors.Is(err, ErrCreateUnconfirmed)
				if err != nil && !pendingVolume {
					return fmt.Errorf("resolve sandbox %s during volume recovery: %w", sb.id, err)
				}
			}
			if pendingVolume {
				s.reservationLive[sb.id] = false
				s.retryIDs[sb.container] = removalRetry{sandboxID: sb.id}
				s.backend.(*PolicyBackend).allocations[sb.container] = spec
			} else {
				if sb.container != "" {
					if err := s.backend.Remove(ctx, sb.container); err != nil && !errors.Is(err, ErrNotFound) {
						return err
					}
				}
				s.volumes.release(sb.id)
			}
			for _, ex := range sb.running {
				delete(sb.running, ex.id)
				ex.recoveryToken = ""
				ex.log.markLost()
				outcome := ReasonUnknown
				if sb.killReason != nil && (*sb.killReason == KillTimeout || *sb.killReason == KillIdleTimeout) {
					outcome = ReasonTimeout
				}
				ex.finish(s.now(), -1, ExecOutcome{Reason: outcome})
			}
		} else {
			s.reservationLive[sb.id] = true
		}
		delete(ownedSet, sb.container)
		s.byID[sb.id] = sb
		s.order = append(s.order, sb)
	}
	for _, intent := range standbys {
		if err := s.restoreStandby(ctx, intent, ownedSet); err != nil {
			return fmt.Errorf("restore standby %s: %w", intent.SandboxID, err)
		}
	}
	for _, err := range RemoveContainers(ctx, s.backend, slices.Collect(maps.Keys(ownedSet))) {
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
	}
	if err := s.volumes.cleanIncomplete(true); err != nil {
		return err
	}
	s.prune()
	if err := s.durableReady(); err != nil {
		return err
	}
	for _, sb := range s.order {
		sb.mu.Lock()
		for _, ex := range sb.running {
			go s.run(context.WithoutCancel(ctx), sb, ex)
		}
		sb.mu.Unlock()
	}
	return nil
}

func (s *Sandboxes) DrainPersistent(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, shutdownBudget)
	defer cancel()
	var workers sync.WaitGroup
	defer workers.Wait()
	slots := make(chan struct{}, shutdownWorkers)
	for _, sb := range s.sandboxesInCreationOrder() {
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
			return
		}
		workers.Go(func() {
			defer func() { <-slots }()
			for !sb.mu.TryLock() {
				if !s.sleep(ctx, 10*time.Millisecond) {
					return
				}
			}
			var active []*execution
			for _, ex := range sb.running {
				active = append(active, ex)
			}
			if len(active) > 0 {
				_ = s.killLocked(sb, KillRequested)
			} else if sb.dirty {
				_ = s.saveSandboxLocked(sb)
			}
			container := sb.container
			sb.mu.Unlock()
			if len(active) > 0 && container != "" {
				_ = s.removeOrQueue(ctx, sb.id, container)
			}
			for _, ex := range active {
				s.waitDone(ctx, ex.done, BackendCallTimeout)
			}
		})
	}
}
