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
			if ex.pid != managed.PID() {
				ex.pid = managed.PID()
				if err := ex.persist(ex.snapshotLocked(), nil); err != nil {
					return false, fmt.Errorf("persist reattached execution %s identity: %w", ex.id, err)
				}
			}
		}
		ex.proc = proc
		ex.oomBaseline = -1
		ex.oomAttributionUncertain = true
	}
	return true, nil
}

func (s *Sandboxes) reconcileCompletedJobs(ctx context.Context, sb *sandbox) (bool, error) {
	cleanup, cancel := backendCtx(ctx)
	defer cancel()
	for _, ex := range sb.executions {
		if ex.state != ExecCompleted {
			continue
		}
		if ex.recoveryToken == "" || sb.state != StateRunning || s.jobs == nil {
			managedGuest := sb.agentMode == "guest" && ex.timeoutMS != nil
			if ex.exitCode == nil && (ex.recoveryToken != "" || managedGuest) {
				return false, nil
			}
			continue
		}
		probe := cleanup
		if ex.exitCode == nil {
			probe = ctx
		} else if cleanup.Err() != nil {
			continue
		}
		err := s.acknowledgeJob(probe, sb, ex)
		if errors.Is(err, ErrGuestJobRunning) {
			return false, nil
		}
		if err != nil && ex.exitCode == nil {
			return false, fmt.Errorf("cannot confirm execution %s stopped: %w", ex.id, err)
		}
	}
	return true, nil
}

func (s *Sandboxes) acknowledgeJob(ctx context.Context, sb *sandbox, ex *execution) error {
	if err := s.durableReady(); err != nil {
		return err
	}
	if s.jobs == nil || s.journal == nil {
		return errorf(CodeUnavailable, "guest completion acknowledgement unavailable")
	}
	events := ex.log.completedEvents()
	if len(events) == 0 {
		return errorf(CodeUnavailable, "no committed execution outcome to acknowledge")
	}
	call, cancel := backendCtx(ctx)
	defer cancel()
	if err := s.jobs.ForgetExecution(call, sb.container, ex.id, ex.recoveryToken); err != nil {
		contextLogger(ctx).WarnContext(ctx, "guest completion acknowledgement deferred", "execution_id", ex.id)
		return err
	}
	if err := s.saveExecution(ex, *events[len(events)-1].Execution, events, ""); err != nil {
		contextLogger(ctx).WarnContext(ctx, "cannot persist guest acknowledgement", "execution_id", ex.id)
		return err
	}
	ex.recoveryToken = ""
	return nil
}
