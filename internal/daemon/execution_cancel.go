package daemon

import (
	"context"
	"time"
)

func (s *Sandboxes) CancelExecution(ctx context.Context, sandboxID, executionID string) (Execution, error) {
	sb, ex, err := s.execution(sandboxID, executionID)
	if err != nil {
		return Execution{}, err
	}
	if ex.completed() {
		return ex.snapshot(), nil
	}

	sb.mu.Lock()
	if sb.state == StatePaused {
		if err := s.unpauseLocked(ctx, sb); err != nil {
			sb.mu.Unlock()
			return Execution{}, err
		}
	}
	sb.mu.Unlock()

	cleanup := context.WithoutCancel(ctx)
	guest, hasGuest := ex.proc.(GracefulCanceler)
	if hasGuest {
		handled, err := s.cancelGuest(cleanup, ex.done, guest)
		if CodeOf(err) == CodeInvalidState {
			return Execution{}, err
		}
		if err == nil && handled {
			return ex.snapshot(), nil
		}
	} else {
		if err := ex.cancelProcessGroup(); CodeOf(err) == CodeInvalidState {
			return Execution{}, err
		}
		if s.waitDone(cleanup, ex.done, s.cancelGrace) {
			return ex.snapshot(), nil
		}
		_ = ex.proc.Signal(SignalKill)
		if s.waitDone(cleanup, ex.done, s.cancelDeadline-s.cancelGrace) {
			return ex.snapshot(), nil
		}
	}

	sb.mu.Lock()
	if ex.completed() {
		sb.mu.Unlock()
		return ex.snapshot(), nil
	}
	if hasGuest {
		exited, err := guest.Exited()
		if CodeOf(err) == CodeInvalidState {
			sb.mu.Unlock()
			return Execution{}, err
		}
		if err == nil && exited {
			sb.mu.Unlock()
			return ex.snapshot(), nil
		}
	}
	_ = s.terminateLocked(cleanup, sb, KillRequested)
	sb.mu.Unlock()
	s.waitDone(cleanup, ex.done, s.cancelGrace)
	return ex.snapshot(), nil
}

func (s *Sandboxes) cancelGuest(ctx context.Context, done <-chan struct{}, guest GracefulCanceler) (handled bool, err error) {
	sent, err := guest.CancelWithGrace(s.cancelGrace)
	if CodeOf(err) == CodeInvalidState {
		return false, err
	}
	if err == nil && !sent {
		s.waitDone(ctx, done, s.cancelDeadline)
		return true, nil
	}
	if s.waitDone(ctx, done, s.cancelGrace) {
		return true, nil
	}
	sent, err = guest.KillManaged()
	if CodeOf(err) == CodeInvalidState {
		return false, err
	}
	if s.waitDone(ctx, done, s.cancelDeadline-s.cancelGrace) {
		return true, nil
	}
	return !sent, err
}

func (ex *execution) cancelProcessGroup() error {
	pending := &intentRecord{reason: ReasonCanceled}
	ex.mu.Lock()
	if ex.intent == nil && ex.state == ExecRunning {
		ex.intent = pending
	}
	ex.mu.Unlock()
	err := ex.proc.Signal(SignalTerm)
	if CodeOf(err) == CodeInvalidState {
		ex.mu.Lock()
		if ex.intent == pending {
			ex.intent = nil
		}
		ex.mu.Unlock()
	}
	return err
}

func (s *Sandboxes) timeoutExecution(ctx context.Context, sb *sandbox, ex *execution) {
	if s.waitDone(ctx, ex.done, 0) {
		return
	}

	sb.mu.Lock()
	if sb.running[ex.id] != ex {
		sb.mu.Unlock()
		return
	}
	if sb.state == StatePaused {
		callCtx, cancel := backendCtx(ctx)
		err := s.backend.Unpause(callCtx, sb.container)
		cancel()
		if err != nil {
			_ = s.terminateLocked(ctx, sb, KillTimeout)
			sb.mu.Unlock()
			return
		}
		sb.resumeLifetimeLocked(s.now())
		if saveErr := s.saveSandboxLocked(sb); saveErr != nil {
			contextLogger(ctx).WarnContext(ctx, "cannot persist timeout unpause", "sandbox_id", sb.id)
		}
	}
	sb.mu.Unlock()

	cleanup := context.WithoutCancel(ctx)
	_ = ex.proc.Signal(SignalTerm)
	if s.waitDone(cleanup, ex.done, s.cancelGrace) {
		return
	}
	_ = ex.proc.Signal(SignalKill)
	if s.waitDone(cleanup, ex.done, s.cancelDeadline-s.cancelGrace) {
		return
	}

	sb.mu.Lock()
	if sb.running[ex.id] == ex {
		_ = s.terminateLocked(cleanup, sb, KillTimeout)
	}
	sb.mu.Unlock()
}

func (s *Sandboxes) waitDone(ctx context.Context, done <-chan struct{}, timeout time.Duration) bool {
	if timeout <= 0 {
		select {
		case <-done:
			return true
		default:
			return false
		}
	}
	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case <-done:
		return true
	case <-ctx.Done():
		return false
	case <-t.C:
		return false
	}
}
