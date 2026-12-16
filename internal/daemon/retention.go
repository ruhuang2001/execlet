package daemon

import "time"

func (s *Sandboxes) prune() {
	s.pruneKilled()
	s.pruneOutput()
}

func (s *Sandboxes) pruneKilled() {
	order := s.sandboxesInCreationOrder()
	candidates := order[:0]
	knownKilled := 0
	uncertain := false
	for _, sb := range order {
		if !sb.mu.TryLock() {
			uncertain = true
			continue
		}
		if sb.state == StateKilled && !sb.forgotten && len(sb.running) == 0 {
			knownKilled++
			if !uncertain {
				candidates = append(candidates, sb)
			}
		}
		sb.mu.Unlock()
	}
	drop := knownKilled - s.maxRetainedSandboxes
	for _, sb := range candidates {
		if drop <= 0 || !sb.mu.TryLock() {
			return
		}
		if sb.forgotten || sb.state != StateKilled || len(sb.running) != 0 {
			sb.mu.Unlock()
			return
		}
		if !s.retentionProtectedLocked(sb) {
			if !s.forgetLocked(sb) {
				sb.mu.Unlock()
				return
			}
			drop--
		}
		sb.mu.Unlock()
	}
}

func (s *Sandboxes) retentionProtectedLocked(sb *sandbox) bool {
	s.retryMu.Lock()
	_, reserved := s.reservationLive[sb.id]
	s.retryMu.Unlock()
	return reserved
}

func (s *Sandboxes) pruneOutput() {
	limit := int64(s.maxRetainedOutput)
	if s.metrics.retainedOutput.Load() <= limit {
		return
	}
	for _, sb := range s.sandboxesInCreationOrder() {
		if s.metrics.retainedOutput.Load() <= limit {
			return
		}
		if !sb.mu.TryLock() {
			continue
		}
		for !sb.forgotten && s.metrics.retainedOutput.Load() > limit {
			if _, ok := sb.dropOldestLocked(); !ok {
				break
			}
		}
		sb.mu.Unlock()
	}
}

func (s *Sandboxes) sandboxesInCreationOrder() []*sandbox {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*sandbox(nil), s.order...)
}

func (sb *sandbox) oldestDroppable() *execution {
	var newestCompleted *execution
	var newestFinish time.Time
	for _, ex := range sb.executions {
		ex.mu.Lock()
		if ex.finished != nil && (newestCompleted == nil || !ex.finished.Before(newestFinish)) {
			newestCompleted = ex
			newestFinish = *ex.finished
		}
		ex.mu.Unlock()
	}

	var pending *execution
	for _, ex := range sb.executions {
		if ex != newestCompleted && sb.running[ex.id] == nil && ex.completed() {
			if ex.recoveryToken == "" || sb.state == StateKilled {
				return ex
			}
			if pending == nil {
				pending = ex
			}
		}
	}
	return pending
}

func (sb *sandbox) dropOldestLocked() (int, bool) {
	ex := sb.oldestDroppable()
	if ex == nil {
		return 0, false
	}
	if ex.forget != nil && ex.forget() != nil {
		return 0, false
	}
	if ex.key != "" && sb.idempotency[ex.key] == ex {
		delete(sb.idempotency, ex.key)
	}
	freed := ex.retained()
	if ex.log.metrics != nil {
		ex.log.metrics.retainedOutput.Add(-int64(freed))
	}
	for i, candidate := range sb.executions {
		if candidate == ex {
			copy(sb.executions[i:], sb.executions[i+1:])
			sb.executions[len(sb.executions)-1] = nil
			sb.executions = sb.executions[:len(sb.executions)-1]
			break
		}
	}
	return freed, true
}
