package daemon

import (
	"context"
	"crypto/rand"
	"errors"
	"time"
)

func (s *Sandboxes) StartExecution(ctx context.Context, sandboxID string, req ExecuteRequest) (Execution, bool, error) {
	start := time.Now()
	defer s.metrics.observe("execlet_execution_start_seconds{operation=\"start\"}", start)
	if err := s.durableReady(); err != nil {
		return Execution{}, false, err
	}
	if len(req.Command) == 0 {
		return Execution{}, false, errorf(CodeInvalidRequest, "command must not be empty")
	}
	commandBytes := 0
	for _, arg := range req.Command {
		if len(arg) >= MaxCommandBytes-commandBytes {
			return Execution{}, false, errorf(CodePayloadTooLarge, "command exceeds %d bytes including argv separators", MaxCommandBytes)
		}
		commandBytes += len(arg) + 1
	}
	if req.IdempotencyKey != "" && len(req.IdempotencyKey) > MaxIdempotencyKey {
		return Execution{}, false, errorf(CodeInvalidRequest, "idempotency_key exceeds %d characters", MaxIdempotencyKey)
	}
	if req.TimeoutSeconds != nil && !validTimeoutSeconds(*req.TimeoutSeconds) {
		return Execution{}, false, errorf(CodeInvalidRequest, "timeout_seconds must be within the supported duration range")
	}
	if req.TimeoutMS != nil {
		if req.TimeoutSeconds != nil || *req.TimeoutMS < 0 || *req.TimeoutMS > 9223372036854 || req.Stdin != "" {
			return Execution{}, false, errorf(CodeInvalidRequest, "timeout_ms must be within duration range, without timeout_seconds or stdin")
		}
		if !s.backgroundCommands() {
			return Execution{}, false, errorf(CodeUnavailable, "managed commands are unsupported by this runtime")
		}
	}
	if len(req.Stdin) > MaxStdinBytes {
		return Execution{}, false, errorf(CodePayloadTooLarge, "stdin exceeds %d bytes", MaxStdinBytes)
	}
	if err := validateExecEnv(req.Env); err != nil {
		return Execution{}, false, err
	}
	if err := validateCwd(req.Cwd); err != nil {
		return Execution{}, false, err
	}

	sb, err := s.lookup(sandboxID)
	if err != nil {
		return Execution{}, false, err
	}
	sb.mu.Lock()

	switch sb.state {
	case StateRunning:
	case StatePaused:
		if err := s.unpauseLocked(ctx, sb); err != nil {
			sb.mu.Unlock()
			return Execution{}, false, err
		}
	default:
		err := sb.invalidState()
		sb.mu.Unlock()
		return Execution{}, false, err
	}

	if key := req.IdempotencyKey; key != "" {
		if prior := sb.idempotency[key]; prior != nil {
			prior.mu.Lock()
			same := sameInvocation(prior, req)
			prior.mu.Unlock()
			if !same {
				sb.mu.Unlock()
				return Execution{}, false, errorf(CodeIdempotencyConflict,
					"idempotency key was used for a different command, cwd, environment, or stdin")
			}
			out := prior.snapshot()
			sb.mu.Unlock()
			if prior.timeoutMS != nil && out.PID <= 0 {
				return Execution{}, false, managedIdentityError(out.ID, nil)
			}
			return out, false, nil
		}
	}

	if len(sb.running) >= sb.opts.maxConcurrentExecutions {
		sb.mu.Unlock()
		return Execution{}, false, errorf(CodeBusy, "sandbox %s has reached its execution limit", sandboxID)
	}

	if s.journal != nil && len(sb.executions) >= MaxExecutionsPerSandbox {
		if oldest := sb.oldestDroppable(); oldest != nil && oldest.recoveryToken != "" {
			if err := s.acknowledgeJob(ctx, sb, oldest); err != nil {
				sb.mu.Unlock()
				return Execution{}, false, errorf(CodeUnavailable, "guest completion acknowledgements pending; retry execution start")
			}
		}
	}

	baseline, oomErr := int64(-1), error(nil)
	terminalOverlap := false
	for _, active := range sb.terminals {
		if active {
			terminalOverlap = true
			break
		}
	}
	if sb.opts.maxConcurrentExecutions == 1 && !terminalOverlap {
		baseline, oomErr = s.readOOMBaseline(ctx, sb.container)
	}
	if oomErr != nil {
		contextLogger(ctx).WarnContext(ctx, "oom baseline unavailable", "sandbox_id", sandboxID)
	}

	ex := &execution{
		id: newID("exe_"), sandboxID: sandboxID, command: append([]string(nil), req.Command...),
		envDigest: keyedFingerprint(s.fingerprintKey, req.envPairs()), envCount: len(req.Env), cwd: req.Cwd, key: req.IdempotencyKey,
		stdinDigest: keyedFingerprint(s.fingerprintKey, []string{req.Stdin}), fingerprintKey: s.fingerprintKey,
		startedAt: s.now(), state: ExecRunning, log: newEventLog(), logger: contextLogger(ctx), oomBaseline: baseline, done: make(chan struct{}),
	}
	ex.log.metrics = &s.metrics
	ex.oomAttributionUncertain = terminalOverlap
	ex.log.keepTail = req.OutputTail
	if req.TimeoutMS != nil {
		ex.timeoutMS = new(*req.TimeoutMS)
	}
	ex.log.onFirstOutput = func() { s.metrics.observe("execlet_first_output_seconds{operation=\"execution\"}", start) }
	if s.journal != nil {
		s.bindExecutionJournal(sb, ex)
		if s.recoverRunning && s.jobs != nil && sb.agentMode == "guest" && sb.opts.network != NetworkFiltered {
			ex.recoveryToken = rand.Text()
		}
		if err := ex.persist(ex.snapshotLocked(), nil); err != nil {
			sb.mu.Unlock()
			return Execution{}, false, errorf(CodeUnavailable, "cannot persist execution intent")
		}
		sb.executions = append(sb.executions, ex)
		if ex.key != "" {
			sb.idempotency[ex.key] = ex
		}
		if err := s.saveSandboxLocked(sb); err != nil {
			sb.mu.Unlock()
			return Execution{}, false, err
		}
	}
	var guestDeadline *time.Time
	if ex.recoveryToken != "" && req.TimeoutSeconds != nil && *req.TimeoutSeconds > 0 {
		guestDeadline = new(ex.startedAt.Add(time.Duration(*req.TimeoutSeconds) * time.Second))
	}
	startCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), BackendCallTimeout)
	proc, err := s.backend.Exec(startCtx, sb.container, ExecSpec{
		ExecutionID:      ex.id,
		OutputTail:       req.OutputTail,
		RecoveryToken:    ex.recoveryToken,
		RecoveryDeadline: guestDeadline,
		RecoveryGrace:    s.cancelGrace,
		Command:          req.Command,
		Env:              mergedEnv(sb.opts.env, req.Env),
		Dir:              req.Cwd,
		Stdin:            req.Stdin,
		TimeoutMS:        req.TimeoutMS,
	})
	cancel()
	startErr := err
	knownRejection := errors.Is(err, ErrStartNotSent) || errors.Is(err, ErrStartRejected) ||
		CodeOf(err) == CodeInvalidState || CodeOf(err) == CodePayloadTooLarge
	if err != nil && proc == nil && knownRejection && !errors.Is(err, ErrStartUnconfirmed) {
		if ex.forget != nil {
			if forgetErr := ex.forget(); forgetErr != nil {
				sb.mu.Unlock()
				return Execution{}, false, forgetErr
			}
			sb.executions = sb.executions[:len(sb.executions)-1]
			delete(sb.idempotency, ex.key)
		}
		sb.mu.Unlock()
		return Execution{}, false, backendError(err)
	}
	if err != nil && proc == nil {
		if s.journal != nil || req.TimeoutMS != nil || errors.Is(err, ErrStartUnconfirmed) {
			if s.journal == nil {
				sb.executions = append(sb.executions, ex)
				if ex.key != "" {
					sb.idempotency[ex.key] = ex
				}
			}
			removeErr := s.terminateLocked(context.WithoutCancel(ctx), sb, KillEvicted)
			ex.log.mu.Lock()
			ex.log.truncateLocked()
			ex.log.mu.Unlock()
			ex.finish(s.now(), -1, ExecOutcome{Reason: ReasonUnknown})
			sb.pruneExecutionsLocked()
			sb.mu.Unlock()
			message := "start unconfirmed; sandbox retired; retained execution " + ex.id
			if removeErr != nil {
				message += "; cleanup unconfirmed: " + removeErr.Error()
			}
			return Execution{}, false, &Error{Code: CodeBackendError, Message: message, ExecutionID: ex.id, Err: err}
		}
		sb.mu.Unlock()
		return Execution{}, false, backendError(err)
	}

	ex.proc = proc
	if ex.recoveryToken == "" && req.TimeoutSeconds != nil && *req.TimeoutSeconds > 0 {
		deadline := ex.startedAt.Add(time.Duration(*req.TimeoutSeconds) * time.Second)
		ex.deadline = &deadline
	}
	if req.TimeoutMS != nil {
		managed, ok := proc.(ManagedProcess)
		if !ok || (managed.PID() <= 0 && startErr == nil) {
			_ = s.terminateLocked(context.WithoutCancel(ctx), sb, KillRequested)
			ex.finish(s.now(), -1, ExecOutcome{Reason: ReasonUnknown})
			sb.mu.Unlock()
			return Execution{}, false, errorf(CodeBackendError, "runtime did not confirm managed identity")
		}
		ex.pid = managed.PID()
	}
	if s.journal == nil {
		sb.executions = append(sb.executions, ex)
	}
	sb.running[ex.id] = ex
	if ex.key != "" {
		sb.idempotency[ex.key] = ex
	}
	var persistErr error
	if ex.persist != nil && ex.pid > 0 {
		persistErr = ex.persist(ex.snapshotLocked(), nil)
	}
	sb.touchLocked(s.now())
	sb.pruneExecutionsLocked()
	out := ex.snapshotLocked()
	sb.mu.Unlock()

	contextLogger(ctx).InfoContext(ctx, "execution started", "sandbox_id", sandboxID, "execution_id", ex.id)
	go s.run(context.WithoutCancel(ctx), sb, ex)
	if persistErr != nil {
		return Execution{}, false, &Error{Code: CodeUnavailable, Message: "accepted execution " + ex.id + " could not persist its identity", ExecutionID: ex.id, Err: persistErr}
	}
	if startErr != nil {
		return Execution{}, false, managedIdentityError(ex.id, startErr)
	}
	return out, true, nil
}

func managedIdentityError(id string, err error) *Error {
	return &Error{Code: CodeBackendError, Message: "managed identity unconfirmed; retained execution " + id + "; do not start with a new key", ExecutionID: id, Err: err}
}

func (s *Sandboxes) readOOMBaseline(ctx context.Context, containerID string) (int64, error) {
	callCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), BackendCallTimeout)
	defer cancel()
	baseline, err := s.backend.OOMKillCount(callCtx, containerID)
	if err == nil {
		return baseline, nil
	}
	baseline, retryErr := s.backend.OOMKillCount(callCtx, containerID)
	if retryErr != nil {
		return -1, retryErr
	}
	return baseline, nil
}
