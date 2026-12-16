package daemon

import (
	"context"
	"sync"
	"time"
)

type Clock interface {
	Now() time.Time
}

type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }

type SleepFunc func(ctx context.Context, d time.Duration) bool

type Option func(*Sandboxes)

func WithClock(c Clock) Option { return func(s *Sandboxes) { s.clock = c } }

func WithCleanupInterval(d time.Duration) Option {
	return func(s *Sandboxes) { s.cleanupInterval = d }
}

func WithClassifierSleep(f SleepFunc) Option { return func(s *Sandboxes) { s.sleep = f } }

func WithOwnerLabel(owner string) Option { return func(s *Sandboxes) { s.owner = owner } }

func WithRunningRecovery(enabled bool) Option {
	return func(s *Sandboxes) { s.recoverRunning = enabled }
}

func WithCancelGrace(d time.Duration) Option { return func(s *Sandboxes) { s.cancelGrace = d } }

func WithCancelDeadline(d time.Duration) Option { return func(s *Sandboxes) { s.cancelDeadline = d } }

func WithMaxSandboxes(n int) Option { return func(s *Sandboxes) { s.maxSandboxes = n } }

func WithMaxRetainedSandboxes(n int) Option {
	return func(s *Sandboxes) { s.maxRetainedSandboxes = n }
}

func WithMaxRetainedOutputBytes(n int) Option {
	return func(s *Sandboxes) { s.maxRetainedOutput = n }
}

const OwnerLabelKey = "execlet.owner"
const SandboxIDLabelKey = "execlet.id"
const PendingVolumeCreatePrefix = "pending-volume-create:"

const (
	ambiguousWindow     = 2 * time.Second
	ambiguousInterval   = 50 * time.Millisecond
	ambiguousMinSamples = 3
	ambiguousSamples    = int(ambiguousWindow / ambiguousInterval)
)

type Sandboxes struct {
	backend        Backend
	metrics        metrics
	clock          Clock
	journal        *Journal
	recoverRunning bool
	jobs           ReattachBackend
	volumes        *volumes
	fingerprintKey [32]byte
	sleep          SleepFunc

	cleanupInterval time.Duration
	owner           string
	cancelGrace     time.Duration
	cancelDeadline  time.Duration

	maxSandboxes         int
	maxRetainedSandboxes int
	maxRetainedOutput    int

	mu    sync.Mutex
	byID  map[string]*sandbox
	order []*sandbox

	retryMu            sync.Mutex
	reservationLive    map[string]bool
	retryIDs           map[string]removalRetry
	removalPassRunning bool
	removalWorkers     sync.WaitGroup
}

const removalPassBudget = 2 * time.Second

func New(backend Backend, opts ...Option) *Sandboxes {
	s := &Sandboxes{
		backend:              backend,
		fingerprintKey:       invocationFingerprintKey,
		clock:                realClock{},
		cleanupInterval:      time.Second,
		cancelGrace:          2 * time.Second,
		cancelDeadline:       10 * time.Second,
		maxSandboxes:         MaxSandboxes,
		maxRetainedSandboxes: MaxRetainedSandboxes,
		maxRetainedOutput:    MaxRetainedOutputBytes,
		sleep:                sleepContext,
		byID:                 make(map[string]*sandbox),
		reservationLive:      make(map[string]bool),
		retryIDs:             make(map[string]removalRetry),
	}
	for _, opt := range opts {
		opt(s)
	}
	if s.cleanupInterval <= 0 || s.cleanupInterval > time.Second {
		s.cleanupInterval = time.Second
	}
	if s.cancelGrace <= 0 {
		s.cancelGrace = 2 * time.Second
	}
	if s.cancelDeadline <= s.cancelGrace {
		s.cancelDeadline = 10 * time.Second
	}
	if s.maxSandboxes <= 0 {
		s.maxSandboxes = MaxSandboxes
	}
	if s.maxRetainedSandboxes <= 0 {
		s.maxRetainedSandboxes = MaxRetainedSandboxes
	}
	if s.maxRetainedOutput <= 0 {
		s.maxRetainedOutput = MaxRetainedOutputBytes
	}
	return s
}

func sleepContext(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func (s *Sandboxes) now() time.Time { return s.clock.Now().UTC() }

type sandbox struct {
	agentMode string
	protected bool
	mu        sync.Mutex

	id                string
	container         string
	volumeCreatePhase volumeCreatePhase
	opts              sandboxOptions
	createdAt         time.Time

	state        State
	forgotten    bool
	dirty        bool
	killReason   *KillReason
	expiresAt    *time.Time
	lastActivity time.Time

	executions  []*execution
	running     map[string]*execution
	idempotency map[string]*execution

	terminals map[string]bool
	streams   int
}

func (sb *sandbox) pruneExecutionsLocked() {
	for len(sb.executions) > MaxExecutionsPerSandbox {
		if _, ok := sb.dropOldestLocked(); !ok {
			return
		}
	}
}

func (s *Sandboxes) Get(id string) (Sandbox, error) {
	sb, err := s.lookup(id)
	if err != nil {
		return Sandbox{}, err
	}
	sb.mu.Lock()
	defer sb.mu.Unlock()
	return sb.snapshot(), nil
}

func (s *Sandboxes) List() []Sandbox {
	s.mu.Lock()
	order := append([]*sandbox(nil), s.order...)
	s.mu.Unlock()

	out := make([]Sandbox, 0, len(order))
	for i := len(order) - 1; i >= 0; i-- {
		order[i].mu.Lock()
		out = append(out, order[i].snapshot())
		order[i].mu.Unlock()
	}
	return out
}

func (s *Sandboxes) Touch(id string) {
	sb, err := s.lookup(id)
	if err != nil {
		return
	}
	sb.mu.Lock()
	if sb.state == StateRunning || sb.state == StatePaused {
		sb.touchLocked(s.now())
	}
	sb.mu.Unlock()
}

func (sb *sandbox) touchLocked(now time.Time) {
	if sb.opts.idleTimeoutSeconds > 0 && !now.Equal(sb.lastActivity) {
		sb.dirty = true
	}
	sb.lastActivity = now
}

func (s *Sandboxes) OpenStream(id string) (closeStream func(), err error) {
	sb, err := s.lookup(id)
	if err != nil {
		return nil, err
	}
	sb.mu.Lock()
	if sb.streams >= MaxStreamsPerSandbox {
		sb.mu.Unlock()
		return nil, errorf(CodeRateLimited, "sandbox %s has reached its open event stream limit", id)
	}
	sb.streams++
	s.metrics.activeStreams.Add(1)
	if sb.state == StateRunning || sb.state == StatePaused {
		sb.touchLocked(s.now())
	}
	sb.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			sb.mu.Lock()
			sb.streams--
			if sb.state == StateRunning || sb.state == StatePaused {
				sb.touchLocked(s.now())
			}
			sb.mu.Unlock()
			s.metrics.activeStreams.Add(-1)
		})
	}, nil
}

func (s *Sandboxes) Shutdown(ctx context.Context) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownBudget)
	defer cancel()

	var wg sync.WaitGroup
	sem := make(chan struct{}, shutdownWorkers)
	for _, sb := range s.sandboxesInCreationOrder() {
		sb.mu.Lock()
		if sb.state == StateKilled && !s.retentionProtectedLocked(sb) {
			sb.mu.Unlock()
			continue
		}
		_ = s.killLocked(sb, KillRequested)
		container := sb.container
		sb.mu.Unlock()
		if container == "" {
			continue
		}
		sem <- struct{}{}
		wg.Go(func() {
			defer func() { <-sem }()
			_ = s.removeOrQueue(ctx, sb.id, container)
		})
	}
	wg.Wait()
	if s.tryStartRemovalPass() {
		s.runRemovalPass(ctx)
		s.finishRemovalPass()
	}

	s.mu.Lock()
	s.byID = make(map[string]*sandbox)
	s.order = nil
	s.mu.Unlock()
}

const (
	shutdownBudget  = 10 * time.Second
	shutdownWorkers = 8
)

func (s *Sandboxes) lookup(id string) (*sandbox, error) {
	s.mu.Lock()
	sb := s.byID[id]
	s.mu.Unlock()
	if sb == nil {
		return nil, errorf(CodeNotFound, "sandbox %s does not exist", id)
	}
	return sb, nil
}
