package docker

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math"
	"path"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/volume"
	"github.com/docker/docker/client"
	"github.com/docker/docker/pkg/stdcopy"

	"github.com/srtab/daiv-sandbox/internal/driver"
	"github.com/srtab/daiv-sandbox/internal/obs"
)

const (
	labelNode      = "daiv.sandbox.node"
	labelKind      = "daiv.sandbox.kind"
	labelComponent = "daiv.sandbox.component"
	labelWorkspace = "daiv.sandbox.workspace"
	labelOwner     = "daiv.sandbox.owner"
	labelDocker    = "daiv.sandbox.docker"
	kindSandbox    = "sandbox"
	kindBrowser    = "browser"
	kindEngine     = "engine"
	kindWorkspace  = "workspace"
	kindAgent      = "agent"

	componentSandboxd = "sandboxd"
	nodeEnvPrefix     = "DAIV_SANDBOX_NODE="

	agentVolumePrefix = "daiv-sandbox-agent-"
	workspacePrefix   = "daiv-sandbox-ws-"
	helperPrefix      = "daiv-sandbox-agent-fill-"
	helperImage       = "alpine:latest"
	workspaceDir      = "/workspace"
	workspaceHint     = "dev.gvisor.spec.mount.workspace."
	defaultUser       = "1000:1000"

	execOutputCap    = 1 << 20
	stderrTailCap    = 1 << 10
	pollInterval     = 5 * time.Millisecond
	attachStartLimit = 30 * time.Second
	helperStaleAfter = 30 * time.Second
	cleanupTimeout   = 30 * time.Second
	apiTimeout       = 15 * time.Second

	maxStderrLogBytes  = 1024
	defaultCallTimeout = 60 * time.Second
	defaultPullTimeout = 900 * time.Second

	// runsc's sentry and systrap stubs hold about 2.3 host pids per sandboxed process, so a host cap equal to
	// the process cap lets a fork bomb crash the whole sandbox; RLIMIT_NPROC caps the processes inside instead.
	runscHostPidsPerProcess = 4
	runscHostPidsBase       = 256
)

type Options struct {
	CallTimeout, PullTimeout time.Duration
	DockerConfig             string
}

type Driver struct {
	c                        *client.Client
	apiTimeout               time.Duration
	callTimeout, pullTimeout time.Duration
	auth                     dockerConfig
	warnedHelperHosts        sync.Map
}

var _ driver.Driver = (*Driver)(nil)

func New(o Options) (*Driver, error) {
	c, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		return nil, err
	}
	auth, err := loadDockerConfig(o.DockerConfig)
	if err != nil {
		_ = c.Close()
		return nil, err
	}
	d := &Driver{c: c, auth: auth, apiTimeout: apiTimeout, callTimeout: o.CallTimeout, pullTimeout: o.PullTimeout}
	if d.callTimeout <= 0 {
		d.callTimeout = defaultCallTimeout
	}
	if d.pullTimeout <= 0 {
		d.pullTimeout = defaultPullTimeout
	}
	return d, nil
}

func (d *Driver) callCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	t := d.callTimeout
	if t <= 0 {
		t = defaultCallTimeout
	}
	return context.WithTimeout(ctx, t)
}

func (d *Driver) Close() error {
	return d.c.Close()
}

func (d *Driver) Runtimes(ctx context.Context) ([]string, error) {
	ctx, cancel := d.callCtx(ctx)
	defer cancel()
	info, err := d.c.Info(ctx)
	if err != nil {
		return nil, fmt.Errorf("docker: reading registered runtimes: %w", err)
	}
	return slices.Sorted(maps.Keys(info.Runtimes)), nil
}

func (d *Driver) RuntimeCommand(ctx context.Context, name string) (string, []string, error) {
	ctx, cancel := d.callCtx(ctx)
	defer cancel()
	info, err := d.c.Info(ctx)
	if err != nil {
		return "", nil, fmt.Errorf("docker: reading registered runtimes: %w", err)
	}
	r := info.Runtimes[name]
	return r.Path, r.Args, nil
}

func (d *Driver) DaemonName(ctx context.Context) (string, error) {
	ctx, cancel := d.callCtx(ctx)
	defer cancel()
	info, err := d.c.Info(ctx)
	if err != nil {
		return "", fmt.Errorf("docker: reading the daemon name: %w", err)
	}
	return info.Name, nil
}

func (d *Driver) ListNodeServices(ctx context.Context) ([]driver.NodeService, error) {
	ctx, cancel := d.callCtx(ctx)
	defer cancel()
	cs, err := d.c.ContainerList(ctx, container.ListOptions{
		Filters: filters.NewArgs(filters.Arg("label", labelComponent+"="+componentSandboxd)),
	})
	if err != nil {
		return nil, unavailable(err)
	}
	out := make([]driver.NodeService, 0, len(cs))
	for _, c := range cs {
		svc := driver.NodeService{ID: c.ID, Kind: c.Labels[labelKind]}
		info, err := d.c.ContainerInspect(ctx, c.ID)
		if cerrdefs.IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, unavailable(err)
		}
		if info.State != nil && info.State.Restarting {
			continue
		}
		if info.Config != nil {
			for _, e := range info.Config.Env {
				if v, ok := strings.CutPrefix(e, nodeEnvPrefix); ok {
					svc.Node = v
				}
			}
		}
		if info.State != nil {
			svc.Started = parseDockerTime(info.State.StartedAt)
		}
		out = append(out, svc)
	}
	return out, nil
}

// EnsureAgent fills the volume through a helper container with a fixed name, so concurrent callers
// on one daemon take turns and a sandbox never execs a half-written binary.
func (d *Driver) EnsureAgent(ctx context.Context, version string, binaries map[string][]byte) (string, error) {
	if version == "" {
		return "", errors.New("docker: empty agent version")
	}
	files := make([]driver.InitFile, 0, len(binaries))
	for _, name := range slices.Sorted(maps.Keys(binaries)) {
		if name == "" || name == "." || name == ".." || path.Base(name) != name {
			return "", fmt.Errorf("docker: invalid agent file name %q", name)
		}
		files = append(files, driver.InitFile{Path: "/" + name, Mode: 0o555, Content: binaries[name]})
	}
	if err := d.ensureImage(ctx, helperImage); err != nil {
		return "", err
	}
	ctx, cancel := d.callCtx(ctx)
	defer cancel()
	vol := agentVolumePrefix + version
	_, err := d.c.VolumeCreate(ctx, volume.CreateOptions{Name: vol, Labels: map[string]string{labelKind: kindAgent}})
	if err != nil {
		return "", unavailable(err)
	}
	helper, err := d.createHelper(ctx, helperPrefix+version, vol)
	if err != nil {
		return "", err
	}
	defer d.forceRemove(ctx, helper)

	var stale []driver.InitFile
	for _, f := range files {
		st, err := d.c.ContainerStatPath(ctx, helper, driver.AgentDir+f.Path)
		if err != nil && !cerrdefs.IsNotFound(err) {
			return "", unavailable(err)
		}
		if err != nil || !st.Mode.IsRegular() || st.Mode.Perm() != 0o555 || st.Size != int64(len(f.Content)) {
			stale = append(stale, f)
		}
	}
	if len(stale) == 0 {
		return vol, nil
	}
	archive, err := initArchive(stale)
	if err != nil {
		return "", err
	}
	if err := d.c.CopyToContainer(ctx, helper, driver.AgentDir, archive, container.CopyToContainerOptions{}); err != nil {
		return "", unavailable(err)
	}
	return vol, nil
}

func (d *Driver) createHelper(ctx context.Context, name, vol string) (string, error) {
	for {
		resp, err := d.c.ContainerCreate(ctx,
			&container.Config{Image: helperImage, Labels: map[string]string{labelKind: kindAgent}},
			&container.HostConfig{
				NetworkMode: "none",
				Mounts: []mount.Mount{{
					Type: mount.TypeVolume, Source: vol, Target: driver.AgentDir,
					VolumeOptions: &mount.VolumeOptions{NoCopy: true},
				}},
			}, nil, nil, name)
		if err == nil {
			return resp.ID, nil
		}
		if !cerrdefs.IsConflict(err) {
			return "", unavailable(err)
		}
		if err := d.removeStaleHelper(ctx, name); err != nil {
			return "", err
		}
		if err := sleep(ctx, 100*time.Millisecond); err != nil {
			return "", unavailable(err)
		}
	}
}

func (d *Driver) removeStaleHelper(ctx context.Context, name string) error {
	c, err := d.c.ContainerInspect(ctx, name)
	if cerrdefs.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return unavailable(err)
	}
	if created, err := time.Parse(time.RFC3339Nano, c.Created); err == nil && time.Since(created) > helperStaleAfter {
		slog.Info("removing a stale agent helper", "name", name)
		err := d.c.ContainerRemove(ctx, c.ID, container.RemoveOptions{Force: true})
		if err != nil && !cerrdefs.IsNotFound(err) {
			return unavailable(err)
		}
	}
	return nil
}

func (d *Driver) Create(ctx context.Context, s driver.SandboxSpec) (string, error) {
	archive, err := initArchive(s.InitFiles)
	if err != nil {
		return "", err
	}
	if err := d.ensureImage(ctx, s.Image); err != nil {
		return "", err
	}
	ctx, cancel := d.callCtx(ctx)
	defer cancel()
	ws := workspacePrefix + randomHex(16)
	vol, err := d.c.VolumeCreate(ctx, volume.CreateOptions{
		Name:   ws,
		Labels: map[string]string{labelNode: s.Node, labelKind: kindWorkspace},
	})
	if err != nil {
		return "", unavailable(err)
	}
	id, err := d.createSandbox(ctx, s, vol)
	if err == nil && archive != nil {
		err = d.c.CopyToContainer(ctx, id, "/", archive, container.CopyToContainerOptions{})
	}
	if err != nil {
		if id != "" {
			d.forceRemove(ctx, id)
		}
		cctx, cancel := cleanupCtx(ctx)
		defer cancel()
		_ = d.c.VolumeRemove(cctx, ws, true)
		return "", unavailable(err)
	}
	return id, nil
}

// workspaceMount comes with the annotations that keep the volume coherent between the sandbox and its engine under a
// runtime with --file-access-mounts=exclusive. gVisor finds the mount by its source on the host.
func workspaceMount(v volume.Volume) (mount.Mount, map[string]string) {
	return mount.Mount{Type: mount.TypeVolume, Source: v.Name, Target: workspaceDir}, map[string]string{
		workspaceHint + "source": v.Mountpoint, workspaceHint + "type": "bind", workspaceHint + "share": "shared",
		workspaceHint + "options": "rw",
	}
}

func (d *Driver) createSandbox(ctx context.Context, s driver.SandboxSpec, ws volume.Volume) (string, error) {
	user := s.User
	if user == "" {
		user = defaultUser
	}
	wsMount, shared := workspaceMount(ws)
	mounts := []mount.Mount{wsMount}
	if s.AgentVolume != "" {
		mounts = append(mounts, mount.Mount{Type: mount.TypeVolume, Source: s.AgentVolume, Target: driver.AgentDir, ReadOnly: true})
	}
	res := container.Resources{Memory: max(s.MemoryBytes, 0), NanoCPUs: max(s.NanoCPUs, 0)}
	if s.PidsLimit > 0 {
		hostPids := s.PidsLimit
		if s.Runtime == "runsc" {
			hostPids = runscHostPids(s.PidsLimit)
			res.Ulimits = []*container.Ulimit{{Name: "nproc", Soft: s.PidsLimit, Hard: s.PidsLimit}}
		}
		res.PidsLimit = &hostPids
	}
	labels := map[string]string{labelNode: s.Node, labelKind: kindSandbox, labelWorkspace: ws.Name}
	if s.Docker {
		labels[labelDocker] = "true"
	}
	dockerInit := false
	resp, err := d.c.ContainerCreate(ctx,
		&container.Config{
			Image:      s.Image,
			User:       user,
			Env:        envList(s.Env),
			Entrypoint: sandboxEntrypoint(s),
			Labels:     labels,
		},
		&container.HostConfig{
			NetworkMode: "none",
			Init:        &dockerInit,
			CapDrop:     []string{"ALL"},
			SecurityOpt: []string{"no-new-privileges"},
			Runtime:     s.Runtime,
			Annotations: shared,
			Resources:   res,
			Mounts:      mounts,
		}, nil, nil, "")
	if err != nil {
		return "", err
	}
	return resp.ID, nil
}

func runscHostPids(limit int64) int64 { return limit*runscHostPidsPerProcess + runscHostPidsBase }

func (d *Driver) ensureImage(ctx context.Context, ref string) error {
	ok, err := d.ImagePresent(ctx, ref)
	if err != nil || ok {
		return err
	}
	return d.PullImage(ctx, ref)
}

func (d *Driver) ImagePresent(ctx context.Context, ref string) (bool, error) {
	ictx, cancel := context.WithTimeout(ctx, d.apiTimeout)
	defer cancel()
	_, err := d.c.ImageInspect(ictx, ref)
	if err == nil {
		return true, nil
	}
	if cerrdefs.IsNotFound(err) {
		return false, nil
	}
	return false, unavailable(err)
}

func (d *Driver) PullImage(ctx context.Context, ref string) error {
	pt := d.pullTimeout
	if pt <= 0 {
		pt = defaultPullTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, pt)
	defer cancel()
	encoded, helperOnly, err := d.auth.registryAuth(ref)
	if err != nil {
		return unavailable(err)
	}
	if helperOnly {
		d.warnHelperOnly(ref)
	}
	rc, err := d.c.ImagePull(ctx, ref, image.PullOptions{RegistryAuth: encoded})
	if err != nil {
		return unavailable(err)
	}
	defer rc.Close()
	dec := json.NewDecoder(rc)
	for {
		var msg struct {
			Error       string `json:"error"`
			ErrorDetail *struct {
				Message string `json:"message"`
			} `json:"errorDetail"`
		}
		if err := dec.Decode(&msg); err == io.EOF {
			return nil
		} else if err != nil {
			return unavailable(err)
		}
		if msg.ErrorDetail != nil && msg.Error == "" {
			msg.Error = msg.ErrorDetail.Message
		}
		if msg.Error != "" {
			return unavailable(fmt.Errorf("pull %s: %s", ref, msg.Error))
		}
	}
}

func (d *Driver) Start(ctx context.Context, id string) error {
	ctx, cancel := d.callCtx(ctx)
	defer cancel()
	c, err := d.container(ctx, id, kindSandbox)
	if err != nil {
		return err
	}
	return wrap(d.c.ContainerStart(ctx, c.ID, container.StartOptions{}))
}

func (d *Driver) Stop(ctx context.Context, id string, timeout time.Duration) error {
	ctx, cancel := d.callCtx(ctx)
	defer cancel()
	c, err := d.container(ctx, id, kindSandbox)
	if err != nil {
		return err
	}
	d.unpauseForKill(ctx, c)
	secs := int(math.Ceil(timeout.Seconds()))
	return wrap(d.c.ContainerStop(ctx, c.ID, container.StopOptions{Timeout: &secs}))
}

// unpauseForKill resumes a paused sandbox first: runsc refuses to signal a paused container.
func (d *Driver) unpauseForKill(ctx context.Context, c container.InspectResponse) {
	if c.State == nil || !c.State.Paused {
		return
	}
	if err := d.c.ContainerUnpause(ctx, c.ID); err != nil && !cerrdefs.IsNotFound(err) {
		slog.Warn("unpause before kill failed", "container", c.ID, "error", err)
	}
}

func (d *Driver) Pause(ctx context.Context, id string) error {
	ctx, cancel := d.callCtx(ctx)
	defer cancel()
	c, err := d.container(ctx, id, kindSandbox)
	if err != nil {
		return err
	}
	return wrap(d.c.ContainerPause(ctx, c.ID))
}

func (d *Driver) Unpause(ctx context.Context, id string) error {
	ctx, cancel := d.callCtx(ctx)
	defer cancel()
	c, err := d.container(ctx, id, kindSandbox)
	if err != nil {
		return err
	}
	return wrap(d.c.ContainerUnpause(ctx, c.ID))
}

func (d *Driver) Remove(ctx context.Context, id string, withWorkspace bool) error {
	ctx, cancel := d.callCtx(ctx)
	defer cancel()
	c, err := d.container(ctx, id, kindSandbox)
	if err != nil {
		return err
	}
	d.unpauseForKill(ctx, c)
	err = d.c.ContainerRemove(ctx, c.ID, container.RemoveOptions{Force: true, RemoveVolumes: true})
	if err != nil && !cerrdefs.IsNotFound(err) {
		return unavailable(err)
	}
	ws := c.Config.Labels[labelWorkspace]
	if !withWorkspace || !strings.HasPrefix(ws, workspacePrefix) {
		return nil
	}
	if err := d.c.VolumeRemove(ctx, ws, false); err != nil && !cerrdefs.IsNotFound(err) {
		return unavailable(err)
	}
	return nil
}

func (d *Driver) Inspect(ctx context.Context, id string) (driver.State, error) {
	c, err := d.container(ctx, id, kindSandbox)
	if err != nil {
		return driver.State{}, err
	}
	st := driver.State{ID: c.ID, Node: c.Config.Labels[labelNode], Created: parseDockerTime(c.Created)}
	if c.State != nil {
		st.Running, st.Paused = c.State.Running, c.State.Paused
		st.FinishedAt = parseDockerTime(c.State.FinishedAt)
	}
	st.Workspace = c.Config.Labels[labelWorkspace]
	st.Docker = c.Config.Labels[labelDocker] == "true"
	return st, nil
}

func parseDockerTime(s string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil || t.Year() <= 1 {
		return time.Time{}
	}
	return t
}

func (d *Driver) List(ctx context.Context, node string) ([]driver.State, error) {
	ctx, cancel := context.WithTimeout(ctx, d.apiTimeout)
	defer cancel()
	cs, err := d.c.ContainerList(ctx, container.ListOptions{
		All: true,
		Filters: filters.NewArgs(
			filters.Arg("label", labelKind+"="+kindSandbox),
			filters.Arg("label", labelNode+"="+node),
		),
	})
	if err != nil {
		return nil, unavailable(err)
	}
	out := make([]driver.State, 0, len(cs))
	for _, c := range cs {
		paused := c.State == container.StatePaused
		out = append(out, driver.State{
			ID:        c.ID,
			Node:      c.Labels[labelNode],
			Running:   c.State == container.StateRunning || paused,
			Paused:    paused,
			Workspace: c.Labels[labelWorkspace],
			Created:   time.Unix(c.Created, 0),
		})
	}
	return out, nil
}

// ExecRoot runs argv as uid 0, which still has no capabilities: the sandbox drops them all.
func (d *Driver) ExecRoot(ctx context.Context, id string, argv []string, stdin io.Reader) (int, []byte, error) {
	c, err := d.running(ctx, id, kindSandbox)
	if err != nil {
		return -1, nil, err
	}
	out := &cappedBuffer{limit: execOutputCap}
	code, err := d.exec(ctx, c.ID, "0", argv, stdin, out, out)
	if err != nil {
		return -1, nil, err
	}
	return code, out.Bytes(), nil
}

func (d *Driver) exec(ctx context.Context, cid, user string, argv []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	ex, err := d.c.ContainerExecCreate(ctx, cid, container.ExecOptions{
		User: user, Cmd: argv, AttachStdin: stdin != nil, AttachStdout: true, AttachStderr: true,
	})
	if err != nil {
		return -1, wrap(err)
	}
	resp, err := d.c.ContainerExecAttach(ctx, ex.ID, container.ExecAttachOptions{})
	if err != nil {
		return -1, wrap(err)
	}
	defer resp.Close()
	defer context.AfterFunc(ctx, resp.Close)()
	if stdin != nil {
		obs.Go("exec stdin copy", func() {
			_, _ = io.Copy(resp.Conn, stdin)
			_ = resp.CloseWrite()
		})
	}
	if _, err := stdcopy.StdCopy(stdout, stderr, resp.Reader); err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		return -1, unavailable(err)
	}
	for {
		st, err := d.c.ContainerExecInspect(ctx, ex.ID)
		if err != nil {
			return -1, wrap(err)
		}
		if !st.Running {
			return st.ExitCode, nil
		}
		if err := sleep(ctx, pollInterval); err != nil {
			return -1, unavailable(err)
		}
	}
}

// Attach returns ErrUnavailable when the attach process dies before Attach returns (e.g. a
// missing binary); if it dies later, the first Read fails with an error wrapping ErrUnavailable.
func (d *Driver) Attach(ctx context.Context, id string) (io.ReadWriteCloser, error) {
	c, err := d.running(ctx, id, "")
	if err != nil {
		return nil, err
	}
	agentPath := driver.AgentPath
	if c.Config.Labels[labelKind] == kindBrowser {
		agentPath = driver.BrowserAgentPath
	}
	user := c.Config.User
	if user == "" {
		user = defaultUser
	}
	return d.attachExec(ctx, c.ID, user, []string{agentPath, "attach"}, "agent attach")
}

// attachExec runs argv with its stdio as the returned stream, which ctx does not bound: only Close ends it.
func (d *Driver) attachExec(ctx context.Context, cid, user string, argv []string, name string) (io.ReadWriteCloser, error) {
	ex, err := d.c.ContainerExecCreate(ctx, cid, container.ExecOptions{
		User: user, Cmd: argv, AttachStdin: true, AttachStdout: true, AttachStderr: true,
	})
	if err != nil {
		return nil, wrap(err)
	}
	resp, err := d.c.ContainerExecAttach(ctx, ex.ID, container.ExecAttachOptions{})
	if err != nil {
		return nil, wrap(err)
	}
	if err := d.awaitExecStart(ctx, ex.ID, &resp, name); err != nil {
		resp.Close()
		return nil, err
	}
	return newAttachConn(resp, cid, name), nil
}

func (d *Driver) awaitExecStart(ctx context.Context, execID string, resp *types.HijackedResponse, name string) error {
	ctx, cancel := context.WithTimeout(ctx, attachStartLimit)
	defer cancel()
	for {
		st, err := d.c.ContainerExecInspect(ctx, execID)
		if err != nil {
			return wrap(err)
		}
		if st.Running && st.Pid != 0 {
			return nil
		}
		if !st.Running && (st.Pid != 0 || st.ExitCode != 0) {
			_ = resp.Conn.SetReadDeadline(time.Now().Add(time.Second))
			tail := &cappedBuffer{limit: stderrTailCap}
			_, _ = stdcopy.StdCopy(tail, tail, resp.Reader)
			return fmt.Errorf("%w: %s exited with code %d: %s",
				driver.ErrUnavailable, name, st.ExitCode, strings.TrimSpace(tail.String()))
		}
		if err := sleep(ctx, pollInterval); err != nil {
			return unavailable(err)
		}
	}
}

type attachConn struct {
	resp      types.HijackedResponse
	name      string
	stderr    *stderrLog
	left      int
	err       error
	closed    atomic.Bool
	closeOnce sync.Once
}

func newAttachConn(resp types.HijackedResponse, containerID, name string) *attachConn {
	stderr := &stderrLog{msg: name + " stderr", id: containerID[:min(12, len(containerID))], tail: cappedBuffer{limit: stderrTailCap}}
	return &attachConn{resp: resp, name: name, stderr: stderr}
}

func (a *attachConn) Read(p []byte) (int, error) {
	if a.closed.Load() {
		return 0, io.ErrClosedPipe
	}
	if a.err != nil {
		return 0, a.err
	}
	if len(p) == 0 {
		return 0, nil
	}
	for a.left == 0 {
		if err := a.nextFrame(); err != nil {
			return 0, a.end(err)
		}
	}
	n, err := a.resp.Reader.Read(p[:min(len(p), a.left)])
	a.left -= n
	if err != nil {
		err = a.end(err)
		if n > 0 {
			err = nil
		}
	}
	return n, err
}

func (a *attachConn) nextFrame() error {
	var hdr [8]byte
	if _, err := io.ReadFull(a.resp.Reader, hdr[:]); err != nil {
		return err
	}
	size := int(binary.BigEndian.Uint32(hdr[4:]))
	switch typ := stdcopy.StdType(hdr[0]); typ {
	case stdcopy.Stdin, stdcopy.Stdout:
		a.left = size
		return nil
	case stdcopy.Stderr, stdcopy.Systemerr:
		payload, err := io.ReadAll(io.LimitReader(a.resp.Reader, int64(size)))
		if err != nil {
			return err
		}
		if len(payload) < size {
			return io.ErrUnexpectedEOF
		}
		if typ == stdcopy.Systemerr {
			return fmt.Errorf("error from daemon in stream: %s", payload)
		}
		_, _ = a.stderr.Write(payload)
		return nil
	default:
		return fmt.Errorf("Unrecognized input header: %d", hdr[0])
	}
}

// end records why the stream ended; like stdcopy.StdCopy, it treats an end of file inside a frame as a clean end.
func (a *attachConn) end(err error) error {
	if a.closed.Load() {
		return io.ErrClosedPipe
	}
	msg := a.name + " ended"
	if !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		msg += ": " + err.Error()
	}
	if tail := strings.TrimSpace(a.stderr.tail.String()); tail != "" {
		msg += ": " + tail
	}
	a.err = fmt.Errorf("%w: %s", driver.ErrUnavailable, msg)
	return a.err
}

func (a *attachConn) Write(p []byte) (int, error) {
	n, err := a.resp.Conn.Write(p)
	if err != nil {
		err = fmt.Errorf("%w: %w", driver.ErrUnavailable, err)
	}
	return n, err
}

func (a *attachConn) Close() error {
	a.closeOnce.Do(func() {
		a.closed.Store(true)
		_ = a.resp.CloseWrite()
		a.resp.Close()
	})
	return nil
}

type stderrLog struct {
	msg, id string
	tail    cappedBuffer
}

func (s *stderrLog) Write(p []byte) (int, error) {
	line := bytes.TrimSpace(p)
	if len(line) > maxStderrLogBytes {
		line = line[:maxStderrLogBytes]
	}
	slog.Info(s.msg, "container", s.id, "stderr", string(line))
	return s.tail.Write(p)
}

// container inspects id and treats any container not labelled as kind as missing; an empty kind accepts a
// sandbox or a browser. It bounds the inspect so a daemon that stops answering fails every operation fast.
func (d *Driver) container(ctx context.Context, id, kind string) (container.InspectResponse, error) {
	ictx, cancel := context.WithTimeout(ctx, d.apiTimeout)
	defer cancel()
	c, err := d.c.ContainerInspect(ictx, id)
	if err != nil {
		return c, wrap(err)
	}
	got := ""
	if c.Config != nil {
		got = c.Config.Labels[labelKind]
	}
	if ok := (kind != "" && got == kind) || (kind == "" && (got == kindSandbox || got == kindBrowser || got == kindEngine)); !ok {
		return container.InspectResponse{}, fmt.Errorf("%w: container %s is not a %s", driver.ErrNotFound, id, kindName(kind))
	}
	return c, nil
}

func kindName(kind string) string {
	if kind == "" {
		return "sandbox, browser or engine"
	}
	return kind
}

func (d *Driver) running(ctx context.Context, id, kind string) (container.InspectResponse, error) {
	c, err := d.container(ctx, id, kind)
	if err != nil {
		return c, err
	}
	if c.State == nil || !c.State.Running || c.State.Paused {
		status := "unknown"
		if c.State != nil {
			status = string(c.State.Status)
		}
		return c, fmt.Errorf("%w: %s %s is %s", driver.ErrUnavailable, kindName(kind), id, status)
	}
	return c, nil
}

func (d *Driver) forceRemove(ctx context.Context, id string) {
	cctx, cancel := cleanupCtx(ctx)
	defer cancel()
	err := d.c.ContainerRemove(cctx, id, container.RemoveOptions{Force: true, RemoveVolumes: true})
	if err != nil && !cerrdefs.IsNotFound(err) {
		slog.Error("removing a container failed", "container", id, "error", err)
	}
}

func initArchive(files []driver.InitFile) (io.Reader, error) {
	if len(files) == 0 {
		return nil, nil
	}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	now := time.Now()
	for _, f := range files {
		name := strings.TrimPrefix(path.Clean(f.Path), "/")
		if !path.IsAbs(f.Path) || name == "" {
			return nil, fmt.Errorf("docker: init file path %q must be absolute and not /", f.Path)
		}
		hdr := &tar.Header{
			Name: name, Mode: f.Mode, Uid: f.UID, Gid: f.GID, ModTime: now,
			Typeflag: tar.TypeReg, Size: int64(len(f.Content)),
		}
		if f.Dir {
			hdr.Name, hdr.Typeflag, hdr.Size = name+"/", tar.TypeDir, 0
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return nil, err
		}
		if !f.Dir {
			if _, err := tw.Write(f.Content); err != nil {
				return nil, err
			}
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	return &buf, nil
}

type cappedBuffer struct {
	bytes.Buffer
	limit int
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if room := b.limit - b.Len(); room > 0 {
		b.Buffer.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}

func wrap(err error) error {
	if err != nil && cerrdefs.IsNotFound(err) {
		return fmt.Errorf("%w: %w", driver.ErrNotFound, err)
	}
	return unavailable(err)
}

func unavailable(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%w: %w", driver.ErrUnavailable, err)
}

func cleanupCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func envList(env map[string]string) []string {
	out := make([]string, 0, len(env))
	for _, k := range slices.Sorted(maps.Keys(env)) {
		out = append(out, k+"="+env[k])
	}
	return out
}

func randomHex(n int) string {
	b := make([]byte, n) //nolint:gocritic // a constant at every caller
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (d *Driver) CreateBrowser(ctx context.Context, s driver.BrowserSpec) (string, error) {
	var mounts []mount.Mount
	if s.AgentVolume != "" {
		mounts = append(mounts, mount.Mount{
			Type: mount.TypeVolume, Source: s.AgentVolume, Target: driver.BrowserAgentDir, ReadOnly: true,
		})
	}
	res := container.Resources{
		Memory: max(s.MemoryBytes, 0), MemorySwap: max(s.MemoryBytes, 0), NanoCPUs: max(s.NanoCPUs, 0),
	}
	if s.PidsLimit > 0 {
		res.PidsLimit = &s.PidsLimit
	}
	dockerInit := false
	return d.createOwned(ctx, s.InitFiles,
		&container.Config{
			Image:      s.Image,
			User:       defaultUser,
			Entrypoint: []string{driver.BrowserAgentPath, "init", "--browser"},
			Labels:     map[string]string{labelNode: s.Node, labelKind: kindBrowser, labelOwner: s.SessionID},
		},
		&container.HostConfig{
			NetworkMode: "none",
			Init:        &dockerInit,
			CapDrop:     []string{"ALL"},
			SecurityOpt: []string{"no-new-privileges"},
			Runtime:     s.Runtime,
			Resources:   res,
			Mounts:      mounts,
		})
}

// createOwned creates a session's browser or engine with files in it, and pulls its image when that is missing.
func (d *Driver) createOwned(ctx context.Context, files []driver.InitFile, cfg *container.Config, host *container.HostConfig) (string, error) {
	archive, err := initArchive(files)
	if err != nil {
		return "", err
	}
	ok, err := d.ImagePresent(ctx, cfg.Image)
	if err != nil {
		return "", err
	}
	if !ok {
		if err := d.PullImage(ctx, cfg.Image); err != nil {
			return "", fmt.Errorf("%w: %w", driver.ErrImageUnavailable, err)
		}
	}
	ctx, cancel := d.callCtx(ctx)
	defer cancel()
	resp, err := d.c.ContainerCreate(ctx, cfg, host, nil, nil, "")
	if err != nil {
		return "", unavailable(err)
	}
	if archive != nil {
		if err := d.c.CopyToContainer(ctx, resp.ID, "/", archive, container.CopyToContainerOptions{}); err != nil {
			d.forceRemove(ctx, resp.ID)
			return "", unavailable(err)
		}
	}
	return resp.ID, nil
}

func (d *Driver) FindBrowser(ctx context.Context, node, sessionID string) (driver.BrowserState, error) {
	c, err := d.findOwned(ctx, kindBrowser, node, sessionID)
	if err != nil {
		return driver.BrowserState{}, err
	}
	st := driver.BrowserState{ID: c.ID}
	if c.State != nil {
		st.Running, st.OOMKilled = c.State.Running, c.State.OOMKilled
	}
	if c.HostConfig != nil {
		st.MemoryBytes, st.NanoCPUs = c.HostConfig.Memory, c.HostConfig.NanoCPUs
	}
	return st, nil
}

func (d *Driver) findOwned(ctx context.Context, kind, node, sessionID string) (container.InspectResponse, error) {
	cs, err := d.listKind(ctx, kind, node, filters.Arg("label", labelOwner+"="+sessionID))
	if err != nil {
		return container.InspectResponse{}, err
	}
	if len(cs) == 0 {
		return container.InspectResponse{}, fmt.Errorf("%w: no %s for session %s", driver.ErrNotFound, kind, sessionID)
	}
	return d.container(ctx, cs[0].ID, kind)
}

func (d *Driver) listKind(ctx context.Context, kind, node string, extra ...filters.KeyValuePair) ([]container.Summary, error) {
	ctx, cancel := context.WithTimeout(ctx, d.apiTimeout)
	defer cancel()
	args := append([]filters.KeyValuePair{
		filters.Arg("label", labelKind+"="+kind),
		filters.Arg("label", labelNode+"="+node),
	}, extra...)
	cs, err := d.c.ContainerList(ctx, container.ListOptions{All: true, Filters: filters.NewArgs(args...)})
	if err != nil {
		return nil, unavailable(err)
	}
	return cs, nil
}

func (d *Driver) listOwned(ctx context.Context, kind, node string) ([]driver.OwnedRef, error) {
	cs, err := d.listKind(ctx, kind, node)
	if err != nil {
		return nil, err
	}
	out := make([]driver.OwnedRef, 0, len(cs))
	for _, c := range cs {
		out = append(out, driver.OwnedRef{ID: c.ID, SessionID: c.Labels[labelOwner]})
	}
	return out, nil
}

func (d *Driver) ListBrowsers(ctx context.Context, node string) ([]driver.OwnedRef, error) {
	return d.listOwned(ctx, kindBrowser, node)
}

func (d *Driver) ListWorkspaces(ctx context.Context, node string) ([]driver.Workspace, error) {
	ctx, cancel := context.WithTimeout(ctx, d.apiTimeout)
	defer cancel()
	resp, err := d.c.VolumeList(ctx, volume.ListOptions{Filters: filters.NewArgs(
		filters.Arg("label", labelKind+"="+kindWorkspace),
		filters.Arg("label", labelNode+"="+node),
	)})
	if err != nil {
		return nil, unavailable(err)
	}
	out := make([]driver.Workspace, 0, len(resp.Volumes))
	for _, v := range resp.Volumes {
		created, _ := time.Parse(time.RFC3339Nano, v.CreatedAt)
		out = append(out, driver.Workspace{Name: v.Name, CreatedAt: created})
	}
	return out, nil
}

func (d *Driver) RemoveWorkspace(ctx context.Context, name string) error {
	ctx, cancel := d.callCtx(ctx)
	defer cancel()
	if err := d.c.VolumeRemove(ctx, name, false); err != nil && !cerrdefs.IsNotFound(err) {
		return unavailable(err)
	}
	return nil
}

func (d *Driver) StartBrowser(ctx context.Context, id string) error {
	return d.startKind(ctx, id, kindBrowser)
}

func (d *Driver) StopBrowser(ctx context.Context, id string, timeout time.Duration) error {
	return d.stopKind(ctx, id, kindBrowser, timeout)
}

func (d *Driver) RemoveBrowser(ctx context.Context, id string) error {
	return d.removeKind(ctx, id, kindBrowser)
}

func (d *Driver) startKind(ctx context.Context, id, kind string) error {
	ctx, cancel := d.callCtx(ctx)
	defer cancel()
	c, err := d.container(ctx, id, kind)
	if err != nil {
		return err
	}
	return wrap(d.c.ContainerStart(ctx, c.ID, container.StartOptions{}))
}

func (d *Driver) stopKind(ctx context.Context, id, kind string, timeout time.Duration) error {
	ctx, cancel := d.callCtx(ctx)
	defer cancel()
	c, err := d.container(ctx, id, kind)
	if err != nil {
		return err
	}
	secs := int(math.Ceil(timeout.Seconds()))
	return wrap(d.c.ContainerStop(ctx, c.ID, container.StopOptions{Timeout: &secs}))
}

func (d *Driver) removeKind(ctx context.Context, id, kind string) error {
	ctx, cancel := d.callCtx(ctx)
	defer cancel()
	c, err := d.container(ctx, id, kind)
	if err != nil {
		return err
	}
	err = d.c.ContainerRemove(ctx, c.ID, container.RemoveOptions{Force: true, RemoveVolumes: true})
	if err != nil && !cerrdefs.IsNotFound(err) {
		return unavailable(err)
	}
	return nil
}

func (d *Driver) UpdateBrowser(ctx context.Context, id string, memoryBytes, nanoCPUs, pidsLimit int64) error {
	ctx, cancel := d.callCtx(ctx)
	defer cancel()
	c, err := d.container(ctx, id, kindBrowser)
	if err != nil {
		return err
	}
	mem := max(memoryBytes, 0)
	res := container.Resources{Memory: mem, MemorySwap: mem, NanoCPUs: max(nanoCPUs, 0)}
	if pidsLimit > 0 {
		res.PidsLimit = &pidsLimit
	}
	_, err = d.c.ContainerUpdate(ctx, c.ID, container.UpdateConfig{Resources: res})
	return wrap(err)
}

func (d *Driver) ExecAs(ctx context.Context, id, user string, argv []string) (int, []byte, []byte, error) {
	c, err := d.running(ctx, id, kindBrowser)
	if err != nil {
		return -1, nil, nil, err
	}
	stdout, stderr := &cappedBuffer{limit: execOutputCap}, &cappedBuffer{limit: execOutputCap}
	code, err := d.exec(ctx, c.ID, user, argv, nil, stdout, stderr)
	if err != nil {
		return -1, nil, nil, err
	}
	return code, stdout.Bytes(), stderr.Bytes(), nil
}

func (d *Driver) CopyFiles(ctx context.Context, id string, files []driver.InitFile) error {
	ctx, cancel := d.callCtx(ctx)
	defer cancel()
	c, err := d.container(ctx, id, "")
	if err != nil {
		return err
	}
	archive, err := initArchive(files)
	if err != nil || archive == nil {
		return err
	}
	return wrap(d.c.CopyToContainer(ctx, c.ID, "/", archive, container.CopyToContainerOptions{}))
}

func (d *Driver) PathExists(ctx context.Context, id, p string) (bool, error) {
	ctx, cancel := d.callCtx(ctx)
	defer cancel()
	c, err := d.container(ctx, id, "")
	if err != nil {
		return false, err
	}
	_, err = d.c.ContainerStatPath(ctx, c.ID, p)
	if cerrdefs.IsNotFound(err) {
		return false, nil
	}
	return err == nil, unavailable(err)
}

func (d *Driver) warnHelperOnly(ref string) {
	host, err := registryHost(ref)
	if err != nil {
		return
	}
	if _, seen := d.warnedHelperHosts.LoadOrStore(host, true); !seen {
		slog.Warn("docker config uses a credential helper, which sandboxd does not run; pulling anonymously", "registry", host)
	}
}

func sandboxEntrypoint(s driver.SandboxSpec) []string {
	args := []string{driver.AgentPath, "init"}
	if s.Docker {
		args = append(args, "--docker")
	}
	if len(s.PruneDirs) > 0 {
		args = append(args, "--prune-dirs", strings.Join(s.PruneDirs, ","))
	}
	return args
}
