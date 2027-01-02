package driver

import (
	"context"
	"errors"
	"io"
	"net/netip"
	"time"
)

const (
	AgentDir  = "/opt/daiv"
	AgentPath = AgentDir + "/daiv-agent"

	BrowserAgentDir  = "/opt/daiv-agent"
	BrowserAgentPath = BrowserAgentDir + "/daiv-agent"

	// Containers of the engine reach the egress listener at its default bridge's address, from any network.
	EngineBridge       = "172.17.0.1/16"
	EngineEgressListen = "0.0.0.0:3128"
	EngineEgressURL    = "http://172.17.0.1:3128"
)

var (
	ErrNotFound    = errors.New("driver: sandbox not found")
	ErrUnavailable = errors.New("driver: sandbox unavailable")

	ErrImageUnavailable = errors.New("driver: image unavailable")
)

type Driver interface {
	Runtimes(ctx context.Context) ([]string, error)
	RuntimeCommand(ctx context.Context, name string) (path string, args []string, err error)
	DaemonName(ctx context.Context) (string, error)
	ListNodeServices(ctx context.Context) ([]NodeService, error)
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

	CreateBrowser(ctx context.Context, s BrowserSpec) (containerID string, err error)
	FindBrowser(ctx context.Context, node, sessionID string) (BrowserState, error)
	StartBrowser(ctx context.Context, id string) error
	StopBrowser(ctx context.Context, id string, timeout time.Duration) error
	RemoveBrowser(ctx context.Context, id string) error
	UpdateBrowser(ctx context.Context, id string, memoryBytes, nanoCPUs, pidsLimit int64) error
	ExecAs(ctx context.Context, id, user string, argv []string) (code int, stdout, stderr []byte, err error)
	CopyFiles(ctx context.Context, id string, files []InitFile) error
	PathExists(ctx context.Context, id, path string) (bool, error)
	ImagePresent(ctx context.Context, ref string) (bool, error)
	PullImage(ctx context.Context, ref string) error

	CreateEngine(ctx context.Context, s EngineSpec) (containerID string, err error)
	FindEngine(ctx context.Context, node, sessionID string) (EngineState, error)
	StartEngine(ctx context.Context, id string) error
	StopEngine(ctx context.Context, id string, timeout time.Duration) error
	RemoveEngine(ctx context.Context, id string) error
	ListEngines(ctx context.Context, node string) ([]OwnedRef, error)

	ListBrowsers(ctx context.Context, node string) ([]OwnedRef, error)
	ListWorkspaces(ctx context.Context, node string) ([]Workspace, error)
	RemoveWorkspace(ctx context.Context, name string) error

	EnsureDialer(ctx context.Context, s DialerSpec) (id string, err error)
	AttachDialer(ctx context.Context, id string, flags []string) (io.ReadWriteCloser, error)
	RemoveDialer(ctx context.Context, id string) error
	SelfImage(ctx context.Context, selfID string) (string, error)
	SelfNetworks(ctx context.Context, selfID string) ([]string, error)
	HostNetworks(ctx context.Context, dialerImage string) ([]netip.Prefix, error)
}

type DialerSpec struct {
	Image, Node, Network, LogLevel string
}

type NodeService struct {
	ID, Node, Kind string
	Started        time.Time
}

// OwnedRef is a session's browser or engine.
type OwnedRef struct {
	ID, SessionID string
}

type EngineSpec struct {
	Image, Node, Runtime, SessionID string
	Workspace                       string
	MemoryBytes, NanoCPUs           int64
	PidsLimit                       int64
	Env                             map[string]string
	AgentVolume                     string // "" = no agent volume
	InitFiles                       []InitFile
}

type EngineState struct {
	ID                 string
	Running, OOMKilled bool
	WorkspaceShared    bool // false: its runtime may cache the workspace as if nothing else changed it
}

type Workspace struct {
	Name      string
	CreatedAt time.Time
}

type BrowserSpec struct {
	Image, Node, Runtime, SessionID string
	MemoryBytes, NanoCPUs           int64
	PidsLimit                       int64
	AgentVolume                     string // "" = no agent volume
	InitFiles                       []InitFile
}

type BrowserState struct {
	ID                    string
	Running, OOMKilled    bool
	MemoryBytes, NanoCPUs int64
}

type SandboxSpec struct {
	Image, Node, Runtime, User string
	MemoryBytes, NanoCPUs      int64
	Env                        map[string]string
	PidsLimit                  int64
	AgentVolume                string // "" = no agent volume
	InitFiles                  []InitFile
	PruneDirs                  []string // nil = the agent's default list
	Docker                     bool     // the session has a Docker engine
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
	Docker          bool      // only Inspect fills it
	FinishedAt      time.Time // zero when unknown; only Inspect fills it
	Created         time.Time // zero when unknown
	Workspace       string
}
