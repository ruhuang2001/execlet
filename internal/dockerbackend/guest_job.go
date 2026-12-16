package dockerbackend

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"errors"
	"io"
	"sync"
	"time"

	"github.com/ruhuang2001/execlet/internal/daemon"
	"github.com/ruhuang2001/execlet/internal/guestprotocol"
)

var errNativeUnsupported = errors.New("guest does not support native execution")

type guestProcess struct {
	g                          *guestSession
	id                         string
	pid                        int
	stdout, stderr             *bufferedStream
	done                       chan struct{}
	result                     protocol.Result
	err                        error
	token                      string
	stdoutOffset, stderrOffset int64
	ordered                    bool
	native                     bool
	once                       sync.Once
}

func (b *Backend) execGuest(ctx context.Context, g *guestSession, spec daemon.ExecSpec, files *execFiles) (daemon.Process, error) {
	id := spec.ExecutionID
	if id == "" {
		id = rand.Text()
	}
	req := protocol.Request{ID: id, Op: "start", OutputTail: spec.OutputTail, Command: spec.Command, Env: spec.Env, Dir: spec.Dir, Stdin: spec.Stdin, RecoveryToken: spec.RecoveryToken}
	if files != nil {
		req.Op = "start-native"
	} else {
		var hello protocol.Result
		if err := g.reader(id).call(ctx, 'H', protocol.Request{}, &hello); err != nil {
			g.closeReader(id)
			return nil, errors.Join(daemon.ErrStartNotSent, err)
		}
		if spec.RecoveryToken != "" && (!hello.Recoverable || hello.Version != protocol.Version) {
			g.closeReader(id)
			return nil, &daemon.Error{Code: daemon.CodeInvalidState, Message: "guest agent does not support durable executions"}
		}
	}
	if spec.TimeoutMS != nil {
		req.TimeoutMS = *spec.TimeoutMS
	}
	if spec.RecoveryDeadline != nil {
		req.RecoveryDeadline = *spec.RecoveryDeadline
		req.CancelGraceNS = int64(spec.RecoveryGrace)
	}
	var result protocol.Result
	if attempted, err := g.exchange(ctx, 'C', req, &result); err != nil {
		if !attempted {
			g.closeReader(id)
			if files != nil && errors.Is(err, protocol.ErrFrameTooLarge) {
				return nil, errNativeUnsupported
			}
			return nil, errors.Join(daemon.ErrStartNotSent, err)
		}
		if _, known := errors.AsType[*daemon.Error](err); known {
			g.closeReader(id)
			return nil, errors.Join(daemon.ErrStartRejected, err)
		}
		if spec.RecoveryToken != "" {
			g.closeReader(id)
			check, cancel := context.WithTimeout(context.WithoutCancel(ctx), daemon.BackendCallTimeout)
			defer cancel()
			proc, err := b.Reattach(check, g.id, id, spec.RecoveryToken, 0, 0, 0, spec.OutputTail)
			if err != nil {
				return nil, errors.Join(daemon.ErrStartUnconfirmed, err)
			}
			return proc, nil
		}
		if err = g.call(context.WithoutCancel(ctx), 'C', protocol.Request{ID: id, Op: "read"}, &result); err != nil {
			g.closeReader(id)
			return nil, errors.Join(daemon.ErrStartUnconfirmed, err)
		}
	}
	p := newGuestProcess(g, id, spec.RecoveryToken, result.PID, 0, 0, spec.OutputTail || files != nil)
	p.native = files != nil
	p.observe()
	if files != nil {
		return &process{b: b, execFiles: files, guest: p, stdout: p.stdout, stderr: p.stderr}, nil
	}
	return p, nil
}

func newGuestProcess(g *guestSession, id, token string, pid int, stdoutOffset, stderrOffset int64, ordered bool) *guestProcess {
	return &guestProcess{g: g, id: id, token: token, pid: pid, stdoutOffset: stdoutOffset, stderrOffset: stderrOffset,
		ordered: ordered || token != "", stdout: newBufferedStream(), stderr: newBufferedStream(), done: make(chan struct{})}
}

func (b *Backend) Reattach(ctx context.Context, containerID, executionID, token string, pid int, stdoutOffset, stderrOffset int64, outputTail bool) (daemon.Process, error) {
	g := b.guest(containerID)
	if g == nil || executionID == "" || token == "" {
		return nil, &daemon.Error{Code: daemon.CodeInvalidState, Message: "missing durable guest identity"}
	}
	var hello protocol.Result
	if err := g.call(ctx, 'H', protocol.Request{}, &hello); err != nil {
		if status, probeErr := b.captureExec(ctx, containerID, "0:0", []string{protocol.Binary, "probe"}, 4096); probeErr == nil && string(status) == "missing" {
			return nil, &daemon.Error{Code: daemon.CodeNotFound, Message: "guest agent socket is gone"}
		}
		return nil, err
	}
	if !hello.Recoverable || hello.Version != protocol.Version {
		return nil, &daemon.Error{Code: daemon.CodeInvalidState, Message: "guest agent cannot reattach executions"}
	}
	req := protocol.Request{ID: executionID, Op: "reattach", Challenge: rand.Text(), Offset: stdoutOffset, ErrOffset: stderrOffset, OutputTail: outputTail}
	var identity protocol.Result
	if err := g.call(ctx, 'C', req, &identity); err != nil {
		return nil, err
	}
	if identity.PID <= 0 || (pid != 0 && identity.PID != pid) || !hmac.Equal(identity.Proof, protocol.RecoveryProof(token, req.Challenge)) {
		return nil, &daemon.Error{Code: daemon.CodeInvalidState, Message: "guest execution identity mismatch"}
	}
	return newGuestProcess(g, executionID, token, identity.PID, stdoutOffset, stderrOffset, outputTail), nil
}

func (b *Backend) ForgetExecution(ctx context.Context, containerID, executionID, token string) error {
	g := b.guest(containerID)
	if g == nil || token == "" {
		return &daemon.Error{Code: daemon.CodeInvalidState, Message: "missing durable guest identity"}
	}
	err := g.forgetJob(ctx, executionID, token)
	if daemon.CodeOf(err) == daemon.CodeNotFound {
		return nil
	}
	return err
}

func (g *guestSession) forgetJob(ctx context.Context, executionID, token string) error {
	var result protocol.Result
	err := g.call(ctx, 'C', protocol.Request{ID: executionID, Op: "forget", RecoveryToken: token}, &result)
	if err == nil && !result.Done {
		return daemon.ErrGuestJobRunning
	}
	return err
}

func (p *guestProcess) observe() { p.once.Do(func() { go p.follow() }) }

func (p *guestProcess) follow() {
	defer close(p.done)
	defer func() { _ = p.stdout.Close() }()
	defer func() { _ = p.stderr.Close() }()
	defer p.g.closeReader(p.id)
	const shortWaitMS = 3
	reader := p.g
	req := protocol.Request{ID: p.id, Op: "read", WaitMS: 750, RecoveryToken: p.token, Offset: p.stdoutOffset, ErrOffset: p.stderrOffset}
	if p.native {
		req.WaitMS = shortWaitMS
	} else {
		reader = p.g.reader(p.id)
	}
	idleDelay := time.Millisecond
	retried := false
	for {
		var result protocol.Result
		err := reader.call(context.Background(), 'C', req, &result)
		if err != nil {
			check, stop := context.WithTimeout(context.Background(), daemon.BackendCallTimeout)
			state, livenessErr := p.g.b.Liveness(check, p.g.id)
			stop()
			if livenessErr == nil && state == daemon.LivenessPaused {
				retried = false
				time.Sleep(100 * time.Millisecond)
				continue
			}
			if p.native && reader != p.g {
				p.g.closeReader(p.id)
				reader, req.WaitMS = p.g, shortWaitMS
			} else if retried {
				p.err = errors.Join(daemon.ErrGuestLost, err)
				return
			}
			retried = true
			continue
		}
		retried = false
		outEnd := req.Offset + int64(len(result.Stdout))
		errEnd := req.ErrOffset + int64(len(result.Stderr))
		if result.Next > outEnd || result.ErrNext > errEnd {
			gap := &daemon.OutputGap{
				StdoutOffset: result.Next - int64(len(result.Stdout)),
				StderrOffset: result.ErrNext - int64(len(result.Stderr)),
			}
			p.stdout.resumeAt(gap)
			p.stderr.resumeAt(gap)
			p.stdout.waitForNextRead()
			p.stderr.waitForNextRead()
		}
		_, _ = p.stdout.Write(result.Stdout)
		if p.ordered && len(result.Stdout) != 0 {
			p.stdout.waitForNextRead()
		}
		_, _ = p.stderr.Write(result.Stderr)
		if p.ordered && len(result.Stderr) != 0 {
			p.stderr.waitForNextRead()
		}
		req.Offset = max(outEnd, result.Next)
		req.ErrOffset = max(errEnd, result.ErrNext)
		if result.Done && len(result.Stdout) == 0 && len(result.Stderr) == 0 {
			p.result = result
			if p.token == "" {
				if err := p.g.forgetJob(context.Background(), p.id, ""); err != nil && daemon.CodeOf(err) != daemon.CodeNotFound {
					p.g.b.deferCleanup(&execFiles{containerID: p.g.id, guestJob: p.id, exited: true, cleaned: true})
				}
			}
			return
		}
		if len(result.Stdout) == 0 && len(result.Stderr) == 0 && !result.Done {
			if req.WaitMS == shortWaitMS && idleDelay >= 4*time.Millisecond {
				reader = p.g.reader(p.id)
				req.WaitMS = 750
			}
			time.Sleep(idleDelay)
			idleDelay = min(25*time.Millisecond, 2*idleDelay)
		} else {
			idleDelay = time.Millisecond
		}
	}
}
func (p *guestProcess) Stdout() io.Reader { p.observe(); return p.stdout }
func (p *guestProcess) Stderr() io.Reader { p.observe(); return p.stderr }
func (p *guestProcess) PID() int          { return p.pid }
func (p *guestProcess) TimedOut() bool    { <-p.done; return p.result.Reason == "timeout" }
func (p *guestProcess) Killed() bool      { <-p.done; return p.result.Reason == "canceled" }
func (p *guestProcess) Wait() (int, error) {
	p.observe()
	<-p.done
	if p.err != nil {
		return -1, p.err
	}
	return p.result.ExitCode, nil
}
func (p *guestProcess) control(op string, grace time.Duration) (protocol.Result, error) {
	select {
	case <-p.done:
		return p.result, p.err
	default:
	}
	ctx, cancel := context.WithTimeout(context.Background(), daemon.BackendCallTimeout)
	defer cancel()
	var result protocol.Result
	err := p.g.call(ctx, 'K', protocol.Request{ID: p.id, Op: op, RecoveryToken: p.token, CancelGraceNS: int64(grace)}, &result)
	if daemon.CodeOf(err) == daemon.CodeNotFound {
		select {
		case <-p.done:
			return p.result, p.err
		case <-ctx.Done():
		}
	}
	return result, err
}
func (p *guestProcess) Signal(sig daemon.Signal) error {
	op := "kill"
	if sig == daemon.SignalTerm {
		op = "term"
	}
	_, err := p.control(op, 0)
	return err
}
func (p *guestProcess) KillManaged() (bool, error) {
	result, err := p.control("kill", 0)
	return result.Signaled, err
}

func (p *guestProcess) CancelWithGrace(grace time.Duration) (bool, error) {
	op := "cancel"
	if p.token == "" {
		op = "term"
	}
	result, err := p.control(op, grace)
	return result.Signaled, err
}

func (p *guestProcess) Exited() (bool, error) {
	result, err := p.control("status", 0)
	return result.Done, err
}

func (b *Backend) terminal(ctx context.Context, container string, req protocol.Request) (protocol.Result, error) {
	var result protocol.Result
	g := b.guest(container)
	if g == nil {
		return result, &daemon.Error{Code: daemon.CodeUnavailable, Message: "terminal requires an active guest agent"}
	}
	err := g.call(ctx, 'P', req, &result)
	return result, err
}
func (b *Backend) OpenTerminal(ctx context.Context, container, id string, spec daemon.ExecSpec, rows, cols uint16) error {
	_, err := b.terminal(ctx, container, protocol.Request{ID: id, Op: "start", Command: spec.Command, Env: spec.Env, Dir: spec.Dir, Rows: rows, Cols: cols})
	return err
}
func (b *Backend) TerminalInput(ctx context.Context, container, id string, data []byte) error {
	_, err := b.terminal(ctx, container, protocol.Request{ID: id, Op: "input", Data: data})
	return err
}
func (b *Backend) TerminalResize(ctx context.Context, container, id string, rows, cols uint16) error {
	_, err := b.terminal(ctx, container, protocol.Request{ID: id, Op: "resize", Rows: rows, Cols: cols})
	return err
}
func (b *Backend) ReadTerminal(ctx context.Context, container, id string, offset int64) ([]byte, int64, bool, error) {
	g := b.guest(container)
	if g == nil {
		return nil, 0, false, &daemon.Error{Code: daemon.CodeUnavailable, Message: "terminal requires guest agent"}
	}
	var r protocol.Result
	err := g.reader(id).call(ctx, 'P', protocol.Request{ID: id, Op: "read", Offset: offset, WaitMS: 750}, &r)
	return r.Stdout, r.Next, r.Done && len(r.Stdout) == 0, err
}
func (b *Backend) CloseTerminal(ctx context.Context, container, id string) error {
	_, err := b.terminal(ctx, container, protocol.Request{ID: id, Op: "close"})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, daemon.BackendCallTimeout)
	defer cancel()
	for {
		r, err := b.terminal(ctx, container, protocol.Request{ID: id, Op: "forget"})
		if err != nil || r.Done {
			if g := b.guest(container); g != nil {
				g.closeReader(id)
			}
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func (b *Backend) TerminalDone(ctx context.Context, container, id string) (bool, error) {
	r, err := b.terminal(ctx, container, protocol.Request{ID: id, Op: "status"})
	return r.Done, err
}

func (b *Backend) TerminalsEnabled() bool { return b.guestMode == "auto" }
