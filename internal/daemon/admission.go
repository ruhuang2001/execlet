package daemon

import (
	"context"
	"fmt"
	"strings"
	"time"
)

func (s *Sandboxes) reserve(id string) error {
	s.retryMu.Lock()
	defer s.retryMu.Unlock()
	if len(s.reservationLive) >= s.maxSandboxes {
		return errorf(CodeRateLimited,
			"all %d sandbox slots are reserved for creation, use or cleanup", s.maxSandboxes)
	}
	s.reservationLive[id] = true
	return nil
}

func (s *Sandboxes) forget(sb *sandbox) bool {
	sb.mu.Lock()
	defer sb.mu.Unlock()
	if s.retentionProtectedLocked(sb) {
		return false
	}
	return s.forgetLocked(sb)
}

func (s *Sandboxes) forgetLocked(sb *sandbox) bool {
	if sb.forgotten {
		return false
	}
	if s.journal != nil {
		history := sb.executions
		sb.executions = nil
		err := s.saveSandboxLocked(sb)
		sb.executions = history
		if err != nil {
			return false
		}
		for _, ex := range sb.executions {
			s.journal.removeExecution(sb.id, ex.id)
		}
		if s.journal.health() != nil {
			return false
		}
		s.journal.remove(sb.id + ".json")
		if s.journal.health() != nil {
			return false
		}
	}
	for _, ex := range sb.executions {
		if ex.log.metrics != nil {
			ex.log.metrics.retainedOutput.Add(-int64(ex.retained()))
		}
	}
	sb.forgotten = true
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.byID, sb.id)
	for i, other := range s.order {
		if other == sb {
			s.order = append(s.order[:i], s.order[i+1:]...)
			return true
		}
	}
	return false
}

func (s *Sandboxes) Create(ctx context.Context, req CreateRequest) (result Sandbox, retErr error) {
	start := time.Now()
	defer func() {
		outcome := "success"
		if retErr != nil {
			outcome = string(CodeOf(retErr))
		}
		s.metrics.observe("execlet_create_seconds{outcome="+fmt.Sprintf("%q", outcome)+"}", start)
	}()
	if err := s.durableReady(); err != nil {
		return Sandbox{}, err
	}
	if defaults, ok := s.backend.(interface {
		DefaultNetwork() NetworkMode
		DefaultNanoCPUs() int64
	}); ok {
		if req.Network == nil {
			req.Network = new(defaults.DefaultNetwork())
		}
		if req.NanoCPUs == nil {
			req.NanoCPUs = new(defaults.DefaultNanoCPUs())
		}
	}
	if defaults, ok := s.backend.(interface{ DefaultRuntime() string }); ok && req.Runtime == "" {
		req.Runtime = defaults.DefaultRuntime()
	}
	if req.Runtime != "" {
		if _, ok := s.backend.(interface{ DefaultRuntime() string }); !ok {
			return Sandbox{}, errorf(CodeInvalidRequest, "runtime selection requires a deployment policy")
		}
	}
	if req.Image != nil && strings.HasPrefix(*req.Image, "template:") {
		resolver, ok := s.backend.(interface{ ResolveImage(string) (string, error) })
		if !ok {
			return Sandbox{}, errorf(CodeInvalidRequest, "named templates require a deployment policy")
		}
		image, err := resolver.ResolveImage(*req.Image)
		if err != nil {
			return Sandbox{}, err
		}
		req.Image = &image
	}
	opts, err := req.resolve()
	if err != nil {
		return Sandbox{}, err
	}
	spec := ContainerSpec{Image: opts.image, Runtime: opts.runtime, MemoryMB: opts.memoryMB, PidsLimit: opts.pidsLimit, NanoCPUs: opts.nanoCPUs, Network: opts.network}
	var containerID, id string
	var pool *PolicyBackend
	if policy, ok := s.backend.(*PolicyBackend); ok && len(opts.mounts) == 0 && len(policy.targets) > 0 && policy.policy.allowsImage(spec.Image) {
		containerID, id = policy.takeReady(ctx, keyOf(spec))
		if id != "" {
			pool = policy
		} else if ctx.Err() != nil {
			return Sandbox{}, &Error{Code: CodeUnavailable, Message: "sandbox creation interrupted", Err: ctx.Err()}
		}
	}
	if id == "" {
		id = newID("sbx_")
	}
	spec.Name = "execlet-" + id
	spec.Labels = map[string]string{OwnerLabelKey: s.owner, SandboxIDLabelKey: id}
	returnStandby := func() {
		if pool != nil {
			pool.putReady(keyOf(spec), containerID)
		}
	}
	if err := s.reserve(id); err != nil {
		returnStandby()
		return Sandbox{}, err
	}
	spec.Mounts, err = s.volumes.bind(id, opts.mounts, volumeWritable)
	if err != nil {
		s.confirmRemoval(id, "")
		return Sandbox{}, err
	}

	now := s.now()
	sb := &sandbox{
		id:           id,
		opts:         opts,
		createdAt:    now,
		state:        StatePending,
		lastActivity: now,
		idempotency:  make(map[string]*execution),
		running:      make(map[string]*execution),
	}
	var checkpoint CreateCheckpoint
	if len(spec.Mounts) > 0 {
		sb.volumeCreatePhase = volumePreparing
		checkpoint = func(pending bool) error {
			sb.mu.Lock()
			defer sb.mu.Unlock()
			if sb.state != StatePending {
				return sb.invalidState()
			}
			sb.volumeCreatePhase = volumePreparing
			if pending {
				sb.volumeCreatePhase = volumeDispatching
			}
			return s.saveSandboxLocked(sb)
		}
	}

	s.mu.Lock()
	s.byID[id] = sb
	s.order = append(s.order, sb)
	s.mu.Unlock()

	sb.mu.Lock()
	err = s.saveSandboxLocked(sb)
	sb.mu.Unlock()
	if err != nil {
		s.confirmRemoval(id, "")
		returnStandby()
		s.forget(sb)
		return Sandbox{}, err
	}
	if containerID == "" {
		containerID, err = createWithCheckpoint(ctx, s.backend, spec, checkpoint)
	} else {
		var live Liveness
		live, err = s.liveness(ctx, containerID)
		if err == nil && live != LivenessRunning {
			err = errorf(CodeInvalidState, "standby container stopped before admission")
		}
	}
	sb.mu.Lock()
	sb.volumeCreatePhase = ""
	sb.container = containerID
	if err != nil || sb.state != StatePending {
		if persistErr := s.killLocked(sb, KillRequested); persistErr != nil && len(opts.mounts) > 0 {
			sb.state, sb.killReason = StatePending, nil
			sb.mu.Unlock()
			return Sandbox{}, persistErr
		}
		var cleanupErr error
		if containerID != "" {
			cleanupErr = s.removeOrQueue(context.WithoutCancel(ctx), id, containerID)
		} else {
			s.confirmRemoval(id, "")
		}
		out := sb.snapshot()
		sb.mu.Unlock()
		if err != nil {
			s.forget(sb)
			return Sandbox{}, backendError(err)
		}
		return out, cleanupErr
	}
	sb.agentMode, sb.protected = agentInfo(s.backend, containerID)
	sb.state = StateRunning
	sb.initializeLifetimeLocked(s.now())
	err = s.saveSandboxLocked(sb)
	if err != nil {
		if len(opts.mounts) == 0 {
			_ = s.terminateLocked(ctx, sb, KillEvicted)
		} else {
			sb.state, sb.expiresAt = StatePending, nil
		}
		sb.mu.Unlock()
		return Sandbox{}, err
	}
	out := sb.snapshot()
	sb.mu.Unlock()
	if pool != nil {
		pool.requestRefill()
	}
	return out, nil
}
