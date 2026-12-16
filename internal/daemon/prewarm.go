package daemon

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"
)

const PendingStandbyCreatePrefix = "pending-create:standby:"

type PrewarmTarget struct {
	Image     string      `json:"image"`
	Count     int         `json:"count"`
	MemoryMB  int         `json:"memory_mb,omitempty"`
	PidsLimit int         `json:"pids_limit,omitempty"`
	NanoCPUs  int64       `json:"nano_cpus,omitempty"`
	Network   NetworkMode `json:"network,omitempty"`
	Runtime   string      `json:"runtime,omitempty"`
}

type prewarmKey struct {
	Image     string      `json:"image"`
	MemoryMB  int         `json:"memory_mb"`
	PidsLimit int         `json:"pids_limit"`
	NanoCPUs  int64       `json:"nano_cpus"`
	Network   NetworkMode `json:"network"`
	Runtime   string      `json:"runtime"`
}

func keyOf(spec ContainerSpec) prewarmKey {
	return prewarmKey{spec.Image, spec.MemoryMB, spec.PidsLimit, spec.NanoCPUs, spec.Network, spec.Runtime}
}

func (k prewarmKey) standbySpec(id, owner string) ContainerSpec {
	return ContainerSpec{Standby: true, Image: k.Image, MemoryMB: k.MemoryMB, PidsLimit: k.PidsLimit, NanoCPUs: k.NanoCPUs, Network: k.Network, Runtime: k.Runtime, Name: "execlet-" + id, Labels: map[string]string{OwnerLabelKey: owner, SandboxIDLabelKey: id}}
}

func (p DeploymentPolicy) prewarmTargets() (map[prewarmKey]int, error) {
	targets := map[prewarmKey]int{}
	budget := PolicyUsage{Sandboxes: min(p.MaxSandboxes, MaxSandboxes), MemoryMB: p.MemoryMB, NanoCPUs: p.NanoCPUs, Pids: p.Pids}
	for _, t := range p.Prewarm {
		name, alias := strings.CutPrefix(t.Image, "template:")
		if alias && !templateName.MatchString(name) || !alias && !templateDigest.MatchString(t.Image) {
			return nil, fmt.Errorf("prewarm %q requires a template name or immutable image digest", t.Image)
		}
		runtime := t.Runtime
		if len(p.Runtimes) > 0 {
			runtime = cmp.Or(runtime, p.Runtimes[0])
		}
		k := prewarmKey{t.Image, cmp.Or(t.MemoryMB, DefaultMemoryMB), cmp.Or(t.PidsLimit, DefaultPidsLimit), cmp.Or(t.NanoCPUs, min(int64(1_000_000_000), p.NanoCPUs)), cmp.Or(t.Network, p.Networks[0]), runtime}
		if (!alias && !p.allowsImage(t.Image)) || !slices.Contains(p.Networks, k.Network) || (k.Runtime != "" && !slices.Contains(p.Runtimes, k.Runtime)) || k.MemoryMB < MinMemoryMB || k.PidsLimit < MinPidsLimit || k.NanoCPUs <= 0 {
			return nil, fmt.Errorf("prewarm %q violates deployment limits", t.Image)
		}
		if t.Count < 1 || t.Count > budget.Sandboxes || int64(k.MemoryMB) > budget.MemoryMB/int64(t.Count) || int64(k.PidsLimit) > budget.Pids/int64(t.Count) || k.NanoCPUs > budget.NanoCPUs/int64(t.Count) {
			return nil, errors.New("prewarm targets exceed deployment budget")
		}
		budget.Sandboxes -= t.Count
		budget.MemoryMB -= int64(t.Count) * int64(k.MemoryMB)
		budget.Pids -= int64(t.Count) * int64(k.PidsLimit)
		budget.NanoCPUs -= int64(t.Count) * k.NanoCPUs
		targets[k] += t.Count
	}
	return targets, nil
}

type prewarmBatch struct {
	active int
	next   chan struct{}
}

func (b *PolicyBackend) takeReady(ctx context.Context, k prewarmKey) (string, string) {
	b.mu.Lock()
	if batch := b.starting[k]; len(b.ready[k]) == 0 && batch != nil && batch.active > 1 {
		deadline := time.After(100 * time.Millisecond)
		for len(b.ready[k]) == 0 && batch.active > 0 {
			if batch.next == nil {
				batch.next = make(chan struct{})
			}
			next := batch.next
			b.mu.Unlock()
			select {
			case <-ctx.Done():
				return "", ""
			case <-deadline:
				return "", ""
			case <-next:
			}
			b.mu.Lock()
		}
	}
	defer b.mu.Unlock()
	ids := b.ready[k]
	if len(ids) == 0 || ctx.Err() != nil {
		return "", ""
	}
	id := ids[len(ids)-1]
	b.ready[k] = ids[:len(ids)-1]
	if len(b.ready[k]) == 0 {
		delete(b.ready, k)
	}
	spec := b.allocations[id]
	spec.Standby = false
	b.allocations[id] = spec
	return id, spec.Labels[SandboxIDLabelKey]
}

func (b *PolicyBackend) putReady(k prewarmKey, id string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	spec := b.allocations[id]
	spec.Standby = true
	b.allocations[id] = spec
	b.ready[k] = append(b.ready[k], id)
}

func (b *PolicyBackend) standbyCount(k prewarmKey) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := 0
	for _, spec := range b.allocations {
		if spec.Standby && keyOf(spec) == k {
			n++
		}
	}
	return n
}

func (b *PolicyBackend) readyIDs(k prewarmKey) []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.ready[k])
}

func (b *PolicyBackend) discardReady(ctx context.Context, k prewarmKey, id string, retry func(string)) {
	b.mu.Lock()
	i := slices.Index(b.ready[k], id)
	if i < 0 {
		b.mu.Unlock()
		return
	}
	b.ready[k] = slices.Delete(b.ready[k], i, i+1)
	if len(b.ready[k]) == 0 {
		delete(b.ready, k)
	}
	b.mu.Unlock()
	cleanup, cancel := backendCtx(ctx)
	defer cancel()
	if err := b.Remove(cleanup, id); err != nil && !errors.Is(err, ErrNotFound) {
		retry(id)
	}
}

func (b *PolicyBackend) desiredPrewarm() map[prewarmKey]int {
	p := b.policy
	catalog, err := p.currentTemplates()
	if err != nil {
		catalog = nil
	}
	p.catalogPath = ""
	p.Templates = catalog
	targets := make(map[prewarmKey]int, len(b.targets))
	for key, count := range b.targets {
		image, err := p.ResolveImage(key.Image)
		if err != nil || !p.allowsImage(image) {
			continue
		}
		key.Image = image
		targets[key] += count
	}
	return targets
}

func (b *PolicyBackend) trimPrewarm(ctx context.Context, targets map[prewarmKey]int, retry func(string)) {
	b.mu.Lock()
	var excess []string
	for key, ids := range b.ready {
		keep := min(len(ids), targets[key])
		excess = append(excess, ids[keep:]...)
		if keep == 0 {
			delete(b.ready, key)
		} else {
			b.ready[key] = ids[:keep]
		}
	}
	b.mu.Unlock()
	if len(excess) == 0 {
		return
	}
	cleanup, cancel := backendCtx(ctx)
	defer cancel()
	for i, err := range RemoveContainers(cleanup, b, excess) {
		if err != nil && !errors.Is(err, ErrNotFound) {
			retry(excess[i])
		}
	}
}

func (b *PolicyBackend) requestRefill() {
	select {
	case b.refill <- struct{}{}:
	default:
	}
}

func (s *Sandboxes) createStandby(ctx context.Context, b *PolicyBackend, spec ContainerSpec) (string, error) {
	create, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
	defer cancel()
	stop := context.AfterFunc(ctx, func() {
		select {
		case <-time.After(BackendCallTimeout):
			cancel()
		case <-create.Done():
		}
	})
	defer stop()
	intent := standbyIntent{SandboxID: spec.Labels[SandboxIDLabelKey], Profile: keyOf(spec)}
	var checkpoint CreateCheckpoint
	if s.journal != nil {
		checkpoint = func(pending bool) error {
			if pending {
				return s.journal.write(intent.filename(), intent)
			}
			s.journal.remove(intent.filename())
			return s.journal.health()
		}
	}
	id, err := b.createReserved(create, spec, checkpoint)
	if err != nil && id != "" {
		if !strings.HasPrefix(id, PendingStandbyCreatePrefix) {
			intent.Container = id
			if s.journal != nil {
				if err := s.journal.write(intent.filename(), intent); err != nil {
					return "", err
				}
			}
		}
		s.queueRemoval(id, removalRetry{standby: &intent})
		return "", err
	}
	if clearErr := checkpoint.SetPending(false); clearErr != nil {
		return "", clearErr
	}
	return id, err
}

func (s *Sandboxes) drainPrewarm(ctx context.Context, b *PolicyBackend) {
	cleanup, cancel := backendCtx(context.WithoutCancel(ctx))
	defer cancel()
	b.trimPrewarm(cleanup, nil, s.queueStandbyRemoval)
	for {
		ids := s.pendingRemovals(true)
		if len(ids) == 0 {
			return
		}
		if cleanup.Err() != nil {
			slog.Warn("prewarm cleanup deferred to recovery", "owner", s.owner, "remaining", len(ids))
			return
		}
		if s.tryStartRemovalPass() {
			for _, id := range ids {
				s.retryRemoval(cleanup, id)
			}
			s.finishRemovalPass()
		}
		s.sleep(cleanup, 100*time.Millisecond)
	}
}

func (s *Sandboxes) maintainPrewarm(ctx context.Context, b *PolicyBackend) {
	type result struct {
		key  prewarmKey
		name string
		id   string
		err  error
	}
	type failure struct {
		delay time.Duration
		next  time.Time
	}
	failures := map[prewarmKey]failure{}
	backoff := func(key prewarmKey, err error) {
		if ctx.Err() != nil || time.Now().Before(failures[key].next) {
			return
		}
		delay := min(time.Minute, max(2*time.Second, 2*failures[key].delay))
		failures[key] = failure{delay, time.Now().Add(delay)}
		slog.WarnContext(ctx, "prewarm create deferred", "image", key.Image, "runtime", key.Runtime, "error_code", CodeOf(err), "retry_in", delay.String())
	}
	done := make(chan result, 2)
	active := 0
	finish := func(r result) {
		active--
		if r.err != nil {
			backoff(r.key, r.err)
			b.releaseAllocation(r.name)
		} else {
			if !time.Now().Before(failures[r.key].next) {
				delete(failures, r.key)
			}
			b.putReady(r.key, r.id)
		}
		b.mu.Lock()
		batch := b.starting[r.key]
		if batch.next != nil {
			close(batch.next)
			batch.next = nil
		}
		batch.active--
		if batch.active == 0 {
			delete(b.starting, r.key)
		}
		b.mu.Unlock()
	}
	defer func() {
		for active > 0 {
			finish(<-done)
		}
	}()
	tick := time.Tick(time.Second)
	for ctx.Err() == nil {
		targets := b.desiredPrewarm()
		b.trimPrewarm(ctx, targets, s.queueStandbyRemoval)
		maps.DeleteFunc(failures, func(k prewarmKey, _ failure) bool { return targets[k] == 0 })
		for key, count := range targets {
			if time.Now().Before(failures[key].next) {
				continue
			}
			for range count - b.standbyCount(key) {
				if active == cap(done) || ctx.Err() != nil {
					break
				}
				spec := key.standbySpec(newID("sbx_"), s.owner)
				if err := b.reserveCreate(spec); err != nil {
					if CodeOf(err) != CodeRateLimited {
						backoff(key, err)
					}
					break
				}
				b.mu.Lock()
				if b.starting[key] == nil {
					b.starting[key] = &prewarmBatch{}
				}
				b.starting[key].active++
				b.mu.Unlock()
				active++
				go func() {
					id, err := s.createStandby(ctx, b, spec)
					done <- result{key, spec.Name, id, err}
				}()
			}
		}
		select {
		case <-ctx.Done():
			return
		case r := <-done:
			finish(r)
		case <-b.refill:
		case <-tick:
			for key := range targets {
				for _, id := range b.readyIDs(key) {
					probe, cancel := backendCtx(ctx)
					live, err := b.Liveness(probe, id)
					cancel()
					if err == nil && live != LivenessRunning {
						b.discardReady(ctx, key, id, s.queueStandbyRemoval)
					}
				}
			}
		}
	}
}
