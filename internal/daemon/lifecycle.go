package daemon

import (
	"context"
	"errors"
	"time"
)

func (s *Sandboxes) Update(_ context.Context, id string, req UpdateRequest) (Sandbox, error) {
	if req.TimeoutSeconds != nil && req.ExtendSeconds != nil {
		return Sandbox{}, errorf(CodeInvalidRequest, "timeout_seconds and extend_seconds are mutually exclusive")
	}
	if req.TimeoutSeconds == nil && req.ExtendSeconds == nil {
		return Sandbox{}, errorf(CodeInvalidRequest, "one of timeout_seconds or extend_seconds is required")
	}
	if req.TimeoutSeconds != nil && !validTimeoutSeconds(*req.TimeoutSeconds) {
		return Sandbox{}, errorf(CodeInvalidRequest, "timeout_seconds must be within the supported duration range")
	}
	if req.ExtendSeconds != nil && !validTimeoutSeconds(*req.ExtendSeconds) {
		return Sandbox{}, errorf(CodeInvalidRequest, "extend_seconds must be within the supported duration range")
	}

	sb, err := s.lookup(id)
	if err != nil {
		return Sandbox{}, err
	}
	sb.mu.Lock()
	defer sb.mu.Unlock()
	if sb.state != StateRunning && sb.state != StatePaused {
		return Sandbox{}, sb.invalidState()
	}
	now := s.now()
	if sb.opts.timeoutAction == ActionKill && sb.deadlined(now) {
		return Sandbox{}, errorf(CodeInvalidState, "sandbox %s has expired", sb.id)
	}
	update := lifetimeUpdate{}
	if req.TimeoutSeconds != nil {
		update = sb.replaceLifetimeLocked(now, *req.TimeoutSeconds)
	} else {
		update = sb.extendLifetimeLocked(now, *req.ExtendSeconds)
	}
	if !update.changed {
		return sb.snapshot(), nil
	}
	previous := lifetimeUpdate{timeoutSeconds: sb.opts.timeoutSeconds, expiresAt: sb.expiresAt}
	previousDirty := sb.dirty
	sb.applyLifetimeUpdateLocked(update)
	if err := s.saveSandboxLocked(sb); err != nil {
		sb.applyLifetimeUpdateLocked(previous)
		sb.dirty = previousDirty
		return Sandbox{}, err
	}
	return sb.snapshot(), nil
}

func (s *Sandboxes) Pause(ctx context.Context, id string) (Sandbox, error) {
	sb, err := s.lookup(id)
	if err != nil {
		return Sandbox{}, err
	}
	sb.mu.Lock()
	defer sb.mu.Unlock()

	switch sb.state {
	case StatePaused:
		return sb.snapshot(), nil
	case StateRunning:
	default:
		return Sandbox{}, sb.invalidState()
	}

	err = s.pauseLocked(ctx, sb, s.now())
	if sb.state == StatePaused {
		if persistErr := s.saveSandboxLocked(sb); persistErr != nil {
			return Sandbox{}, persistErr
		}
	}
	if err != nil {
		return Sandbox{}, s.backendFailure(ctx, sb, err)
	}
	return sb.snapshot(), nil
}

func (s *Sandboxes) pauseLocked(ctx context.Context, sb *sandbox, now time.Time) error {
	callCtx, cancel := backendCtx(ctx)
	err := s.backend.Pause(callCtx, sb.container)
	cancel()
	if errors.Is(err, ErrNotFound) {
		return err
	}
	if err != nil {
		live, liveErr := s.liveness(ctx, sb.container)
		if liveErr != nil || live != LivenessPaused {
			return err
		}
	}
	sb.pauseLifetimeLocked(now)
	return nil
}

func (s *Sandboxes) Resume(ctx context.Context, id string) (Sandbox, error) {
	sb, err := s.lookup(id)
	if err != nil {
		return Sandbox{}, err
	}
	sb.mu.Lock()
	defer sb.mu.Unlock()

	switch sb.state {
	case StateRunning:
		return sb.snapshot(), nil
	case StatePaused:
	default:
		return Sandbox{}, sb.invalidState()
	}
	if err := s.unpauseLocked(ctx, sb); err != nil {
		return Sandbox{}, err
	}
	return sb.snapshot(), nil
}

func (s *Sandboxes) unpauseLocked(ctx context.Context, sb *sandbox) error {
	callCtx, cancel := backendCtx(ctx)
	err := s.backend.Unpause(callCtx, sb.container)
	cancel()
	if err != nil {
		return s.backendFailure(ctx, sb, err)
	}
	sb.resumeLifetimeLocked(s.now())
	if err := s.refreshTerminals(ctx, sb); err != nil {
		contextLogger(ctx).WarnContext(ctx, "terminal status refresh after resume failed",
			"sandbox_id", sb.id, "error_code", CodeOf(backendError(err)))
	}
	return s.saveSandboxLocked(sb)
}

func (s *Sandboxes) Delete(ctx context.Context, id string) (Sandbox, error) {
	sb, err := s.lookup(id)
	if err != nil {
		return Sandbox{}, err
	}
	sb.mu.Lock()
	defer sb.mu.Unlock()

	if sb.state == StatePending && len(sb.opts.mounts) > 0 {
		return Sandbox{}, errorf(CodeInvalidState, "sandbox creation with volumes is pending")
	}
	if sb.state == StateKilled {
		if sb.container != "" && s.removalPending(sb.container) {
			return sb.snapshot(), s.unconfirmedRemoval(sb.container)
		}
		return sb.snapshot(), nil
	}
	if err := s.terminateLocked(ctx, sb, KillRequested); err != nil {
		return sb.snapshot(), err
	}
	return sb.snapshot(), nil
}

func (s *Sandboxes) Destroy(ctx context.Context, id string) (Sandbox, error) {
	sb, err := s.lookup(id)
	if err != nil {
		return Sandbox{}, err
	}
	sb.mu.Lock()
	pending := sb.state == StatePending
	sb.mu.Unlock()
	if pending {
		return Sandbox{}, errorf(CodeInvalidState, "sandbox creation is pending")
	}
	result, err := s.Delete(ctx, id)
	if err != nil {
		return result, err
	}
	sb.mu.Lock()
	pendingWork := make([]<-chan struct{}, 0, len(sb.running))
	for _, ex := range sb.running {
		pendingWork = append(pendingWork, ex.done)
	}
	sb.mu.Unlock()
	for _, done := range pendingWork {
		select {
		case <-done:
		case <-ctx.Done():
			return result, errorf(CodeUnavailable, "sandbox cleanup is pending")
		}
	}
	s.forget(sb)
	return result, s.durableReady()
}

func (s *Sandboxes) unconfirmedRemoval(containerID string) error {
	return &Error{
		Code:    CodeBackendError,
		Message: "unconfirmed container removal: " + containerID + "; a retry is scheduled",
	}
}

func (s *Sandboxes) removalPending(containerID string) bool {
	s.retryMu.Lock()
	defer s.retryMu.Unlock()
	_, ok := s.retryIDs[containerID]
	return ok
}

func (s *Sandboxes) retireLocked(sb *sandbox, reason KillReason) error {
	if sb.state == StateKilled {
		return s.saveSandboxLocked(sb)
	}
	sb.state = StateKilled
	sb.killReason = new(reason)
	sb.expiresAt = nil
	sb.dirty = true
	s.retryMu.Lock()
	if _, held := s.reservationLive[sb.id]; held {
		s.reservationLive[sb.id] = false
	}
	s.retryMu.Unlock()
	return s.saveSandboxLocked(sb)
}

func (s *Sandboxes) killLocked(sb *sandbox, reason KillReason) error {
	persistErr := s.retireLocked(sb, reason)
	for id, ex := range sb.running {
		switch *sb.killReason {
		case KillRequested:
			ex.setIntent(ReasonCanceled)
		case KillTimeout, KillIdleTimeout:
			ex.setIntent(ReasonTimeout)
		case KillEvicted:
			delete(sb.running, id)
			ex.finish(s.now(), -1, ExecOutcome{Reason: ReasonEvicted, SandboxLost: true})
		}
	}
	sb.pruneExecutionsLocked()
	return persistErr
}

func (s *Sandboxes) terminateLocked(ctx context.Context, sb *sandbox, reason KillReason) error {
	persistErr := s.killLocked(sb, reason)
	if sb.container == "" {
		return persistErr
	}
	if err := s.removeOrQueue(context.WithoutCancel(ctx), sb.id, sb.container); err != nil {
		return err
	}
	return persistErr
}
