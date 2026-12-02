package daemon

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type recoveryJob struct {
	Process
	output string
	done   chan struct{}
	code   int
	err    error
}

func (p *recoveryJob) Stdout() io.Reader { return strings.NewReader(p.output) }
func (*recoveryJob) Stderr() io.Reader   { return nil }
func (p *recoveryJob) Wait() (int, error) {
	<-p.done
	return p.code, p.err
}

type recoveryGuest struct {
	Backend
	jobs      map[string]*recoveryJob
	starts    int
	container string
	forgetErr error
}

func (b *recoveryGuest) Create(context.Context, ContainerSpec) (string, error) {
	b.container = "recovery-container"
	return b.container, nil
}
func (b *recoveryGuest) Owned(context.Context, string) ([]string, error) {
	if b.container == "" {
		return nil, nil
	}
	return []string{b.container}, nil
}
func (b *recoveryGuest) Remove(context.Context, string) error { b.container = ""; return nil }
func (*recoveryGuest) Liveness(context.Context, string) (Liveness, error) {
	return LivenessRunning, nil
}
func (*recoveryGuest) AgentInfo(string) (string, bool)                     { return "guest", true }
func (*recoveryGuest) OOMKillCount(context.Context, string) (int64, error) { return 0, nil }
func (b *recoveryGuest) Exec(_ context.Context, _ string, spec ExecSpec) (Process, error) {
	b.starts++
	p := &recoveryJob{output: spec.Command[0], done: make(chan struct{}), code: 16 + b.starts}
	b.jobs[spec.RecoveryToken] = p
	return p, nil
}
func (b *recoveryGuest) Reattach(_ context.Context, _, _, token string, _ int, offset, _ int64, _ bool) (Process, error) {
	p := b.jobs[token]
	if p == nil {
		return nil, ErrNotFound
	}
	return &recoveryJob{done: p.done, code: p.code, output: p.output[offset:]}, nil
}
func (b *recoveryGuest) ForgetExecution(_ context.Context, _, _, token string) error {
	if p := b.jobs[token]; p != nil {
		select {
		case <-p.done:
			delete(b.jobs, token)
		default:
			return ErrGuestJobRunning
		}
	}
	return b.forgetErr
}

func openRecoveryStore(t *testing.T, dir string, b *recoveryGuest, opts ...Option) *Sandboxes {
	t.Helper()
	j, err := OpenJournal(dir, "test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = j.Close() })
	s := New(b, append(opts, WithRunningRecovery(true), WithClassifierSleep(func(context.Context, time.Duration) bool { return true }))...)
	if err := s.Recover(t.Context(), j, b); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestRecoveryPreservesLegacyTailCursors(t *testing.T) {
	const id, token = "exe_0000000000000001", "legacy-guest-job-token"
	dir := filepath.Join(t.TempDir(), "state")
	p := &recoveryJob{output: "abcXYZ", code: 17, done: make(chan struct{})}
	close(p.done)
	b := &recoveryGuest{jobs: map[string]*recoveryJob{token: p}}
	s := openRecoveryStore(t, dir, b)
	sb, err := s.Create(t.Context(), CreateRequest{})
	if err != nil {
		t.Fatal(err)
	}
	manifest := storedSandbox{Version: 1, Sandbox: sb, Container: b.container, LastActivity: sb.CreatedAt, Executions: []string{id}}
	if err := s.journal.write(sb.ID+".json", manifest); err != nil {
		t.Fatal(err)
	}
	ex := Execution{ID: id, SandboxID: sb.ID, Command: []string{"witness"}, State: ExecRunning, StartedAt: sb.CreatedAt}
	base := sb.ID + "-" + id
	if err := s.journal.write(base+".json", storedExecution{Version: 2, OutputTail: true, RecoveryToken: token, Execution: ex}); err != nil {
		t.Fatal(err)
	}
	legacy := `{"version":1,"name":"` + base + `.events","events":[]}
{"after":0,"stream":"stdout","data":"YQ=="}
{"after":1,"stream":"stdout","resume_offset":3}
{"after":1,"stream":"stderr","resume_offset":0}
{"after":1,"stream":"stdout","data":"WA=="}
`
	if err := os.WriteFile(filepath.Join(dir, base+".events"), []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.journal.Close(); err != nil {
		t.Fatal(err)
	}
	s = openRecoveryStore(t, dir, b)
	st, err := s.Events(sb.ID, id, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var events []Event
	for {
		batch, done, err := st.Next(ctx)
		if err != nil {
			t.Fatal(err)
		}
		events = append(events, batch...)
		if done {
			break
		}
	}
	if len(events) != 3 || events[0].ID != 2 || string(events[0].Data) != "X" || events[1].ID != 3 || string(events[1].Data) != "YZ" || events[2].ID != 4 || events[2].Type != EventComplete {
		t.Fatalf("replay from legacy cursor 1: %+v", events)
	}
	if got := events[2].Execution; got == nil || got.StdoutOffset != 3 || got.Stdout != "XYZ" || !got.OutputTruncated || got.ExitCode == nil || *got.ExitCode != 17 {
		t.Fatalf("recovered execution: %+v", got)
	}
}

func startRecoveryJob(t *testing.T, s *Sandboxes, sandboxID, key string) *execution {
	t.Helper()
	ex, created, err := s.StartExecution(t.Context(), sandboxID, ExecuteRequest{Command: []string{key}, IdempotencyKey: key})
	if err != nil || !created {
		t.Fatalf("start %s: created=%v, err=%v", key, created, err)
	}
	_, job, err := s.execution(sandboxID, ex.ID)
	if err != nil {
		t.Fatal(err)
	}
	return job
}

func TestRecoveryRetainsGuestResultsUnderOutputPressure(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	b := &recoveryGuest{jobs: make(map[string]*recoveryJob)}
	budget := WithMaxRetainedOutputBytes(8)
	s := openRecoveryStore(t, dir, b, budget)
	sb, err := s.Create(t.Context(), CreateRequest{MaxConcurrentExecutions: new(2)})
	if err != nil {
		t.Fatal(err)
	}
	var jobs []*execution
	for _, key := range []string{"first", "second"} {
		ex := startRecoveryJob(t, s, sb.ID, key)
		stream, err := s.Events(sb.ID, ex.id, 0)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		events, _, err := stream.Next(ctx)
		cancel()
		stream.Close()
		if err != nil || len(events) != 1 || string(events[0].Data) != key {
			t.Fatalf("output before outage: %v, %v", events, err)
		}
		jobs = append(jobs, ex)
	}
	if err := os.Rename(dir, dir+"-offline"); err != nil {
		t.Fatal(err)
	}
	for _, ex := range jobs {
		close(b.jobs[ex.recoveryToken].done)
		<-ex.done
		got, err := s.GetExecution(sb.ID, ex.id)
		if err != nil || got.ExitCode != nil || got.TerminationReason == nil || *got.TerminationReason != ReasonUnknown {
			t.Fatalf("uncommitted result: %+v, %v", got, err)
		}
	}
	s.prune()
	if err := s.journal.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(dir+"-offline", dir); err != nil {
		t.Fatal(err)
	}
	restarted := openRecoveryStore(t, dir, b, budget)
	for i, ex := range jobs {
		_, restored, err := restarted.execution(sb.ID, ex.id)
		if err != nil {
			t.Fatal(err)
		}
		<-restored.done
		got, created, err := restarted.StartExecution(t.Context(), sb.ID, ExecuteRequest{Command: []string{ex.key}, IdempotencyKey: ex.key})
		if err != nil || created || got.ID != ex.id || got.Stdout != ex.key || got.ExitCode == nil || *got.ExitCode != 17+i || got.TerminationReason == nil || *got.TerminationReason != ReasonExited {
			t.Fatalf("recovered %s: %+v, created=%v, err=%v", ex.key, got, created, err)
		}
	}
	if b.starts != 2 || len(b.jobs) != 0 {
		t.Fatalf("guest starts=%d, retained jobs=%d", b.starts, len(b.jobs))
	}
}

func TestGuestLossPersistsRetirementBeforeJobOutcomes(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	b := &recoveryGuest{jobs: make(map[string]*recoveryJob)}
	s := openRecoveryStore(t, dir, b)
	sb, err := s.Create(t.Context(), CreateRequest{MaxConcurrentExecutions: new(2)})
	if err != nil {
		t.Fatal(err)
	}
	lost := startRecoveryJob(t, s, sb.ID, "lost")
	sibling := startRecoveryJob(t, s, sb.ID, "sibling")
	crashDir := filepath.Join(t.TempDir(), "state-at-last-completion")
	container := b.container
	pending := 2
	for _, ex := range []*execution{lost, sibling} {
		persist := ex.persist
		ex.persist = func(v Execution, events []Event) error {
			if err := persist(v, events); err != nil {
				return err
			}
			var manifest storedSandbox
			if err := s.journal.read(sb.ID+".json", &manifest); err != nil || manifest.Sandbox.State != StateKilled || manifest.Sandbox.KillReason == nil || *manifest.Sandbox.KillReason != KillEvicted {
				t.Errorf("crash after %s completed would restore sandbox as %s: %v", ex.key, manifest.Sandbox.State, err)
			}
			pending--
			if pending == 0 {
				return os.Rename(dir, crashDir)
			}
			return nil
		}
	}
	p := b.jobs[lost.recoveryToken]
	p.code, p.err = -1, ErrGuestLost
	close(p.done)
	<-lost.done
	<-sibling.done
	close(b.jobs[sibling.recoveryToken].done)
	for ex, reason := range map[*execution]Reason{lost: ReasonUnknown, sibling: ReasonEvicted} {
		got, err := s.GetExecution(sb.ID, ex.id)
		if err != nil || got.ExitCode != nil || got.TerminationReason == nil || *got.TerminationReason != reason || (ex == lost && !got.OutputTruncated) {
			t.Fatalf("%s after guest loss: %+v, %v", ex.key, got, err)
		}
	}
	if err := s.journal.Close(); err != nil {
		t.Fatal(err)
	}
	survivor := &recoveryGuest{container: container, jobs: make(map[string]*recoveryJob), forgetErr: errors.New("guest unreachable")}
	restarted := openRecoveryStore(t, crashDir, survivor)
	_, _, err = restarted.StartExecution(t.Context(), sb.ID, ExecuteRequest{Command: []string{"new"}, IdempotencyKey: "new-key"})
	if CodeOf(err) != CodeInvalidState || survivor.container != "" || survivor.starts != 0 {
		t.Fatalf("restart before container removal: start=%v, container=%q, dispatches=%d", err, survivor.container, survivor.starts)
	}
}

func TestRecoveryAllowsReuseAfterLostCleanupReply(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	b := &recoveryGuest{jobs: make(map[string]*recoveryJob), forgetErr: errors.New("lost cleanup reply")}
	s := openRecoveryStore(t, dir, b)
	sb, err := s.Create(t.Context(), CreateRequest{MaxConcurrentExecutions: new(1)})
	if err != nil {
		t.Fatal(err)
	}
	ex := startRecoveryJob(t, s, sb.ID, "original")
	close(b.jobs[ex.recoveryToken].done)
	<-ex.done
	if _, err := s.Get(sb.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.journal.Close(); err != nil {
		t.Fatal(err)
	}
	restarted := openRecoveryStore(t, dir, b)
	previous, err := restarted.GetExecution(sb.ID, ex.id)
	if err != nil || previous.ExitCode == nil || *previous.ExitCode != 17 {
		t.Fatalf("durable result: %+v, %v", previous, err)
	}
	next := startRecoveryJob(t, restarted, sb.ID, "different-key")
	close(b.jobs[next.recoveryToken].done)
	<-next.done
	if got, err := restarted.GetExecution(sb.ID, next.id); err != nil || got.ExitCode == nil || *got.ExitCode != 18 {
		t.Fatalf("replacement result: %+v, %v", got, err)
	}
}
