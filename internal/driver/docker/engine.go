package docker

import (
	"context"
	"fmt"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/versions"

	"github.com/srtab/daiv-sandbox/internal/driver"
)

const (
	engineSocket  = "/var/run/docker.sock"
	engineDataDir = "/var/lib/docker"
	workspaceHint = "dev.gvisor.spec.mount.workspace."
	// The first Docker API with HostConfig.Annotations.
	annotationsAPI = "1.43"
	// gVisor has no nftables, so the engine needs the image's legacy iptables first on PATH for its DNS rules.
	enginePath = "/usr/local/sbin/.iptables-legacy:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
)

// engineCaps is what gVisor documents for Docker inside a sandbox.
var engineCaps = []string{
	"AUDIT_WRITE", "CHOWN", "DAC_OVERRIDE", "FOWNER", "FSETID", "KILL", "MKNOD", "NET_ADMIN", "NET_BIND_SERVICE",
	"NET_RAW", "SETFCAP", "SETGID", "SETPCAP", "SETUID", "SYS_ADMIN", "SYS_CHROOT", "SYS_PTRACE",
}

// sharedMount keeps a volume coherent with its other containers under a runtime with --file-access-mounts=exclusive.
// gVisor finds the mount by its source on the host.
func sharedMount(source string) map[string]string {
	return map[string]string{
		workspaceHint + "source": source, workspaceHint + "type": "bind", workspaceHint + "share": "shared",
		workspaceHint + "options": "rw",
	}
}

// CheckEngineDaemon refuses a daemon that drops sharedMount's annotations without an error.
func (d *Driver) CheckEngineDaemon(ctx context.Context) error {
	ctx, cancel := d.callCtx(ctx)
	defer cancel()
	if _, err := d.c.Info(ctx); err != nil {
		return unavailable(err)
	}
	if v := d.c.ClientVersion(); versions.LessThan(v, annotationsAPI) {
		return fmt.Errorf("DAIV_SANDBOX_ENGINE_RUNTIME needs Docker 24 or later (API %s), but the API in use is %s", annotationsAPI, v)
	}
	return nil
}

func engineEntrypoint() []string {
	return []string{
		driver.AgentPath, "init", "--engine-socket", engineSocket, "--egress-listen", driver.EngineEgressListen, "--",
		"dockerd", "--host=unix://" + engineSocket, "--data-root=" + engineDataDir, "--bip=" + driver.EngineBridge,
		"--iptables=false", "--ip6tables=false",
	}
}

// CreateEngine must only be given a gVisor runtime: root with these capabilities on runc is root on the host.
func (d *Driver) CreateEngine(ctx context.Context, s driver.EngineSpec) (string, error) {
	workspace, err := d.volumePath(ctx, s.Workspace)
	if err != nil {
		return "", err
	}
	mounts := []mount.Mount{
		{Type: mount.TypeVolume, Target: engineDataDir},
		{Type: mount.TypeVolume, Source: s.Workspace, Target: workspaceDir},
	}
	if s.AgentVolume != "" {
		mounts = append(mounts, mount.Mount{Type: mount.TypeVolume, Source: s.AgentVolume, Target: driver.AgentDir, ReadOnly: true})
	}
	res := container.Resources{
		Memory: max(s.MemoryBytes, 0), MemorySwap: max(s.MemoryBytes, 0), NanoCPUs: max(s.NanoCPUs, 0),
	}
	if s.PidsLimit > 0 {
		hostPids := runscHostPids(s.PidsLimit)
		res.PidsLimit = &hostPids
	}
	dockerInit := false
	return d.createOwned(ctx, s.InitFiles,
		&container.Config{
			Image:      s.Image,
			User:       "0:0",
			Env:        append(envList(s.Env), "PATH="+enginePath),
			Entrypoint: engineEntrypoint(),
			Labels:     map[string]string{labelNode: s.Node, labelKind: kindEngine, labelOwner: s.SessionID},
		},
		&container.HostConfig{
			NetworkMode: "none",
			Init:        &dockerInit,
			CapDrop:     []string{"ALL"},
			CapAdd:      engineCaps,
			// gVisor applies this profile to the engine's own syscalls; Docker's default denies runc its mounts.
			SecurityOpt: []string{"seccomp=unconfined"},
			Runtime:     s.Runtime,
			Annotations: sharedMount(workspace),
			Resources:   res,
			Mounts:      mounts,
		})
}

func (d *Driver) volumePath(ctx context.Context, name string) (string, error) {
	ctx, cancel := d.callCtx(ctx)
	defer cancel()
	v, err := d.c.VolumeInspect(ctx, name)
	if err != nil {
		return "", unavailable(err)
	}
	return v.Mountpoint, nil
}

func (d *Driver) FindEngine(ctx context.Context, node, sessionID string) (driver.EngineState, error) {
	c, err := d.findOwned(ctx, kindEngine, node, sessionID)
	if err != nil {
		return driver.EngineState{}, err
	}
	st := driver.EngineState{ID: c.ID}
	if c.State != nil {
		st.Running, st.OOMKilled = c.State.Running, c.State.OOMKilled
	}
	if c.HostConfig != nil {
		st.WorkspaceShared = c.HostConfig.Annotations[workspaceHint+"share"] == "shared"
	}
	return st, nil
}

func (d *Driver) ListEngines(ctx context.Context, node string) ([]driver.OwnedRef, error) {
	return d.listOwned(ctx, kindEngine, node)
}

func (d *Driver) StartEngine(ctx context.Context, id string) error {
	return d.startKind(ctx, id, kindEngine)
}

func (d *Driver) StopEngine(ctx context.Context, id string, timeout time.Duration) error {
	return d.stopKind(ctx, id, kindEngine, timeout)
}

func (d *Driver) RemoveEngine(ctx context.Context, id string) error {
	return d.removeKind(ctx, id, kindEngine)
}
