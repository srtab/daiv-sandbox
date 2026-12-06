package driver

import (
	"context"
	"errors"
	"io"
	"time"
)

const (
	AgentDir  = "/opt/daiv"
	AgentPath = AgentDir + "/daiv-agent"
)

var (
	ErrNotFound    = errors.New("driver: sandbox not found")
	ErrUnavailable = errors.New("driver: sandbox unavailable")
)

type Driver interface {
	EnsureAgent(ctx context.Context, version string, binaries map[string][]byte) (volume string, err error)
	Create(ctx context.Context, s SandboxSpec) (containerID string, err error)
	Start(ctx context.Context, id string) error
	Stop(ctx context.Context, id string, timeout time.Duration) error
	Remove(ctx context.Context, id string, withWorkspace bool) error
	Inspect(ctx context.Context, id string) (State, error)
	List(ctx context.Context, node string) ([]State, error)
	ExecRoot(ctx context.Context, id string, argv []string, stdin io.Reader) (exitCode int, output []byte, err error)
	Attach(ctx context.Context, id string) (io.ReadWriteCloser, error)
	Pause(ctx context.Context, id string) error
	Unpause(ctx context.Context, id string) error
}

type SandboxSpec struct {
	Image, Node, Runtime, User string
	MemoryBytes, NanoCPUs      int64
	Env                        map[string]string
	PidsLimit                  int64
	AgentVolume                string // "" = no agent volume
	InitFiles                  []InitFile
}

type InitFile struct {
	Path     string
	Dir      bool
	Mode     int64
	UID, GID int
	Content  []byte
}

// State mirrors Docker: a paused sandbox is also Running.
type State struct {
	ID, Node        string
	Running, Paused bool
}
