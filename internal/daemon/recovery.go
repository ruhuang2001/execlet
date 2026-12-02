package daemon

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

type RecoveryBackend interface {
	Owned(context.Context, string) ([]string, error)
}

type Journal struct {
	mu      sync.Mutex
	dir     string
	owner   string
	key     [32]byte
	lock    *os.File
	failure error
}

type storedSandbox struct {
	VolumeCreatePhase volumeCreatePhase `json:"volume_create_phase,omitempty"`
	TerminalIDs       []string          `json:"terminal_ids,omitempty"`
	HasTerminals      bool              `json:"has_terminals,omitzero"`
	Version           int               `json:"version"`
	Sandbox           Sandbox           `json:"sandbox"`
	Container         string            `json:"container"`
	Env               map[string]string `json:"env"`
	LastActivity      time.Time         `json:"last_activity"`
	Executions        []string          `json:"executions"`
}
type storedExecution struct {
	RecoveryToken string    `json:"recovery_token,omitempty"`
	OutputTail    bool      `json:"output_tail,omitzero"`
	Version       int       `json:"version"`
	Execution     Execution `json:"execution"`
	Key           string    `json:"key"`
	EnvDigest     [32]byte  `json:"env_digest"`
	EnvCount      int       `json:"env_count"`
	StdinDigest   [32]byte  `json:"stdin_digest"`
	TimeoutMS     *int64    `json:"timeout_ms"`
	Events        []Event   `json:"events"`
	OutputLost    bool      `json:"output_lost"`
}
type journalHeader struct {
	Version int      `json:"version"`
	Owner   string   `json:"owner"`
	Key     [32]byte `json:"fingerprint_key"`
}

func OpenJournal(dir, owner string) (*Journal, error) {
	if owner == "" {
		return nil, errors.New("recovery requires a stable owner")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
		return nil, errors.New("state directory must be a private directory (0700)")
	}
	lock, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, err
	}
	lockInfo, err := lock.Stat()
	if err != nil || !lockInfo.Mode().IsRegular() || lockInfo.Mode().Perm()&0o077 != 0 {
		_ = lock.Close()
		return nil, errors.New("state lock must be a private regular file")
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = lock.Close()
		return nil, fmt.Errorf("state directory already in use: %w", err)
	}
	j := &Journal{dir: dir, owner: owner, lock: lock, key: invocationFingerprintKey}
	header := journalHeader{Version: 1, Owner: owner, Key: j.key}
	err = j.read("metadata.json", &header)
	if errors.Is(err, os.ErrNotExist) {
		entries, readErr := os.ReadDir(dir)
		err = readErr
		for _, entry := range entries {
			if entry.Name() != "lock" {
				err = errors.New("metadata missing from nonempty state directory")
			}
		}
		if err == nil {
			err = j.write("metadata.json", header)
		}
	} else if err == nil && (header.Version != 1 || header.Owner != owner || header.Key == [32]byte{}) {
		err = errors.New("state directory version or owner mismatch")
	}
	if err != nil {
		_ = j.Close()
		return nil, err
	}
	j.key = header.Key
	return j, nil
}

func (j *Journal) Close() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.failure = errors.New("state directory is closed")
	return j.lock.Close()
}

func (j *Journal) health() error { j.mu.Lock(); defer j.mu.Unlock(); return j.failure }
func (j *Journal) read(name string, value any) error {
	info, err := os.Lstat(filepath.Join(j.dir, name))
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
		return errors.New("recovery records must be private regular files")
	}
	f, err := os.Open(filepath.Join(j.dir, name))
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, 8*MaxOutputBytes+1))
	if err != nil {
		return err
	}
	if len(data) > 8*MaxOutputBytes {
		return errors.New("oversized recovery record")
	}
	return json.Unmarshal(data, value, json.RejectUnknownMembers(true))
}
func (j *Journal) write(name string, value any) (err error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.failure != nil {
		return j.failure
	}
	defer func() {
		if err != nil {
			j.failure = err
		}
	}()
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return j.replaceLocked(name, data)
}

func (j *Journal) replaceLocked(name string, data []byte) error {
	f, err := os.CreateTemp(j.dir, ".write-*")
	if err != nil {
		return err
	}
	defer func() { _ = f.Close(); _ = os.Remove(f.Name()) }()
	if _, err = f.Write(data); err != nil {
		return err
	}
	if err = f.Sync(); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	if err = os.Rename(f.Name(), filepath.Join(j.dir, name)); err != nil {
		return err
	}
	return syncDirectory(j.dir)
}
func syncDirectory(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	return f.Sync()
}
func (j *Journal) remove(name string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.failure != nil {
		return
	}
	err := os.Remove(filepath.Join(j.dir, name))
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err == nil {
		err = syncDirectory(j.dir)
	}
	if err != nil {
		j.failure = err
	}
}
func (s *Sandboxes) durableReady() error {
	if s.journal != nil && s.journal.health() != nil {
		return errorf(CodeUnavailable, "durable state unavailable; restart after repairing storage")
	}
	return nil
}
func (s *Sandboxes) saveSandboxLocked(sb *sandbox) error {
	return s.saveSandboxExceptLocked(sb, "")
}

func (s *Sandboxes) saveSandboxExceptLocked(sb *sandbox, omit string) error {
	if s.journal == nil || sb.forgotten {
		return nil
	}
	ids := make([]string, 0, len(sb.executions))
	for _, ex := range sb.executions {
		if ex.id != omit {
			ids = append(ids, ex.id)
		}
	}
	terminalIDs := []string{}
	for id, running := range sb.terminals {
		if running {
			terminalIDs = append(terminalIDs, id)
		}
	}
	slices.Sort(terminalIDs)
	err := s.journal.write(sb.id+".json", storedSandbox{VolumeCreatePhase: sb.volumeCreatePhase, TerminalIDs: terminalIDs, Version: 1, Sandbox: sb.snapshot(), Container: sb.container, Env: sb.opts.env, LastActivity: sb.lastActivity, Executions: ids, HasTerminals: len(terminalIDs) > 0})
	if err != nil {
		return errorf(CodeUnavailable, "cannot persist sandbox state")
	}
	sb.dirty = false
	return nil
}

func (s *Sandboxes) forgetExecution(sb *sandbox, ex *execution) error {
	if ex.recoveryToken != "" && ex.completed() && sb.state != StateKilled {
		if err := s.acknowledgeJob(context.Background(), sb, ex); err != nil {
			return err
		}
	}
	if err := s.saveSandboxExceptLocked(sb, ex.id); err != nil {
		return err
	}
	s.journal.removeExecution(sb.id, ex.id)
	return s.journal.health()
}
func (j *Journal) removeExecution(sandboxID, executionID string) {
	base := sandboxID + "-" + executionID
	j.remove(base + ".json")
	j.remove(base + ".events")
}

func (s *Sandboxes) bindExecutionJournal(sb *sandbox, ex *execution) {
	ex.log.journal = &eventJournal{store: s.journal, name: sb.id + "-" + ex.id + ".events"}
	s.bindExecutionPersistence(sb, ex)
}

func (s *Sandboxes) bindExecutionPersistence(sb *sandbox, ex *execution) {
	ex.persist = func(snapshot Execution, events []Event) error {
		return s.saveExecution(ex, snapshot, events, ex.recoveryToken)
	}
	ex.forget = func() error { return s.forgetExecution(sb, ex) }
}

func (s *Sandboxes) saveExecution(ex *execution, snapshot Execution, events []Event, recoveryToken string) error {
	if s.journal == nil {
		return nil
	}
	snapshot.Stdout, snapshot.Stderr = "", ""
	if snapshot.State == ExecRunning && ex.log.journal.size == 0 {
		if err := ex.log.journal.checkpoint(ex.log.retainedCheckpoint()); err != nil {
			return err
		}
	}
	err := s.journal.write(ex.sandboxID+"-"+ex.id+".json", storedExecution{Version: 2, Execution: snapshot, RecoveryToken: recoveryToken, Key: ex.key, EnvDigest: ex.envDigest, EnvCount: ex.envCount, StdinDigest: ex.stdinDigest, TimeoutMS: ex.timeoutMS, Events: events, OutputLost: ex.outputLost, OutputTail: ex.log.keepTail})
	if err == nil && snapshot.State == ExecCompleted {
		s.journal.remove(ex.sandboxID + "-" + ex.id + ".events")
	}
	return err
}

func (s *Sandboxes) Recover(ctx context.Context, j *Journal, backend RecoveryBackend) error {
	if s.owner != "" && s.owner != j.owner {
		return errors.New("sandbox owner does not match state directory")
	}
	s.owner = j.owner
	entries, err := os.ReadDir(j.dir)
	if err != nil {
		return err
	}
	var sandboxes []storedSandbox
	executions := map[string][]storedExecution{}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, "sbx_") || !strings.HasSuffix(name, ".json") {
			continue
		}
		if strings.Contains(name, "-exe_") {
			var value storedExecution
			if err := j.read(name, &value); err != nil {
				return fmt.Errorf("read execution record: %w", err)
			}
			ex := value.Execution
			if (value.Version != 1 && value.Version != 2) || name != ex.SandboxID+"-"+ex.ID+".json" || !validStateID(ex.ID, "exe_") || !validStateID(ex.SandboxID, "sbx_") || (ex.State != ExecRunning && ex.State != ExecCompleted) {
				return errors.New("invalid execution record")
			}
			if len(value.Events) > MaxOutputEvents+2 {
				return errors.New("excess recovery events")
			}
			executions[ex.SandboxID] = append(executions[ex.SandboxID], value)
		} else {
			var value storedSandbox
			if err := j.read(name, &value); err != nil {
				return fmt.Errorf("read sandbox record: %w", err)
			}
			if value.Version != 1 || !validStateID(value.Sandbox.ID, "sbx_") || name != value.Sandbox.ID+".json" {
				return errors.New("invalid sandbox record")
			}
			sandboxes = append(sandboxes, value)
		}
	}
	seen := map[string]bool{}
	containers := map[string]bool{}
	for _, value := range sandboxes {
		v := value.Sandbox
		if _, err := recoveredOptions(value); err != nil {
			return err
		}
		if seen[v.ID] || (value.Container != "" && containers[value.Container]) || v.CreatedAt.IsZero() || value.LastActivity.IsZero() || value.Executions == nil {
			return errors.New("invalid sandbox recovery identity or manifest")
		}
		if v.State != StatePending && v.State != StateRunning && v.State != StatePaused && v.State != StateKilled {
			return errors.New("invalid recovered sandbox state")
		}
		if phase := value.VolumeCreatePhase; phase != "" && ((phase != volumePreparing && phase != volumeDispatching) || len(v.Mounts) == 0 || value.Container != "" || (v.State != StatePending && v.State != StateKilled)) {
			return errors.New("invalid volume create phase")
		}
		if strings.HasPrefix(value.Container, PendingVolumeCreatePrefix) &&
			(value.Container != PendingVolumeCreatePrefix+v.ID || len(v.Mounts) == 0 || v.State != StateKilled) {
			return errors.New("invalid pending volume attachment record")
		}
		seen[v.ID], containers[value.Container] = true, true
		ids, keys := map[string]bool{}, map[string]bool{}
		for _, item := range executions[v.ID] {
			if err := validateStoredExecution(item); err != nil {
				return err
			}
			if ids[item.Execution.ID] || (item.Key != "" && keys[item.Key]) {
				return errors.New("duplicate recovered execution or idempotency key")
			}
			ids[item.Execution.ID], keys[item.Key] = true, true
		}
		for _, id := range value.Executions {
			if !ids[id] {
				return errors.New("missing execution record for live sandbox")
			}
		}
	}
	for id := range executions {
		if !seen[id] {
			return errors.New("execution record has no sandbox manifest")
		}
	}
	logs, err := j.readEventLogs(entries, executions)
	if err != nil {
		return err
	}
	standbys, err := j.readStandbyIntents(entries, seen, containers)
	if err != nil {
		return err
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
		sb := &sandbox{id: v.ID, agentMode: v.AgentMode, protected: v.Protected, container: value.Container, opts: opts, createdAt: v.CreatedAt, state: v.State, killReason: v.KillReason, expiresAt: v.ExpiresAt, lastActivity: value.LastActivity, running: map[string]*execution{}, idempotency: map[string]*execution{}}
		unsafe := (value.HasTerminals && len(value.TerminalIDs) == 0) || v.Network == NetworkFiltered || sb.state == StatePending || sb.state == StateKilled
		items := executions[sb.id]
		slices.SortFunc(items, func(a, b storedExecution) int { return a.Execution.StartedAt.Compare(b.Execution.StartedAt) })
		for _, item := range items {
			v := item.Execution
			ex := &execution{id: v.ID, sandboxID: sb.id, command: v.Command, key: item.Key, envDigest: item.EnvDigest, envCount: item.EnvCount, stdinDigest: item.StdinDigest, timeoutMS: item.TimeoutMS, fingerprintKey: j.key, pid: v.PID, startedAt: v.StartedAt, finished: v.FinishedAt, state: v.State, exitCode: v.ExitCode, reason: v.TerminationReason, log: logs[sb.id+"-"+v.ID+".events"], done: make(chan struct{})}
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
		if !unsafe {
			live, err := s.backend.Liveness(ctx, sb.container)
			if err != nil {
				return err
			}
			unsafe = !live.Alive()
			if !unsafe {
				if live == LivenessPaused {
					sb.state = StatePaused
				} else {
					sb.state = StateRunning
				}
				_, unsafe = sb.dueTimeout(s.now())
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
			unsafe = sb.state == StatePaused || s.refreshTerminals(ctx, sb) != nil
			for _, running := range sb.terminals {
				unsafe = unsafe || running
			}
		}
		if !unsafe {
			if adopter, ok := s.backend.(interface {
				Adopt(context.Context, string, ContainerSpec) error
			}); ok {
				unsafe = sb.state == StatePaused || adopter.Adopt(ctx, sb.container, spec) != nil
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
		if unsafe {
			sb.state = StateKilled
			sb.expiresAt = nil
			if sb.killReason == nil {
				sb.killReason = new(KillEvicted)
			}
			if err := s.saveSandboxLocked(sb); err != nil {
				return err
			}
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
				ex.finish(s.now(), -1, ExecOutcome{Reason: ReasonUnknown})
			}
		} else {
			s.reservationLive[sb.id] = true
		}
		delete(ownedSet, sb.container)
		s.byID[sb.id] = sb
		s.order = append(s.order, sb)
		if err := s.saveSandboxLocked(sb); err != nil {
			return err
		}
	}
	for _, intent := range standbys {
		if err := s.restoreStandby(ctx, intent, ownedSet); err != nil {
			return fmt.Errorf("restore standby %s: %w", intent.SandboxID, err)
		}
	}
	for id := range ownedSet {
		if err := s.backend.Remove(ctx, id); err != nil && !errors.Is(err, ErrNotFound) {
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
			} else {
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

func validStateID(id, prefix string) bool {
	if len(id) != len(prefix)+16 || !strings.HasPrefix(id, prefix) {
		return false
	}
	for _, c := range id[len(prefix):] {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func recoveredOptions(value storedSandbox) (sandboxOptions, error) {
	v := value.Sandbox
	return (CreateRequest{Runtime: v.Runtime, Image: &v.Image, MemoryMB: &v.MemoryMB, PidsLimit: &v.PidsLimit, NanoCPUs: &v.NanoCPUs, Network: &v.Network, TimeoutSeconds: &v.TimeoutSeconds, TimeoutAction: &v.TimeoutAction, IdleTimeoutSeconds: &v.IdleTimeoutSeconds, IdleTimeoutAction: &v.IdleTimeoutAction, MaxConcurrentExecutions: &v.MaxConcurrentExecutions, Env: value.Env, Mounts: v.Mounts}).resolve()
}

func validateStoredExecution(value storedExecution) error {
	v := value.Execution
	if t := value.RecoveryToken; t != "" && (len(t) < 20 || len(t) > 128 || value.Version < 2) {
		return errors.New("invalid guest recovery identity")
	}
	if len(v.Command) == 0 || v.StartedAt.IsZero() || v.PID < 0 || len(value.Key) > MaxIdempotencyKey || value.EnvCount < 0 || value.EnvCount > MaxEnvEntries {
		return errors.New("invalid recovered invocation")
	}
	if v.StdoutOffset < 0 || v.StderrOffset < 0 || max(v.StdoutOffset, v.StderrOffset) > math.MaxInt64-MaxOutputBytes {
		return errors.New("invalid recovered output offsets")
	}
	if (v.StdoutOffset != 0 || v.StderrOffset != 0) && (!value.OutputTail || !v.OutputTruncated) {
		return errors.New("unexpected recovered output offsets")
	}
	bytes, outputEvents := 0, 0
	completed, truncated := false, false
	firstID := uint64(1)
	if value.OutputTail && len(value.Events) > 0 && value.Events[0].Type == EventTruncated && v.OutputTruncated {
		firstID = value.Events[0].ID
	}
	for i, ev := range value.Events {
		if completed || ev.ID == 0 || ev.ID >= math.MaxUint64-1 || ev.ID != firstID+uint64(i) || len(ev.Data) > MaxEventDataBytes {
			return errors.New("invalid recovered event order")
		}
		switch ev.Type {
		case EventStdout, EventStderr:
			if len(ev.Data) == 0 || ev.Execution != nil || ev.LimitBytes != 0 || (truncated && !value.OutputTail) {
				return errors.New("invalid recovered output event")
			}
			bytes += len(ev.Data)
			outputEvents++
		case EventTruncated:
			if truncated || !v.OutputTruncated || ev.Execution != nil || len(ev.Data) != 0 || ev.LimitBytes != MaxOutputBytes {
				return errors.New("invalid recovered truncation")
			}
			truncated = true
		case EventComplete:
			completed = true
			if len(ev.Data) != 0 || ev.LimitBytes != 0 || ev.Execution == nil || !reflect.DeepEqual(*ev.Execution, v) {
				return errors.New("invalid recovered terminal event")
			}
		default:
			return errors.New("unknown recovered event")
		}
	}
	if outputEvents > MaxOutputEvents || bytes > MaxOutputBytes || (v.State == ExecCompleted) != completed {
		return errors.New("inconsistent recovered execution output")
	}
	if completed && (v.FinishedAt == nil || v.TerminationReason == nil) {
		return errors.New("missing recovered terminal outcome")
	}
	return nil
}
