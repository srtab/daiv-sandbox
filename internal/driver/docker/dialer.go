package docker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/netip"
	"slices"
	"strings"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/pkg/stdcopy"

	"github.com/srtab/daiv-sandbox/internal/driver"
)

const (
	labelNetwork     = "daiv.sandbox.network"
	kindDialer       = "dialer"
	kindHostNetworks = "host-networks"
	dialerPrefix     = "daiv-sandbox-dialer-"
	dialerBinary     = "/usr/local/bin/egress-dialer"
	dialerUser       = "1001:1001"
	dialerRuntime    = "runc"

	dialerHealthInterval = 30 * time.Second
	dialerHealthTimeout  = 5 * time.Second
	dialerHealthRetries  = 3
)

// s.Image may be a tag: a dialer is kept only while its image ID is the one the tag names now.
func (d *Driver) EnsureDialer(ctx context.Context, s driver.DialerSpec) (string, error) {
	ctx, cancel := d.callCtx(ctx)
	defer cancel()
	img, err := d.c.ImageInspect(ctx, s.Image)
	if err != nil {
		return "", fmt.Errorf("dialer image %s: %w", s.Image, wrap(err))
	}
	cs, err := d.c.ContainerList(ctx, container.ListOptions{
		All: true,
		Filters: filters.NewArgs(
			filters.Arg("label", labelKind+"="+kindDialer),
			filters.Arg("label", labelNode+"="+s.Node),
		),
	})
	if err != nil {
		return "", unavailable(err)
	}
	keep := ""
	for _, c := range cs {
		problem := d.dialerProblem(ctx, c, img.ID, s)
		if keep == "" && problem == "" {
			keep = c.ID
			continue
		}
		if problem == "" {
			problem = "a second dialer"
		}
		slog.Info("removing an egress dialer", "container", c.ID[:min(12, len(c.ID))], "reason", problem)
		if err := d.removeDialer(ctx, c.ID); err != nil {
			return "", err
		}
	}
	if keep != "" {
		return keep, nil
	}
	return d.createDialer(ctx, s, img)
}

// The network is compared by label, not HostConfig.NetworkMode, which Docker rewrites ("default" becomes "bridge").
func (d *Driver) dialerProblem(ctx context.Context, c container.Summary, imageID string, s driver.DialerSpec) string {
	switch {
	case c.ImageID != imageID:
		return "runs image " + c.ImageID
	case c.Labels[labelNetwork] != s.Network:
		return "on network " + c.Labels[labelNetwork]
	}
	info, err := d.c.ContainerInspect(ctx, c.ID)
	switch {
	case err != nil:
		return "inspect failed: " + err.Error()
	case info.State == nil || !info.State.Running || info.State.Paused || info.State.Restarting:
		return "not running"
	case info.State.Health != nil && info.State.Health.Status == container.Unhealthy:
		return "unhealthy"
	case s.LogLevel != "" && (info.Config == nil || !slices.Contains(info.Config.Env, logLevelEnv(s.LogLevel))):
		return "another log level"
	}
	return ""
}

func logLevelEnv(level string) string { return "DAIV_SANDBOX_LOG_LEVEL=" + level }

func (d *Driver) createDialer(ctx context.Context, s driver.DialerSpec, img image.InspectResponse) (string, error) {
	var env []string
	if s.LogLevel != "" {
		env = []string{logLevelEnv(s.LogLevel)}
	}
	// Docker gives a container an anonymous volume for each VOLUME of its image that no mount covers.
	var mounts []mount.Mount
	if img.Config != nil {
		for _, target := range slices.Sorted(maps.Keys(img.Config.Volumes)) {
			mounts = append(mounts, mount.Mount{Type: mount.TypeTmpfs, Target: target, ReadOnly: true})
		}
	}
	cfg := &container.Config{
		Image:      img.ID,
		User:       dialerUser,
		Env:        env,
		Entrypoint: []string{dialerBinary, "wait"},
		Labels:     map[string]string{labelKind: kindDialer, labelNode: s.Node, labelNetwork: s.Network},
		Healthcheck: &container.HealthConfig{
			Test:     []string{"CMD", dialerBinary, "healthcheck"},
			Interval: dialerHealthInterval, Timeout: dialerHealthTimeout, Retries: dialerHealthRetries,
		},
	}
	hc := &container.HostConfig{
		NetworkMode:    container.NetworkMode(s.Network),
		Runtime:        dialerRuntime,
		CapDrop:        []string{"ALL"},
		SecurityOpt:    []string{"no-new-privileges"},
		ReadonlyRootfs: true,
		RestartPolicy:  container.RestartPolicy{Name: container.RestartPolicyUnlessStopped},
		Mounts:         mounts,
	}
	name := dialerPrefix + s.Node
	resp, err := d.c.ContainerCreate(ctx, cfg, hc, nil, nil, name)
	if cerrdefs.IsConflict(err) {
		slog.Info("removing the container that holds the egress dialer's name", "name", name)
		if err := d.removeDialer(ctx, name); err != nil {
			return "", err
		}
		resp, err = d.c.ContainerCreate(ctx, cfg, hc, nil, nil, name)
	}
	if err != nil {
		return "", unavailable(err)
	}
	if err := d.c.ContainerStart(ctx, resp.ID, container.StartOptions{}); err != nil {
		d.forceRemove(ctx, resp.ID)
		return "", unavailable(err)
	}
	slog.Info("egress dialer started", "container", resp.ID[:min(12, len(resp.ID))], "image", img.ID, "network", s.Network)
	return resp.ID, nil
}

func (d *Driver) removeDialer(ctx context.Context, id string) error {
	err := d.c.ContainerRemove(ctx, id, container.RemoveOptions{Force: true, RemoveVolumes: true})
	if err != nil && !cerrdefs.IsNotFound(err) {
		return unavailable(err)
	}
	return nil
}

func (d *Driver) AttachDialer(ctx context.Context, id string, flags []string) (io.ReadWriteCloser, error) {
	ctx, cancel := d.callCtx(ctx)
	defer cancel()
	c, err := d.running(ctx, id, kindDialer)
	if err != nil {
		return nil, err
	}
	return d.attachExec(ctx, c.ID, dialerUser, slices.Concat([]string{dialerBinary}, flags, []string{"link"}), "dialer link")
}

// HostNetworks runs egress-dialer once on the host's network, the only place where the host's addresses can be read.
func (d *Driver) HostNetworks(ctx context.Context, dialerImage string) ([]netip.Prefix, error) {
	ctx, cancel := d.callCtx(ctx)
	defer cancel()
	c, err := d.c.ContainerCreate(ctx,
		&container.Config{
			Image: dialerImage, User: dialerUser, Entrypoint: []string{dialerBinary, "host-networks"},
			Labels:      map[string]string{labelKind: kindHostNetworks},
			Healthcheck: &container.HealthConfig{Test: []string{"NONE"}},
		},
		&container.HostConfig{
			NetworkMode: "host", UsernsMode: "host", Runtime: dialerRuntime, AutoRemove: true, ReadonlyRootfs: true,
			CapDrop: []string{"ALL"}, SecurityOpt: []string{"no-new-privileges"},
		}, nil, nil, "")
	if err != nil {
		return nil, wrap(err)
	}
	resp, err := d.c.ContainerAttach(ctx, c.ID, container.AttachOptions{Stream: true, Stdout: true, Stderr: true})
	if err != nil {
		d.forceRemove(ctx, c.ID)
		return nil, unavailable(err)
	}
	defer resp.Close()
	defer context.AfterFunc(ctx, resp.Close)()
	if err := d.c.ContainerStart(ctx, c.ID, container.StartOptions{}); err != nil {
		d.forceRemove(ctx, c.ID)
		return nil, unavailable(err)
	}
	stdout, stderr := &cappedBuffer{limit: execOutputCap}, &cappedBuffer{limit: stderrTailCap}
	if _, err := stdcopy.StdCopy(stdout, stderr, resp.Reader); err != nil || ctx.Err() != nil {
		d.forceRemove(ctx, c.ID)
		return nil, unavailable(errors.Join(ctx.Err(), err))
	}
	var nets []netip.Prefix
	for _, line := range strings.Fields(stdout.String()) {
		p, err := netip.ParsePrefix(line)
		if err != nil {
			return nil, unavailable(err)
		}
		nets = append(nets, p)
	}
	if len(nets) == 0 {
		return nil, unavailable(fmt.Errorf("egress-dialer listed no address: %s", strings.TrimSpace(stderr.String())))
	}
	return nets, nil
}

func (d *Driver) RemoveDialer(ctx context.Context, id string) error {
	ctx, cancel := d.callCtx(ctx)
	defer cancel()
	c, err := d.container(ctx, id, kindDialer)
	if err != nil {
		return err
	}
	return d.removeDialer(ctx, c.ID)
}

func (d *Driver) SelfImage(ctx context.Context, selfID string) (string, error) {
	ctx, cancel := d.callCtx(ctx)
	defer cancel()
	c, err := d.c.ContainerInspect(ctx, selfID)
	if err != nil {
		return "", wrap(err)
	}
	return c.Image, nil
}

func (d *Driver) SelfNetworks(ctx context.Context, selfID string) ([]string, error) {
	ctx, cancel := d.callCtx(ctx)
	defer cancel()
	c, err := d.c.ContainerInspect(ctx, selfID)
	if err != nil {
		return nil, wrap(err)
	}
	if c.NetworkSettings == nil {
		return nil, nil
	}
	return slices.Sorted(maps.Keys(c.NetworkSettings.Networks)), nil
}
