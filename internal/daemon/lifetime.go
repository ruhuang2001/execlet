package daemon

import (
	"math"
	"time"
)

func validTimeoutSeconds(seconds int) bool {
	return seconds >= 0 && int64(seconds) <= math.MaxInt64/int64(time.Second)
}

func (sb *sandbox) restoreLifetimeLocked(live Liveness, now time.Time) {
	sb.state = StateRunning
	if live == LivenessPaused {
		sb.state = StatePaused
	}
	if sb.opts.timeoutSeconds == 0 || (sb.state == StatePaused && sb.opts.timeoutAction == ActionPause) {
		sb.expiresAt = nil
	} else if sb.expiresAt == nil {
		sb.initializeLifetimeLocked(now)
	}
}

func (sb *sandbox) initializeLifetimeLocked(now time.Time) {
	sb.expiresAt = nil
	if sb.opts.timeoutSeconds == 0 || sb.state == StateKilled || sb.state == StatePending {
		return
	}
	base := sb.createdAt
	if sb.opts.timeoutAction == ActionPause {
		if sb.state != StateRunning {
			return
		}
		base = now
	}
	sb.expiresAt = new(base.Add(time.Duration(sb.opts.timeoutSeconds) * time.Second))
}

func (sb *sandbox) pauseLifetimeLocked(now time.Time) {
	sb.state = StatePaused
	if sb.opts.timeoutAction == ActionPause {
		sb.expiresAt = nil
	}
	sb.lastActivity = now
	sb.dirty = true
}

func (sb *sandbox) resumeLifetimeLocked(now time.Time) {
	sb.state = StateRunning
	if sb.opts.timeoutAction == ActionPause {
		sb.initializeLifetimeLocked(now)
	}
	sb.lastActivity = now
	sb.dirty = true
}

type lifetimeUpdate struct {
	timeoutSeconds int
	expiresAt      *time.Time
	changed        bool
}

func (sb *sandbox) replaceLifetimeLocked(now time.Time, seconds int) lifetimeUpdate {
	update := lifetimeUpdate{timeoutSeconds: seconds, changed: true}
	if seconds > 0 && (sb.opts.timeoutAction != ActionPause || sb.state != StatePaused) {
		update.expiresAt = new(now.Add(time.Duration(seconds) * time.Second))
	}
	return update
}

func (sb *sandbox) extendLifetimeLocked(now time.Time, seconds int) lifetimeUpdate {
	update := lifetimeUpdate{timeoutSeconds: sb.opts.timeoutSeconds, expiresAt: sb.expiresAt}
	if seconds == 0 {
		return update
	}
	if sb.opts.timeoutAction == ActionPause && sb.state == StatePaused {
		if seconds > update.timeoutSeconds {
			update.timeoutSeconds = seconds
			update.changed = true
		}
		return update
	}
	deadline := now.Add(time.Duration(seconds) * time.Second)
	if update.expiresAt == nil || deadline.After(*update.expiresAt) {
		update.expiresAt = &deadline
		update.timeoutSeconds = max(update.timeoutSeconds, seconds)
		update.changed = true
	}
	return update
}

func (sb *sandbox) applyLifetimeUpdateLocked(update lifetimeUpdate) {
	sb.opts.timeoutSeconds = update.timeoutSeconds
	sb.expiresAt = update.expiresAt
	sb.dirty = true
}

func (sb *sandbox) deadlined(now time.Time) bool {
	return sb.expiresAt != nil && !now.Before(*sb.expiresAt)
}

func (sb *sandbox) idleFor(now time.Time) time.Duration {
	if sb.state != StateRunning || len(sb.running) != 0 || sb.streams > 0 ||
		sb.opts.idleTimeoutSeconds <= 0 {
		return -1
	}
	return now.Sub(sb.lastActivity)
}

func (sb *sandbox) dueTimeout(now time.Time) (reason KillReason, ok bool) {
	if sb.opts.timeoutSeconds > 0 && sb.deadlined(now) {
		return KillTimeout, true
	}
	if idle := sb.idleFor(now); idle >= 0 && idle >= time.Duration(sb.opts.idleTimeoutSeconds)*time.Second {
		return KillIdleTimeout, true
	}
	return "", false
}

func (sb *sandbox) timeoutAction(reason KillReason) Action {
	if reason == KillIdleTimeout {
		return sb.opts.idleTimeoutAction
	}
	return sb.opts.timeoutAction
}
