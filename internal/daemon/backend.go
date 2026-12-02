package daemon

import (
	"context"
	"io"
	"time"

	"github.com/ruhuang2001/execlet/internal/filearchive"
)

type Signal int

const (
	SignalTerm Signal = iota + 1
	SignalKill
)

func (s Signal) String() string {
	switch s {
	case SignalTerm:
		return "SIGTERM"
	case SignalKill:
		return "SIGKILL"
	default:
		return "signal"
	}
}

type Liveness int

const (
	LivenessRunning Liveness = iota
	LivenessPaused
	LivenessStopped
	LivenessMissing
)

func (l Liveness) Alive() bool {
	return l == LivenessRunning || l == LivenessPaused
}

func (l Liveness) String() string {
	switch l {
	case LivenessRunning:
		return "running"
	case LivenessPaused:
		return "paused"
	case LivenessStopped:
		return "stopped"
	case LivenessMissing:
		return "missing"
	default:
		return "unknown"
	}
}

type ContainerSpec struct {
	Standby   bool
	Mounts    []BindMount
	Runtime   string
	Image     string
	MemoryMB  int
	PidsLimit int
	NanoCPUs  int64
	Network   NetworkMode
	Name      string
	Labels    map[string]string
}

type CreateCheckpoint func(mayHaveCreated bool) error

func (c CreateCheckpoint) SetPending(pending bool) error {
	if c == nil {
		return nil
	}
	return c(pending)
}

func createWithCheckpoint(ctx context.Context, b Backend, spec ContainerSpec, checkpoint CreateCheckpoint) (string, error) {
	if checkpoint != nil {
		if staged, ok := b.(interface {
			CreateWithCheckpoint(context.Context, ContainerSpec, CreateCheckpoint) (string, error)
		}); ok {
			return staged.CreateWithCheckpoint(ctx, spec, checkpoint)
		}
		if err := checkpoint(true); err != nil {
			return "", err
		}
	}
	return b.Create(ctx, spec)
}

type ExecSpec struct {
	RecoveryToken    string
	RecoveryDeadline *time.Time
	RecoveryGrace    time.Duration
	OutputTail       bool
	ExecutionID      string
	Command          []string
	Env              []string
	Dir              string
	Stdin            string
	TimeoutMS        *int64
}

type ReattachBackend interface {
	Reattach(ctx context.Context, containerID, executionID, token string, pid int, stdoutOffset, stderrOffset int64, outputTail bool) (Process, error)
	ForgetExecution(ctx context.Context, containerID, executionID, token string) error
}

type OutputGap struct {
	StdoutOffset, StderrOffset int64
}

func (*OutputGap) Error() string { return "guest output gap" }

type Process interface {
	Stdout() io.Reader
	Stderr() io.Reader
	Wait() (exitCode int, err error)
	Signal(sig Signal) error
}

type GracefulCanceler interface {
	ManagedProcess
	CancelWithGrace(time.Duration) (signaled bool, err error)
	Exited() (bool, error)
}

type Backend interface {
	Create(ctx context.Context, spec ContainerSpec) (containerID string, err error)
	Remove(ctx context.Context, containerID string) error
	Pause(ctx context.Context, containerID string) error
	Unpause(ctx context.Context, containerID string) error
	Exec(ctx context.Context, containerID string, spec ExecSpec) (Process, error)
	Liveness(ctx context.Context, containerID string) (Liveness, error)
	OOMKillCount(ctx context.Context, containerID string) (int64, error)
	ReadArchive(ctx context.Context, containerID, path string) ([]byte, error)
	WriteArchive(ctx context.Context, containerID, path string, archive *filearchive.Archive) error
	ListFiles(ctx context.Context, containerID, path, after string, limit int) ([]FileEntry, error)
	ReadFile(ctx context.Context, containerID, path string) ([]byte, error)
	WriteFile(ctx context.Context, containerID, path string, data []byte) (FileEntry, error)
}
