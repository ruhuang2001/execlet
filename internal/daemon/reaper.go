package daemon

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"
)

func backendCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, BackendCallTimeout)
}

func (sb *sandbox) dueExecutionTimeout(now time.Time) (*execution, bool) {
	for _, ex := range sb.running {
		ex.mu.Lock()
		due := ex.state == ExecRunning && ex.deadline != nil && !ex.timedOut && !now.Before(*ex.deadline)
		if due {
			ex.timedOut = true
		}
		ex.mu.Unlock()
		if due {
			return ex, true
		}
	}
	return nil, false
}

func (s *Sandboxes) Reap(ctx context.Context) {
	started := time.Now()
	defer s.metrics.observe("execlet_reap_seconds", started)
	s.mu.Lock()
	order := append([]*sandbox(nil), s.order...)
	s.mu.Unlock()

	now := s.now()
	for _, sb := range order {
		if !sb.mu.TryLock() {
			continue
		}
		s.reapOne(ctx, sb, now)
		if s.journal != nil && sb.dirty {
			_ = s.saveSandboxLocked(sb)
		}
		sb.mu.Unlock()
	}
}

func (s *Sandboxes) reapOne(ctx context.Context, sb *sandbox, now time.Time) {
	if sb.state != StateRunning && sb.state != StatePaused {
		return
	}

	reason, due := sb.dueTimeout(now)
	if !due {
		if sb.state == StateRunning {
			for {
				ex, ok := sb.dueExecutionTimeout(now)
				if !ok {
					break
				}
				ex.setIntent(ReasonTimeout)
				go s.timeoutExecution(context.WithoutCancel(ctx), sb, ex)
			}
		}
		return
	}

	switch sb.timeoutAction(reason) {
	case ActionPause:
		if sb.state != StateRunning {
			return
		}
		if err := s.pauseLocked(ctx, sb, now); errors.Is(err, ErrNotFound) {
			_ = s.killLocked(sb, KillEvicted)
			s.confirmRemoval(sb.id, sb.container)
		}
	case ActionKill:
		_ = s.terminateLocked(ctx, sb, reason)
	}
}

func (s *Sandboxes) liveness(ctx context.Context, containerID string) (Liveness, error) {
	callCtx, cancel := backendCtx(ctx)
	defer cancel()
	return s.backend.Liveness(callCtx, containerID)
}

func (s *Sandboxes) retryRemovals(ctx context.Context) {
	if !s.tryStartRemovalPass() {
		return
	}
	passCtx, cancel := context.WithTimeout(ctx, removalPassBudget)
	s.removalWorkers.Go(func() {
		defer cancel()
		defer s.finishRemovalPass()
		s.runRemovalPass(passCtx)
	})
}

func (s *Sandboxes) runRemovalPass(ctx context.Context) {
	for _, id := range s.pendingRemovals(false) {
		if ctx.Err() != nil {
			return
		}
		if sandboxID, ok := strings.CutPrefix(id, PendingVolumeCreatePrefix); ok {
			resolved, err := s.resolvePendingRemoval(ctx, sandboxID, id)
			if err != nil {
				s.metrics.cleanupFailed()
				continue
			}
			id = resolved
		}
		s.retryRemoval(ctx, id)
	}
}

type removalRetry struct {
	sandboxID string
	standby   *standbyIntent
}

func resolvePendingCreate(ctx context.Context, backend Backend, sandboxID, owner string) (string, error) {
	resolver, ok := backend.(interface {
		ResolvePendingCreate(context.Context, string, string) (string, error)
	})
	if !ok {
		return "", errors.New("backend cannot resolve pending container creates")
	}
	call, cancel := backendCtx(ctx)
	defer cancel()
	return resolver.ResolvePendingCreate(call, sandboxID, owner)
}

func (s *Sandboxes) retryRemoval(ctx context.Context, id string) {
	if strings.HasPrefix(id, PendingStandbyCreatePrefix) {
		s.retryMu.Lock()
		retry := s.retryIDs[id]
		s.retryMu.Unlock()
		if retry.standby == nil {
			return
		}
		exact, err := s.resolveStandby(ctx, retry.standby)
		if err != nil {
			s.metrics.cleanupFailed()
			return
		}
		if p, ok := s.backend.(*PolicyBackend); ok {
			p.rekeyAllocation(id, exact)
		}
		s.retryMu.Lock()
		delete(s.retryIDs, id)
		s.retryIDs[exact] = retry
		s.retryMu.Unlock()
		id = exact
	}
	if err := s.removeBounded(ctx, id); err == nil || errors.Is(err, ErrNotFound) {
		s.confirmRemoval("", id)
	} else {
		s.metrics.cleanupFailed()
	}
}

func (s *Sandboxes) resolvePendingRemoval(ctx context.Context, sandboxID, pendingID string) (string, error) {
	sb, err := s.lookup(sandboxID)
	if err != nil {
		return "", err
	}
	if !sb.mu.TryLock() {
		return "", ErrCreateUnconfirmed
	}
	defer sb.mu.Unlock()
	if err := s.resolveVolumeCreate(ctx, sb); err != nil {
		return "", err
	}
	s.retryMu.Lock()
	delete(s.retryIDs, pendingID)
	s.retryIDs[sb.container] = removalRetry{sandboxID: sandboxID}
	s.retryMu.Unlock()
	return sb.container, nil
}

func (s *Sandboxes) pendingRemovals(standbyOnly bool) []string {
	s.retryMu.Lock()
	defer s.retryMu.Unlock()
	ids := make([]string, 0, len(s.retryIDs))
	for id, retry := range s.retryIDs {
		if !standbyOnly || retry.sandboxID == "" {
			ids = append(ids, id)
		}
	}
	return ids
}

func (s *Sandboxes) removeBounded(ctx context.Context, containerID string) error {
	callCtx, cancel := context.WithTimeout(ctx, BackendCallTimeout)
	defer cancel()
	return s.backend.Remove(callCtx, containerID)
}

func RemoveContainers(ctx context.Context, backend Backend, ids []string) []error {
	if len(ids) == 0 {
		return nil
	}
	errs := make([]error, len(ids))
	var workers sync.WaitGroup
	slots := make(chan struct{}, shutdownWorkers)
	_, bounded := ctx.Deadline()
	for i, id := range ids {
		slots <- struct{}{}
		workers.Go(func() {
			defer func() { <-slots }()
			call := ctx
			if !bounded {
				var cancel context.CancelFunc
				call, cancel = context.WithTimeout(ctx, shutdownBudget)
				defer cancel()
			}
			errs[i] = backend.Remove(call, id)
		})
	}
	workers.Wait()
	return errs
}

func (s *Sandboxes) confirmRemoval(sandboxID, containerID string) {
	s.retryMu.Lock()
	retry := s.retryIDs[containerID]
	if sandboxID == "" {
		sandboxID = retry.sandboxID
		if retry.standby != nil {
			sandboxID = retry.standby.SandboxID
		}
	}
	delete(s.reservationLive, sandboxID)
	delete(s.retryIDs, containerID)
	s.retryMu.Unlock()
	if retry.standby != nil && s.journal != nil {
		s.journal.remove(retry.standby.filename())
	}
	s.volumes.release(sandboxID)
}

func (s *Sandboxes) tryStartRemovalPass() bool {
	s.retryMu.Lock()
	defer s.retryMu.Unlock()
	if s.removalPassRunning {
		return false
	}
	s.removalPassRunning = true
	return true
}

func (s *Sandboxes) finishRemovalPass() {
	s.retryMu.Lock()
	defer s.retryMu.Unlock()
	s.removalPassRunning = false
}

func (s *Sandboxes) queueStandbyRemoval(containerID string) {
	s.queueRemoval(containerID, removalRetry{})
}

func (s *Sandboxes) queueRemoval(containerID string, retry removalRetry) {
	s.metrics.cleanupFailed()
	s.retryMu.Lock()
	defer s.retryMu.Unlock()
	s.retryIDs[containerID] = retry
}

func (s *Sandboxes) removeOrQueue(ctx context.Context, sandboxID, containerID string) error {
	if !strings.HasPrefix(containerID, PendingVolumeCreatePrefix) {
		if err := s.removeBounded(ctx, containerID); err == nil || errors.Is(err, ErrNotFound) {
			s.confirmRemoval(sandboxID, containerID)
			return nil
		}
	}
	s.metrics.cleanupFailed()
	s.retryMu.Lock()
	defer s.retryMu.Unlock()
	if _, held := s.reservationLive[sandboxID]; !held {
		return nil
	}
	s.retryIDs[containerID] = removalRetry{sandboxID: sandboxID}
	return s.unconfirmedRemoval(containerID)
}

type BatchLivenessBackend interface {
	OwnedLiveness(ctx context.Context, owner string) (map[string]Liveness, error)
}

func (s *Sandboxes) EvictSweep(ctx context.Context) {
	s.mu.Lock()
	order := append([]*sandbox(nil), s.order...)
	s.mu.Unlock()

	if s.owner != "" {
		if batch, ok := s.backend.(BatchLivenessBackend); ok {
			type candidate struct {
				sb        *sandbox
				container string
			}
			var candidates []candidate
			for _, sb := range order {
				if !sb.mu.TryLock() {
					continue
				}
				if (sb.state == StateRunning || sb.state == StatePaused) && sb.container != "" {
					candidates = append(candidates, candidate{sb: sb, container: sb.container})
				}
				sb.mu.Unlock()
			}
			if len(candidates) == 0 {
				return
			}
			callCtx, cancel := backendCtx(ctx)
			states, err := batch.OwnedLiveness(callCtx, s.owner)
			cancel()
			if errors.Is(err, errors.ErrUnsupported) {
				s.sweepIndividually(ctx, order)
				return
			}
			if err != nil {
				return
			}
			for _, c := range candidates {
				if state, present := states[c.container]; present && state != LivenessStopped && state != LivenessMissing {
					continue
				}
				if !c.sb.mu.TryLock() {
					continue
				}
				if (c.sb.state == StateRunning || c.sb.state == StatePaused) && c.sb.container == c.container {
					_ = s.terminateLocked(ctx, c.sb, KillEvicted)
				}
				c.sb.mu.Unlock()
			}
			return
		}
	}
	s.sweepIndividually(ctx, order)
}

func (s *Sandboxes) sweepIndividually(ctx context.Context, order []*sandbox) {
	for _, sb := range order {
		if !sb.mu.TryLock() {
			continue
		}
		if sb.state == StateRunning || sb.state == StatePaused {
			callCtx, cancel := backendCtx(ctx)
			liveness, err := s.backend.Liveness(callCtx, sb.container)
			cancel()
			switch {
			case err != nil:
			case liveness == LivenessStopped || liveness == LivenessMissing:
				_ = s.terminateLocked(ctx, sb, KillEvicted)
			}
		}
		sb.mu.Unlock()
	}
}

func (s *Sandboxes) Run(ctx context.Context) {
	defer s.removalWorkers.Wait()
	if s.volumes != nil {
		done := make(chan struct{})
		go func() { defer close(done); s.retryVolumeRollbacks(ctx) }()
		defer func() { <-done }()
	}
	if b, ok := s.backend.(*PolicyBackend); ok && len(b.targets) > 0 {
		done := make(chan struct{})
		go func() {
			defer close(done)
			s.maintainPrewarm(ctx, b)
			s.drainPrewarm(ctx, b)
		}()
		defer func() { <-done }()
	}
	tick := time.NewTicker(s.cleanupInterval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case tickedAt := <-tick.C:
			passStarted := time.Now()
			s.metrics.observeDuration("execlet_reaper_schedule_delay_seconds", passStarted.Sub(tickedAt))
			s.Reap(ctx)
			s.EvictSweep(ctx)
			s.retryRemovals(ctx)
			s.prune()
			s.metrics.observe("execlet_reaper_pass_seconds", passStarted)
		}
	}
}
