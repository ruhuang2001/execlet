package daemon

import (
	"cmp"
	"context"
	"errors"
	"slices"
)

func (s *Sandboxes) backendFailure(_ context.Context, sb *sandbox, err error) error {
	if errors.Is(err, ErrNotFound) {
		saveErr := s.killLocked(sb, KillEvicted)
		s.confirmRemoval(sb.id, sb.container)
		if saveErr != nil {
			return saveErr
		}
		return errorf(CodeInvalidState, "sandbox %s was evicted", sb.id)
	}
	return backendError(err)
}

func (sb *sandbox) invalidState() error {
	return errorf(CodeInvalidState, "sandbox %s is %s", sb.id, sb.state)
}

func (sb *sandbox) snapshot() Sandbox {
	return Sandbox{
		AgentMode: cmp.Or(sb.agentMode, "legacy"), Protected: sb.protected,
		Mounts:                  slices.Clone(sb.opts.mounts),
		Runtime:                 sb.opts.runtime,
		MaxConcurrentExecutions: sb.opts.maxConcurrentExecutions,
		ID:                      sb.id,
		State:                   sb.state,
		Image:                   sb.opts.image,
		MemoryMB:                sb.opts.memoryMB,
		PidsLimit:               sb.opts.pidsLimit,
		NanoCPUs:                sb.opts.nanoCPUs,
		Network:                 sb.opts.network,
		TimeoutSeconds:          sb.opts.timeoutSeconds,
		TimeoutAction:           sb.opts.timeoutAction,
		IdleTimeoutSeconds:      sb.opts.idleTimeoutSeconds,
		IdleTimeoutAction:       sb.opts.idleTimeoutAction,
		CreatedAt:               sb.createdAt,
		ExpiresAt:               cloneTime(sb.expiresAt),
		KillReason:              cloneReason(sb.killReason),
	}
}
