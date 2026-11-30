package daemon

import (
	"context"
	"errors"
	"fmt"
)

func (s *Sandboxes) reattachRunning(ctx context.Context, sb *sandbox) (bool, error) {
	if sb.state != StateRunning || len(sb.running) > sb.opts.maxConcurrentExecutions {
		return false, nil
	}
	for _, ex := range sb.running {
		stdout, stderr, _, outOffset, errOffset := ex.log.output()
		probe, cancel := backendCtx(ctx)
		proc, err := s.jobs.Reattach(probe, sb.container, ex.id, ex.recoveryToken, ex.pid,
			outOffset+int64(len(stdout)), errOffset+int64(len(stderr)), ex.log.keepTail)
		cancel()
		if err != nil {
			if CodeOf(err) == CodeNotFound || CodeOf(err) == CodeInvalidState || errors.Is(err, ErrNotFound) {
				return false, nil
			}
			return false, fmt.Errorf("reconnect to execution %s: %w", ex.id, err)
		}
		if ex.timeoutMS != nil {
			managed, ok := proc.(ManagedProcess)
			if !ok || managed.PID() <= 0 {
				return false, nil
			}
			ex.pid = managed.PID()
		}
		ex.proc = proc
		ex.oomBaseline = -1
		ex.oomAttributionUncertain = true
	}
	return true, nil
}

func (s *Sandboxes) acknowledgeJob(ctx context.Context, sb *sandbox, ex *execution) error {
	if s.jobs == nil {
		return errorf(CodeUnavailable, "guest completion acknowledgement unavailable")
	}
	call, cancel := backendCtx(ctx)
	defer cancel()
	if err := s.jobs.ForgetExecution(call, sb.container, ex.id, ex.recoveryToken); err != nil {
		contextLogger(ctx).WarnContext(ctx, "guest completion acknowledgement deferred", "execution_id", ex.id)
		return err
	}
	ex.log.mu.Lock()
	defer ex.log.mu.Unlock()
	ex.recoveryToken = ""
	terminal := ex.log.events[len(ex.log.events)-1].Execution
	if err := s.saveExecution(ex, *terminal, ex.log.events); err != nil {
		contextLogger(ctx).WarnContext(ctx, "cannot persist guest acknowledgement", "execution_id", ex.id)
		return err
	}
	return nil
}
