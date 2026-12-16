package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/creack/pty"
	"github.com/ruhuang2001/execlet/internal/guestprotocol"
	"golang.org/x/sys/unix"
)

type server struct {
	identity protocol.Identity
	mu       sync.Mutex
	jobs     map[string]*job
}
type job struct {
	cancelTimer    *time.Timer
	recoveryToken  string
	changed        chan struct{}
	mu             sync.Mutex
	pid            int
	terminal       *os.File
	done           bool
	exit           int
	reason         string
	stdout, stderr output
	tail           *jobTail
}
type output struct {
	changed chan struct{}
	head    int
	mu      sync.Mutex
	data    []byte
	base    int64
	rolling bool
}

func (o *output) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	const capBytes = (1 << 20) + 1
	n := len(p)
	if o.rolling && n >= capBytes {
		o.base += int64(len(o.data) + n - capBytes)
		o.data = append(o.data[:0], p[n-capBytes:]...)
		o.head = 0
	} else {
		room := capBytes - len(o.data)
		take := min(room, n)
		o.data = append(o.data, p[:take]...)
		if o.rolling && n > take {
			rest := p[take:]
			first := copy(o.data[o.head:], rest)
			copy(o.data, rest[first:])
			o.head = (o.head + len(rest)) % capBytes
			o.base += int64(len(rest))
		}
	}
	select {
	case o.changed <- struct{}{}:
	default:
	}
	return len(p), nil
}
func (o *output) read(offset int64) (data []byte, next int64) {
	o.mu.Lock()
	defer o.mu.Unlock()
	start := max(0, min(offset-o.base, int64(len(o.data))))
	size := min(int64(len(o.data))-start, int64(64<<10))
	if size > 0 {
		index := (o.head + int(start)) % len(o.data)
		data = make([]byte, size)
		n := copy(data, o.data[index:])
		copy(data[n:], o.data[:size-int64(n)])
	}
	return data, o.base + start + int64(len(data))
}
func (s *server) dispatch(kind byte, r protocol.Request) (protocol.Result, error) {
	if r.ID == "" {
		return protocol.Result{}, errors.New("missing job identity")
	}
	s.mu.Lock()
	j := s.jobs[r.ID]
	if (r.Op == "start" || r.Op == "start-native") && j == nil {
		var err error
		j, err = s.start(r, kind == 'P')
		if err != nil {
			s.mu.Unlock()
			return protocol.Result{}, err
		}
		s.jobs[r.ID] = j
	}
	if j == nil {
		s.mu.Unlock()
		return protocol.Result{}, &protocol.Error{Code: "not_found", Message: "unknown guest job"}
	}
	if r.Op == "reattach" {
		s.mu.Unlock()
		if kind != 'C' || j.recoveryToken == "" || r.Challenge == "" || j.tail == nil ||
			!j.tail.canResume(r) {
			return protocol.Result{}, &protocol.Error{Code: "invalid_state", Message: "guest job cannot resume from these cursors"}
		}
		return protocol.Result{PID: j.pid, Proof: protocol.RecoveryProof(j.recoveryToken, r.Challenge)}, nil
	}
	if j.recoveryToken != r.RecoveryToken {
		s.mu.Unlock()
		return protocol.Result{}, &protocol.Error{Code: "invalid_state", Message: "guest execution identity mismatch"}
	}
	if r.Op == "forget" {
		j.mu.Lock()
		if j.done {
			delete(s.jobs, r.ID)
		}
		j.mu.Unlock()
	}
	s.mu.Unlock()
	if r.Op == "read" {
		result := j.snapshot(r)
		if !result.Done && len(result.Stdout)+len(result.Stderr) == 0 && r.WaitMS > 0 {
			select {
			case <-j.changed:
			case <-time.After(time.Duration(min(r.WaitMS, 1000)) * time.Millisecond):
			}
			result = j.snapshot(r)
		}
		return result, nil
	}
	if r.Op == "input" {
		return protocol.Result{}, j.input(r.Data)
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	result := protocol.Result{PID: j.pid, Done: j.done, ExitCode: j.exit, Reason: j.reason}
	switch r.Op {
	case "start", "start-native", "forget", "status":
	case "cancel":
		if r.CancelGraceNS < 0 || j.recoveryToken == "" {
			return result, &protocol.Error{Code: "invalid_state", Message: "invalid durable cancellation"}
		}
		var err error
		result.Signaled, err = j.gracefulStop(time.Duration(r.CancelGraceNS), "canceled")
		return result, err
	case "close", "kill", "term":
		if !j.done {
			var err error
			result.Signaled, err = j.signal(r.Op)
			if err != nil {
				return result, err
			}
			if result.Signaled && j.reason == "" {
				j.reason = "canceled"
			}
		}
	case "resize":
		if j.done || j.terminal == nil {
			return result, &protocol.Error{Code: "invalid_state", Message: "terminal is closed"}
		}
		return result, pty.Setsize(j.terminal, &pty.Winsize{Rows: r.Rows, Cols: r.Cols})
	default:
		return result, errors.New("unknown guest job operation")
	}
	return result, nil
}

func (j *job) gracefulStop(grace time.Duration, reason string) (bool, error) {
	if j.done || j.cancelTimer != nil {
		return false, nil
	}
	j.cancelTimer = time.AfterFunc(grace, func() { j.escalate(reason) })
	sent, err := j.signal("term")
	if sent && err == nil && j.reason == "" {
		j.reason = reason
	}
	return sent, err
}

func (j *job) escalate(reason string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.done {
		return
	}
	sent, err := j.signal("kill")
	if err != nil {
		j.cancelTimer.Reset(100 * time.Millisecond)
		return
	}
	if sent && j.reason == "" {
		j.reason = reason
	}
}
func (s *server) start(r protocol.Request, terminal bool) (*job, error) {
	if len(r.Command) == 0 {
		return nil, errors.New("empty guest command")
	}
	id := s.identity
	var cmd *exec.Cmd
	if r.Op == "start-native" {
		cmd = exec.CommandContext(context.Background(), "/bin/sh", r.Command[1:]...)
		cmd.Dir = id.Dir
	} else {
		args := append([]string{"run", cmp.Or(r.Dir, id.Dir, "/")}, r.Command...)
		cmd = exec.CommandContext(context.Background(), protocol.Binary, args...)
		cmd.WaitDelay = time.Second
	}
	cmd.Env = append(os.Environ(), "HOME="+id.Home)
	if terminal && os.Getenv("TERM") == "" {
		cmd.Env = append(cmd.Env, "TERM=xterm-256color")
	}
	cmd.Env = append(cmd.Env, r.Env...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Credential: &syscall.Credential{Uid: id.UID, Gid: id.GID, Groups: id.Groups}}
	j := &job{changed: make(chan struct{}, 1), recoveryToken: r.RecoveryToken}
	j.stdout.changed, j.stderr.changed = j.changed, j.changed

	var readDone chan struct{}
	if terminal {
		j.stdout.rolling = true
		f, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: r.Rows, Cols: r.Cols})
		if err != nil {
			return nil, err
		}
		fd, err := unix.FcntlInt(f.Fd(), unix.F_DUPFD_CLOEXEC, 0)
		_ = f.Close()
		if err == nil {
			err = unix.SetNonblock(fd, true)
		}
		if err != nil {
			if fd >= 0 {
				_ = unix.Close(fd)
			}
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			return nil, err
		}
		f = os.NewFile(uintptr(fd), "guest-terminal")
		j.terminal = f
		readDone = make(chan struct{})
		go func() { defer close(readDone); _, _ = io.Copy(&j.stdout, f) }()
	} else {
		cmd.Stdout, cmd.Stderr = &j.stdout, &j.stderr
		if r.OutputTail || r.RecoveryToken != "" || r.Op == "start-native" {
			j.tail = &jobTail{changed: j.changed, keepPrefix: !r.OutputTail}
			cmd.Stdout, cmd.Stderr = tailWriter{j.tail, false}, tailWriter{j.tail, true}
		}
		if r.Op != "start-native" {
			cmd.Stdin = strings.NewReader(r.Stdin)
		}
		if err := cmd.Start(); err != nil {
			return nil, err
		}
	}
	j.pid = cmd.Process.Pid
	if r.Op == "start-native" {
		go func() {
			err := cmd.Wait()
			j.mu.Lock()
			defer j.mu.Unlock()
			j.finish(cmd, readDone, err)
		}()
		return j, nil
	}
	timeout := time.Duration(r.TimeoutMS) * time.Millisecond
	if !r.RecoveryDeadline.IsZero() {
		timeout = max(time.Nanosecond, time.Until(r.RecoveryDeadline))
	}
	go j.wait(cmd, readDone, timeout, time.Duration(r.CancelGraceNS))
	return j, nil
}

func members(session int) (live, stopped []int, err error) {
	files, err := os.ReadDir("/proc")
	if err != nil {
		return nil, nil, err
	}
	for _, f := range files {
		pid, err := strconv.Atoi(f.Name())
		if err != nil {
			continue
		}
		raw, err := os.ReadFile("/proc/" + f.Name() + "/stat")
		if err != nil {
			continue
		}
		_, tail, ok := strings.CutLast(string(raw), ") ")
		if !ok {
			continue
		}
		fields := strings.Fields(tail)
		if len(fields) < 4 || fields[3] != strconv.Itoa(session) || fields[0] == "Z" || fields[0] == "X" {
			continue
		}
		live = append(live, pid)
		if fields[0] == "T" || fields[0] == "t" {
			stopped = append(stopped, pid)
		}
	}
	return live, stopped, nil
}
func (j *job) signal(action string) (bool, error) {
	live, _, err := members(j.pid)
	if err != nil || len(live) == 0 {
		return false, err
	}
	if action == "term" {
		return true, syscall.Kill(-j.pid, syscall.SIGTERM)
	}
	until := time.Now().Add(time.Second)
	for {
		for _, pid := range live {
			_ = syscall.Kill(pid, syscall.SIGSTOP)
		}
		var stopped []int
		live, stopped, err = members(j.pid)
		if err != nil {
			return false, err
		}
		if len(live) == len(stopped) {
			for _, pid := range stopped {
				if err := syscall.Kill(pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
					return false, err
				}
			}
			return len(live) > 0, nil
		}
		if time.Now().After(until) {
			return false, errors.New("signal delivery unconfirmed")
		}
		time.Sleep(time.Millisecond)
	}
}
func (j *job) wait(cmd *exec.Cmd, readDone chan struct{}, timeout, grace time.Duration) {
	var deadline *time.Timer
	if timeout > 0 {
		deadline = time.AfterFunc(timeout, func() {
			j.mu.Lock()
			defer j.mu.Unlock()
			if !j.done {
				if grace > 0 {
					_, _ = j.gracefulStop(grace, "timeout")
					return
				}
				if sent, _ := j.signal("kill"); sent && j.reason == "" {
					j.reason = "timeout"
				}
			}
		})
		defer deadline.Stop()
	}
	var info unix.Siginfo
	for {
		err := unix.Waitid(unix.P_PID, j.pid, &info, unix.WEXITED|unix.WNOWAIT, nil)
		if !errors.Is(err, unix.EINTR) {
			break
		}
	}
	for {
		live, _, err := members(j.pid)
		if err != nil || len(live) == 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	j.finish(cmd, readDone, cmd.Wait())
}

func (j *job) finish(cmd *exec.Cmd, readDone chan struct{}, err error) {
	if j.tail != nil {
		j.tail.flush()
	}
	if cmd.ProcessState == nil {
		fmt.Fprintln(os.Stderr, err)
		j.exit = -1
	} else {
		j.exit = cmd.ProcessState.ExitCode()
		if status, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			j.exit = 128 + int(status.Signal())
		}
	}
	if j.terminal != nil {
		_ = j.terminal.SetReadDeadline(time.Now().Add(time.Second))
		<-readDone
		_ = j.terminal.Close()
	}
	j.done = true
	if j.cancelTimer != nil {
		j.cancelTimer.Stop()
	}
	select {
	case j.changed <- struct{}{}:
	default:
	}
}

func (j *job) input(data []byte) error {
	j.mu.Lock()
	f, done := j.terminal, j.done
	j.mu.Unlock()
	if f == nil || done {
		return &protocol.Error{Code: "invalid_state", Message: "terminal is closed"}
	}
	if err := f.SetWriteDeadline(time.Now().Add(time.Second)); err != nil {
		return err
	}
	n, err := f.Write(data)
	if err != nil {
		return fmt.Errorf("terminal accepted %d of %d input bytes: %w", n, len(data), err)
	}
	return nil
}

func (j *job) snapshot(r protocol.Request) protocol.Result {
	j.mu.Lock()
	defer j.mu.Unlock()
	out := protocol.Result{PID: j.pid, Done: j.done, ExitCode: j.exit, Reason: j.reason}
	if j.tail != nil {
		j.tail.read(r, &out)
		return out
	}
	out.Stdout, out.Next = j.stdout.read(r.Offset)
	out.Stderr, out.ErrNext = j.stderr.read(r.ErrOffset)
	return out
}
