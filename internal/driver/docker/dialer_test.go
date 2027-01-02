//go:build docker

package docker

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/docker/docker/api/types/build"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/network"

	"github.com/srtab/daiv-sandbox/internal/dialer"
	"github.com/srtab/daiv-sandbox/internal/driver"
)

const dialerTestRepo = "daiv-sandbox-test-dialer"

var (
	dialerImagesOnce sync.Once
	dialerImageIDs   []string
	dialerImagesErr  error
)

// dialerImages builds two images shaped like sandboxd's (a declared volume, a healthcheck that fails) that differ
// only in a label, and returns their tags and IDs.
func dialerImages(t *testing.T) (tags, ids []string) {
	t.Helper()
	dialerImagesOnce.Do(func() { dialerImageIDs, dialerImagesErr = buildDialerImages() })
	if dialerImagesErr != nil {
		t.Fatal(dialerImagesErr)
	}
	return []string{dialerTag("a"), dialerTag("b")}, dialerImageIDs
}

func dialerTag(variant string) string { return dialerTestRepo + ":" + variant + "-" + testNode }

func buildDialerImages() ([]string, error) {
	dir, err := os.MkdirTemp("", "egress-dialer-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	out := filepath.Join(dir, "egress-dialer")
	cmd := exec.Command("go", "build", "-o", out, "github.com/srtab/daiv-sandbox/cmd/egress-dialer")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if b, err := cmd.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("build egress-dialer: %v\n%s", err, b)
	}
	bin, err := os.ReadFile(out)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	var ids []string
	for _, variant := range []string{"a", "b"} {
		dockerfile := "FROM " + helperImage + "\n" +
			"COPY egress-dialer " + dialerBinary + "\n" +
			"VOLUME /var/lib/daiv-sandbox\n" +
			"LABEL " + labelComponent + "=" + componentSandboxd + " test.variant=" + variant + "\n" +
			`HEALTHCHECK --interval=1s CMD ["false"]` + "\n" +
			`CMD ["sleep", "infinity"]` + "\n"
		archive, err := tarOf(map[string][]byte{"Dockerfile": []byte(dockerfile), "egress-dialer": bin})
		if err != nil {
			return nil, err
		}
		resp, err := testDriver.c.ImageBuild(ctx, archive, build.ImageBuildOptions{
			Tags: []string{dialerTag(variant)}, Remove: true, ForceRemove: true, Version: build.BuilderV1,
		})
		if err != nil {
			return nil, err
		}
		err = drainBuild(resp.Body)
		resp.Body.Close()
		if err != nil {
			return nil, err
		}
		img, err := testDriver.c.ImageInspect(ctx, dialerTag(variant))
		if err != nil {
			return nil, err
		}
		ids = append(ids, img.ID)
	}
	return ids, nil
}

func tarOf(files map[string][]byte) (io.Reader, error) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for name, content := range files {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(content))}); err != nil {
			return nil, err
		}
		if _, err := tw.Write(content); err != nil {
			return nil, err
		}
	}
	return &buf, tw.Close()
}

func drainBuild(r io.Reader) error {
	dec := json.NewDecoder(r)
	for {
		var msg struct {
			Error string `json:"error"`
		}
		if err := dec.Decode(&msg); err == io.EOF {
			return nil
		} else if err != nil {
			return err
		}
		if msg.Error != "" {
			return errors.New(msg.Error)
		}
	}
}

func sweepDialers() {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cs, _ := testDriver.c.ContainerList(ctx, container.ListOptions{All: true, Filters: filters.NewArgs(
		filters.Arg("label", labelKind+"="+kindDialer), filters.Arg("label", "test.variant"))})
	for _, c := range cs {
		_ = testDriver.c.ContainerRemove(ctx, c.ID, container.RemoveOptions{Force: true, RemoveVolumes: true})
	}
	for _, v := range []string{"a", "b"} {
		_, _ = testDriver.c.ImageRemove(ctx, dialerTag(v), image.RemoveOptions{Force: true, PruneChildren: true})
	}
}

func dialerNode(t *testing.T) string {
	node := "dialer-" + randomHex(4)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		_ = testDriver.c.ContainerRemove(ctx, dialerPrefix+node, container.RemoveOptions{Force: true, RemoveVolumes: true})
	})
	return node
}

func ensureDialer(t *testing.T, s driver.DialerSpec) string {
	t.Helper()
	id, err := testDriver.EnsureDialer(testCtx(t), s)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func inspect(t *testing.T, id string) container.InspectResponse {
	t.Helper()
	c, err := testDriver.c.ContainerInspect(testCtx(t), id)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func wantGone(t *testing.T, id string) {
	t.Helper()
	if _, err := testDriver.c.ContainerInspect(testCtx(t), id); !cerrdefs.IsNotFound(err) {
		t.Fatalf("container %.12s still there: %v", id, err)
	}
}

func TestEnsureDialerCreatesHardenedContainer(t *testing.T) {
	_, ids := dialerImages(t)
	node := dialerNode(t)
	id := ensureDialer(t, driver.DialerSpec{Image: ids[0], Node: node, Network: "bridge", LogLevel: "debug"})
	c := inspect(t, id)

	if c.Name != "/"+dialerPrefix+node || c.Image != ids[0] {
		t.Errorf("name %q image %q", c.Name, c.Image)
	}
	if c.Config.Labels[labelKind] != kindDialer || c.Config.Labels[labelNode] != node {
		t.Errorf("labels %v", c.Config.Labels)
	}
	if !slices.Equal(c.Config.Entrypoint, []string{dialerBinary, "wait"}) || len(c.Config.Cmd) != 0 {
		t.Errorf("entrypoint %q cmd %q", c.Config.Entrypoint, c.Config.Cmd)
	}
	if c.Config.User != dialerUser {
		t.Errorf("user %q", c.Config.User)
	}
	for _, e := range c.Config.Env {
		if !strings.HasPrefix(e, "PATH=") && e != "DAIV_SANDBOX_LOG_LEVEL=debug" {
			t.Errorf("env %q", e)
		}
	}
	if !slices.Contains(c.Config.Env, "DAIV_SANDBOX_LOG_LEVEL=debug") {
		t.Errorf("env %q lacks the log level", c.Config.Env)
	}
	if hc := c.Config.Healthcheck; hc == nil || !slices.Equal(hc.Test, []string{"CMD", dialerBinary, "healthcheck"}) {
		t.Errorf("healthcheck %+v", hc)
	}

	h := c.HostConfig
	if h.Runtime != "runc" || h.NetworkMode != "bridge" || !h.ReadonlyRootfs || h.Privileged {
		t.Errorf("runtime %q network %q read-only %v privileged %v", h.Runtime, h.NetworkMode, h.ReadonlyRootfs, h.Privileged)
	}
	if !slices.Equal(h.CapDrop, []string{"ALL"}) || len(h.CapAdd) != 0 || !slices.Contains(h.SecurityOpt, "no-new-privileges") {
		t.Errorf("cap drop %q add %q security %q", h.CapDrop, h.CapAdd, h.SecurityOpt)
	}
	if h.RestartPolicy.Name != container.RestartPolicyUnlessStopped {
		t.Errorf("restart policy %q", h.RestartPolicy.Name)
	}
	if len(h.Binds) != 0 || len(h.VolumesFrom) != 0 {
		t.Errorf("binds %q volumes-from %q", h.Binds, h.VolumesFrom)
	}
	for _, m := range h.Mounts {
		if m.Type != mount.TypeTmpfs || !m.ReadOnly {
			t.Errorf("mount %+v: want only read-only tmpfs over the image's volumes", m)
		}
	}
	for _, m := range c.Mounts {
		if m.Type != mount.TypeTmpfs {
			t.Errorf("mount point %+v", m)
		}
	}
	if c.State == nil || !c.State.Running {
		t.Fatalf("state %+v", c.State)
	}

	ctx := testCtx(t)
	if states, err := testDriver.List(ctx, node); err != nil || len(states) != 0 {
		t.Errorf("List = %v, %v: the reaper must not see the dialer", states, err)
	}
	if browsers, err := testDriver.ListBrowsers(ctx, node); err != nil || len(browsers) != 0 {
		t.Errorf("ListBrowsers = %v, %v", browsers, err)
	}
	if _, err := testDriver.Inspect(ctx, id); !errors.Is(err, driver.ErrNotFound) {
		t.Errorf("Inspect of the dialer as a sandbox: %v", err)
	}
	services, err := testDriver.ListNodeServices(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range services {
		if s.ID == id && s.Kind != kindDialer {
			t.Errorf("ListNodeServices lists the dialer as kind %q", s.Kind)
		}
	}
}

func TestEnsureDialerReusesOnlyARunningDialerOfTheSameImage(t *testing.T) {
	tags, ids := dialerImages(t)
	node := dialerNode(t)
	spec := func(img string) driver.DialerSpec {
		return driver.DialerSpec{Image: img, Node: node, Network: "bridge"}
	}

	a := ensureDialer(t, spec(ids[0]))
	if again := ensureDialer(t, spec(tags[0])); again != a {
		t.Fatalf("a tag of the running dialer's image gave a new dialer %.12s, want %.12s reused", again, a)
	}

	b := ensureDialer(t, spec(ids[1]))
	if b == a || inspect(t, b).Image != ids[1] {
		t.Fatalf("dialer of another image was reused")
	}
	wantGone(t, a)

	ctx := testCtx(t)
	if err := testDriver.c.ContainerRemove(ctx, b, container.RemoveOptions{Force: true}); err != nil {
		t.Fatal(err)
	}
	c := ensureDialer(t, spec(ids[1]))
	if c == b || !inspect(t, c).State.Running {
		t.Fatal("a dialer removed by hand was not recreated")
	}

	if err := testDriver.c.ContainerStop(ctx, c, container.StopOptions{}); err != nil {
		t.Fatal(err)
	}
	d := ensureDialer(t, spec(ids[1]))
	if d == c || !inspect(t, d).State.Running {
		t.Fatal("a stopped dialer was not replaced")
	}
	wantGone(t, c)
}

func TestEnsureDialerReplacesDialerOnAnotherNetwork(t *testing.T) {
	_, ids := dialerImages(t)
	ctx := testCtx(t)
	netName := "daiv-sandbox-test-egress-" + randomHex(4)
	if _, err := testDriver.c.NetworkCreate(ctx, netName, network.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = testDriver.c.NetworkRemove(context.Background(), netName) })
	node := dialerNode(t)
	spec := func(net, level string) driver.DialerSpec {
		return driver.DialerSpec{Image: ids[0], Node: node, Network: net, LogLevel: level}
	}

	onBridge := ensureDialer(t, spec("bridge", "info"))
	if again := ensureDialer(t, spec("bridge", "info")); again != onBridge {
		t.Fatal("a dialer on the default bridge was not reused")
	}
	onDefault := ensureDialer(t, spec("default", "info"))
	if again := ensureDialer(t, spec("default", "info")); again != onDefault {
		t.Fatal("a dialer on network default, which Docker reports as bridge, was not reused")
	}
	onBridge = ensureDialer(t, spec("bridge", "info"))
	onNet := ensureDialer(t, spec(netName, "info"))
	if onNet == onBridge {
		t.Fatal("the dialer stayed on the default bridge after the network setting changed")
	}
	wantGone(t, onBridge)
	if _, ok := inspect(t, onNet).NetworkSettings.Networks[netName]; !ok {
		t.Fatalf("new dialer is not on %s", netName)
	}
	if again := ensureDialer(t, spec(netName, "info")); again != onNet {
		t.Fatal("a dialer on the named network was not reused")
	}

	debug := ensureDialer(t, spec(netName, "debug"))
	if debug == onNet || !slices.Contains(inspect(t, debug).Config.Env, "DAIV_SANDBOX_LOG_LEVEL=debug") {
		t.Fatal("the dialer kept its log level after the setting changed")
	}
	wantGone(t, onNet)
	if again := ensureDialer(t, spec("bridge", "debug")); again == debug {
		t.Fatal("the dialer stayed on the named network after the setting went back to the default bridge")
	}
}

func TestEnsureDialerReplacesUnhealthyDialer(t *testing.T) {
	_, ids := dialerImages(t)
	node := dialerNode(t)
	ctx := testCtx(t)
	resp, err := testDriver.c.ContainerCreate(ctx,
		&container.Config{
			Image: ids[0], Labels: map[string]string{labelKind: kindDialer, labelNode: node},
			Healthcheck: &container.HealthConfig{Test: []string{"CMD", "false"}, Interval: 200 * time.Millisecond, Retries: 1},
		}, nil, nil, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	sick := resp.ID
	t.Cleanup(func() { testDriver.forceRemove(context.Background(), sick) })
	if err := testDriver.c.ContainerStart(ctx, sick, container.StartOptions{}); err != nil {
		t.Fatal(err)
	}
	for c := inspect(t, sick); c.State.Health == nil || c.State.Health.Status != container.Unhealthy; c = inspect(t, sick) {
		if ctx.Err() != nil {
			t.Fatal("the planted dialer never turned unhealthy")
		}
		time.Sleep(100 * time.Millisecond)
	}
	if id := ensureDialer(t, driver.DialerSpec{Image: ids[0], Node: node, Network: "bridge"}); id == sick {
		t.Fatal("an unhealthy dialer was reused")
	}
	wantGone(t, sick)
}

func TestEnsureDialerTakesItsNameBack(t *testing.T) {
	_, ids := dialerImages(t)
	node := dialerNode(t)
	ctx := testCtx(t)
	resp, err := testDriver.c.ContainerCreate(ctx, &container.Config{Image: helperImage, Cmd: []string{"sleep", "60"}},
		nil, nil, nil, dialerPrefix+node)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testDriver.forceRemove(context.Background(), resp.ID) })
	id := ensureDialer(t, driver.DialerSpec{Image: ids[0], Node: node, Network: "bridge"})
	if id == resp.ID || inspect(t, id).Config.Labels[labelKind] != kindDialer {
		t.Fatal("the unlabelled container holding the dialer's name was kept")
	}
	wantGone(t, resp.ID)
}

func TestAttachDialerLinksToEgressDialer(t *testing.T) {
	_, ids := dialerImages(t)
	id := ensureDialer(t, driver.DialerSpec{Image: ids[0], Node: dialerNode(t), Network: "bridge"})
	client := dialer.NewClient(func(ctx context.Context) (io.ReadWriteCloser, error) {
		return testDriver.AttachDialer(ctx, id, nil)
	})
	_, err := client.Dial(testCtx(t), "127.0.0.1:1", true)
	if err == nil || !strings.Contains(err.Error(), "connection refused") {
		t.Fatalf("dial through the dialer: %v, want the dialer's connection refused", err)
	}
	if !linkRunning(t, id) {
		t.Fatal("no egress-dialer link process while the link is open")
	}
	client.Close()
	deadline := time.Now().Add(10 * time.Second)
	for linkRunning(t, id) {
		if time.Now().After(deadline) {
			t.Fatal("the link process outlived sandboxd's end of the link")
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func TestAttachDialerPassesFlags(t *testing.T) {
	_, ids := dialerImages(t)
	id := ensureDialer(t, driver.DialerSpec{Image: ids[0], Node: dialerNode(t), Network: "bridge"})
	allowed := netip.MustParsePrefix("127.0.0.2/32")
	client := dialer.NewClient(func(ctx context.Context) (io.ReadWriteCloser, error) {
		return testDriver.AttachDialer(ctx, id, dialer.Filter{Allow: []netip.Prefix{allowed}}.Flags())
	})
	defer client.Close()
	for target, want := range map[string]string{
		"127.0.0.1:1": "refused: 127.0.0.1 is a loopback",
		"127.0.0.2:1": "connection refused",
	} {
		if _, err := client.Dial(testCtx(t), target, false); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("dial %s: %v, want %q", target, err, want)
		}
	}
}

func TestHostNetworksListsTheHostsAddresses(t *testing.T) {
	_, ids := dialerImages(t)
	ctx := testCtx(t)
	nets, err := testDriver.HostNetworks(ctx, ids[0])
	if err != nil {
		t.Fatal(err)
	}
	bridge, err := testDriver.c.NetworkInspect(ctx, "bridge", network.InspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"127.0.0.1", bridge.IPAM.Config[0].Gateway} {
		if !slices.Contains(nets, netip.PrefixFrom(netip.MustParseAddr(want), 32)) {
			t.Errorf("HostNetworks = %v, lacks %s", nets, want)
		}
	}
	left := filters.NewArgs(filters.Arg("label", labelKind+"="+kindHostNetworks), filters.Arg("ancestor", ids[0]))
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		cs, err := testDriver.c.ContainerList(ctx, container.ListOptions{All: true, Filters: left})
		if err != nil {
			t.Fatal(err)
		}
		if len(cs) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d containers left behind", len(cs))
		}
	}
	if _, err := testDriver.HostNetworks(ctx, helperImage); err == nil {
		t.Error("an image without egress-dialer gave no error")
	}
}

func linkRunning(t *testing.T, id string) bool {
	t.Helper()
	top, err := testDriver.c.ContainerTop(testCtx(t), id, nil)
	if err != nil {
		t.Fatal(err)
	}
	cmd := slices.Index(top.Titles, "CMD")
	for _, p := range top.Processes {
		if cmd >= 0 && strings.HasSuffix(p[cmd], dialerBinary+" link") {
			return true
		}
	}
	return false
}

func TestAttachDialerOnlyAttachesDialers(t *testing.T) {
	ctx := testCtx(t)
	id, err := testDriver.Create(ctx, newSpec())
	if err != nil {
		t.Fatal(err)
	}
	defer testDriver.Remove(ctx, id, true)
	if _, err := testDriver.AttachDialer(ctx, id, nil); !errors.Is(err, driver.ErrNotFound) {
		t.Fatalf("AttachDialer on a sandbox: %v, want ErrNotFound", err)
	}
	if err := testDriver.RemoveDialer(ctx, id); !errors.Is(err, driver.ErrNotFound) {
		t.Fatalf("RemoveDialer on a sandbox: %v, want ErrNotFound", err)
	}
}

func TestSelfImageAndRemoveDialer(t *testing.T) {
	_, ids := dialerImages(t)
	id := ensureDialer(t, driver.DialerSpec{Image: ids[1], Node: dialerNode(t), Network: "bridge"})
	ctx := testCtx(t)
	if got, err := testDriver.SelfImage(ctx, id); err != nil || got != ids[1] {
		t.Fatalf("SelfImage = %q, %v; want %q", got, err, ids[1])
	}
	if got, err := testDriver.SelfNetworks(ctx, id); err != nil || !slices.Equal(got, []string{"bridge"}) {
		t.Fatalf("SelfNetworks = %q, %v; want [bridge]", got, err)
	}
	if err := testDriver.RemoveDialer(ctx, id); err != nil {
		t.Fatal(err)
	}
	wantGone(t, id)
	if _, err := testDriver.SelfImage(ctx, id); !errors.Is(err, driver.ErrNotFound) {
		t.Fatalf("SelfImage of a removed container: %v", err)
	}
	if _, err := testDriver.SelfNetworks(ctx, id); !errors.Is(err, driver.ErrNotFound) {
		t.Fatalf("SelfNetworks of a removed container: %v", err)
	}
}

func TestListNodeServicesReportsStart(t *testing.T) {
	_, ids := dialerImages(t)
	ctx := testCtx(t)
	node := "svc-" + randomHex(4)
	c, err := testDriver.c.ContainerCreate(ctx, &container.Config{Image: ids[0], Env: []string{nodeEnvPrefix + node}},
		&container.HostConfig{NetworkMode: "none"}, nil, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		_ = testDriver.c.ContainerRemove(ctx, c.ID, container.RemoveOptions{Force: true, RemoveVolumes: true})
	})
	if err := testDriver.c.ContainerStart(ctx, c.ID, container.StartOptions{}); err != nil {
		t.Fatal(err)
	}
	want := parseDockerTime(inspect(t, c.ID).State.StartedAt)
	if want.IsZero() {
		t.Fatal("inspect reports no start time")
	}
	services, err := testDriver.ListNodeServices(ctx)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(services, func(s driver.NodeService) bool { return s.ID == c.ID })
	if i < 0 {
		t.Fatalf("ListNodeServices = %+v, lacks %.12s", services, c.ID)
	}
	if got := services[i]; got.Node != node || got.Kind != "" || !got.Started.Equal(want) {
		t.Fatalf("ListNodeServices entry %+v, want node %q, no kind, started %v", got, node, want)
	}
}

func TestListNodeServicesSkipsRestartingContainer(t *testing.T) {
	_, ids := dialerImages(t)
	ctx := testCtx(t)
	node := "svc-" + randomHex(4)
	c, err := testDriver.c.ContainerCreate(ctx,
		&container.Config{Image: ids[0], Cmd: []string{"false"}, Env: []string{nodeEnvPrefix + node}},
		&container.HostConfig{NetworkMode: "none", RestartPolicy: container.RestartPolicy{Name: container.RestartPolicyAlways}},
		nil, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		_ = testDriver.c.ContainerRemove(ctx, c.ID, container.RemoveOptions{Force: true, RemoveVolumes: true})
	})
	if err := testDriver.c.ContainerStart(ctx, c.ID, container.StartOptions{}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if !inspect(t, c.ID).State.Restarting {
			time.Sleep(20 * time.Millisecond)
			continue
		}
		services, err := testDriver.ListNodeServices(ctx)
		if err != nil {
			t.Fatal(err)
		}
		restartingThroughout := inspect(t, c.ID).State.Restarting
		listed := slices.ContainsFunc(services, func(s driver.NodeService) bool { return s.ID == c.ID })
		if listed && restartingThroughout {
			t.Fatalf("ListNodeServices lists %.12s while it is in restart backoff", c.ID)
		}
		if !listed {
			return
		}
	}
	t.Fatal("container never settled into restart backoff")
}
