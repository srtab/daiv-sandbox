package node

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/srtab/daiv-sandbox/internal/api"
	"github.com/srtab/daiv-sandbox/internal/driver"
)

// faultyDriver fails chosen methods of d. It embeds nothing, so a new driver method does not compile until it is here.
type faultyDriver struct {
	d     driver.Driver
	fault func(method string) error
}

var _ driver.Driver = faultyDriver{}

func (f faultyDriver) Runtimes(ctx context.Context) ([]string, error) {
	if err := f.fault("Runtimes"); err != nil {
		return nil, err
	}
	return f.d.Runtimes(ctx)
}

func (f faultyDriver) RuntimeCommand(ctx context.Context, name string) (string, []string, error) {
	if err := f.fault("RuntimeCommand"); err != nil {
		return "", nil, err
	}
	return f.d.RuntimeCommand(ctx, name)
}

func (f faultyDriver) DaemonName(ctx context.Context) (string, error) {
	if err := f.fault("DaemonName"); err != nil {
		return "", err
	}
	return f.d.DaemonName(ctx)
}

func (f faultyDriver) ListNodeServices(ctx context.Context) ([]driver.NodeService, error) {
	if err := f.fault("ListNodeServices"); err != nil {
		return nil, err
	}
	return f.d.ListNodeServices(ctx)
}

func (f faultyDriver) EnsureAgent(ctx context.Context, version string, binaries map[string][]byte) (string, error) {
	if err := f.fault("EnsureAgent"); err != nil {
		return "", err
	}
	return f.d.EnsureAgent(ctx, version, binaries)
}

func (f faultyDriver) Create(ctx context.Context, s driver.SandboxSpec) (string, error) {
	if err := f.fault("Create"); err != nil {
		return "", err
	}
	return f.d.Create(ctx, s)
}

func (f faultyDriver) Start(ctx context.Context, id string) error {
	if err := f.fault("Start"); err != nil {
		return err
	}
	return f.d.Start(ctx, id)
}

func (f faultyDriver) Stop(ctx context.Context, id string, timeout time.Duration) error {
	if err := f.fault("Stop"); err != nil {
		return err
	}
	return f.d.Stop(ctx, id, timeout)
}

func (f faultyDriver) Remove(ctx context.Context, id string, withWorkspace bool) error {
	if err := f.fault("Remove"); err != nil {
		return err
	}
	return f.d.Remove(ctx, id, withWorkspace)
}

func (f faultyDriver) Inspect(ctx context.Context, id string) (driver.State, error) {
	if err := f.fault("Inspect"); err != nil {
		return driver.State{}, err
	}
	return f.d.Inspect(ctx, id)
}

func (f faultyDriver) List(ctx context.Context, node string) ([]driver.State, error) {
	if err := f.fault("List"); err != nil {
		return nil, err
	}
	return f.d.List(ctx, node)
}

func (f faultyDriver) ExecRoot(ctx context.Context, id string, argv []string, stdin io.Reader) (int, []byte, error) {
	if err := f.fault("ExecRoot"); err != nil {
		return -1, nil, err
	}
	return f.d.ExecRoot(ctx, id, argv, stdin)
}

func (f faultyDriver) Attach(ctx context.Context, id string) (io.ReadWriteCloser, error) {
	if err := f.fault("Attach"); err != nil {
		return nil, err
	}
	return f.d.Attach(ctx, id)
}

func (f faultyDriver) Pause(ctx context.Context, id string) error {
	if err := f.fault("Pause"); err != nil {
		return err
	}
	return f.d.Pause(ctx, id)
}

func (f faultyDriver) Unpause(ctx context.Context, id string) error {
	if err := f.fault("Unpause"); err != nil {
		return err
	}
	return f.d.Unpause(ctx, id)
}

func (f faultyDriver) CreateBrowser(ctx context.Context, s driver.BrowserSpec) (string, error) {
	if err := f.fault("CreateBrowser"); err != nil {
		return "", err
	}
	return f.d.CreateBrowser(ctx, s)
}

func (f faultyDriver) FindBrowser(ctx context.Context, node, sessionID string) (driver.BrowserState, error) {
	if err := f.fault("FindBrowser"); err != nil {
		return driver.BrowserState{}, err
	}
	return f.d.FindBrowser(ctx, node, sessionID)
}

func (f faultyDriver) StartBrowser(ctx context.Context, id string) error {
	if err := f.fault("StartBrowser"); err != nil {
		return err
	}
	return f.d.StartBrowser(ctx, id)
}

func (f faultyDriver) StopBrowser(ctx context.Context, id string, timeout time.Duration) error {
	if err := f.fault("StopBrowser"); err != nil {
		return err
	}
	return f.d.StopBrowser(ctx, id, timeout)
}

func (f faultyDriver) RemoveBrowser(ctx context.Context, id string) error {
	if err := f.fault("RemoveBrowser"); err != nil {
		return err
	}
	return f.d.RemoveBrowser(ctx, id)
}

func (f faultyDriver) UpdateBrowser(ctx context.Context, id string, memoryBytes, nanoCPUs, pidsLimit int64) error {
	if err := f.fault("UpdateBrowser"); err != nil {
		return err
	}
	return f.d.UpdateBrowser(ctx, id, memoryBytes, nanoCPUs, pidsLimit)
}

func (f faultyDriver) ExecAs(ctx context.Context, id, user string, argv []string) (int, []byte, []byte, error) {
	if err := f.fault("ExecAs"); err != nil {
		return -1, nil, nil, err
	}
	return f.d.ExecAs(ctx, id, user, argv)
}

func (f faultyDriver) CopyFiles(ctx context.Context, id string, files []driver.InitFile) error {
	if err := f.fault("CopyFiles"); err != nil {
		return err
	}
	return f.d.CopyFiles(ctx, id, files)
}

func (f faultyDriver) PathExists(ctx context.Context, id, path string) (bool, error) {
	if err := f.fault("PathExists"); err != nil {
		return false, err
	}
	return f.d.PathExists(ctx, id, path)
}

func (f faultyDriver) ImagePresent(ctx context.Context, ref string) (bool, error) {
	if err := f.fault("ImagePresent"); err != nil {
		return false, err
	}
	return f.d.ImagePresent(ctx, ref)
}

func (f faultyDriver) PullImage(ctx context.Context, ref string) error {
	if err := f.fault("PullImage"); err != nil {
		return err
	}
	return f.d.PullImage(ctx, ref)
}

func (f faultyDriver) CreateEngine(ctx context.Context, s driver.EngineSpec) (string, error) {
	if err := f.fault("CreateEngine"); err != nil {
		return "", err
	}
	return f.d.CreateEngine(ctx, s)
}

func (f faultyDriver) FindEngine(ctx context.Context, node, sessionID string) (driver.EngineState, error) {
	if err := f.fault("FindEngine"); err != nil {
		return driver.EngineState{}, err
	}
	return f.d.FindEngine(ctx, node, sessionID)
}

func (f faultyDriver) StartEngine(ctx context.Context, id string) error {
	if err := f.fault("StartEngine"); err != nil {
		return err
	}
	return f.d.StartEngine(ctx, id)
}

func (f faultyDriver) StopEngine(ctx context.Context, id string, timeout time.Duration) error {
	if err := f.fault("StopEngine"); err != nil {
		return err
	}
	return f.d.StopEngine(ctx, id, timeout)
}

func (f faultyDriver) RemoveEngine(ctx context.Context, id string) error {
	if err := f.fault("RemoveEngine"); err != nil {
		return err
	}
	return f.d.RemoveEngine(ctx, id)
}

func (f faultyDriver) ListEngines(ctx context.Context, node string) ([]driver.OwnedRef, error) {
	if err := f.fault("ListEngines"); err != nil {
		return nil, err
	}
	return f.d.ListEngines(ctx, node)
}

func (f faultyDriver) ListBrowsers(ctx context.Context, node string) ([]driver.OwnedRef, error) {
	if err := f.fault("ListBrowsers"); err != nil {
		return nil, err
	}
	return f.d.ListBrowsers(ctx, node)
}

func (f faultyDriver) ListWorkspaces(ctx context.Context, node string) ([]driver.Workspace, error) {
	if err := f.fault("ListWorkspaces"); err != nil {
		return nil, err
	}
	return f.d.ListWorkspaces(ctx, node)
}

func (f faultyDriver) RemoveWorkspace(ctx context.Context, name string) error {
	if err := f.fault("RemoveWorkspace"); err != nil {
		return err
	}
	return f.d.RemoveWorkspace(ctx, name)
}

func (f faultyDriver) EnsureDialer(ctx context.Context, s driver.DialerSpec) (string, error) {
	if err := f.fault("EnsureDialer"); err != nil {
		return "", err
	}
	return f.d.EnsureDialer(ctx, s)
}

func (f faultyDriver) AttachDialer(ctx context.Context, id string, flags []string) (io.ReadWriteCloser, error) {
	if err := f.fault("AttachDialer"); err != nil {
		return nil, err
	}
	return f.d.AttachDialer(ctx, id, flags)
}

func (f faultyDriver) RemoveDialer(ctx context.Context, id string) error {
	if err := f.fault("RemoveDialer"); err != nil {
		return err
	}
	return f.d.RemoveDialer(ctx, id)
}

func (f faultyDriver) SelfImage(ctx context.Context, selfID string) (string, error) {
	if err := f.fault("SelfImage"); err != nil {
		return "", err
	}
	return f.d.SelfImage(ctx, selfID)
}

func (f faultyDriver) SelfNetworks(ctx context.Context, selfID string) ([]string, error) {
	if err := f.fault("SelfNetworks"); err != nil {
		return nil, err
	}
	return f.d.SelfNetworks(ctx, selfID)
}

func (f faultyDriver) HostNetworks(ctx context.Context, dialerImage string) ([]netip.Prefix, error) {
	if err := f.fault("HostNetworks"); err != nil {
		return nil, err
	}
	return f.d.HostNetworks(ctx, dialerImage)
}

type faultRig struct {
	*apiRig
	logs     *logRecorder
	announce func() []api.NodeAnnouncement
	fault    *atomic.Pointer[driverFault]
	schemas  schemas
	ext      testExtension
}

// driverFault fails method with err, and once it has, every removal with ErrNotFound if gone is set.
type driverFault struct {
	method string
	err    error
	gone   bool
	hit    atomic.Bool
}

func (x *driverFault) of(method string) error {
	switch {
	case x == nil:
		return nil
	case x.method == method:
		x.hit.Store(true)
		return fmt.Errorf("%s: %w", method, x.err)
	case x.gone && x.hit.Load() && strings.HasPrefix(method, "Remove"):
		return fmt.Errorf("%s: %w", method, driver.ErrNotFound)
	}
	return nil
}

func newFaultRig(t *testing.T) *faultRig {
	logs := &logRecorder{}
	prev := slog.Default()
	slog.SetDefault(slog.New(logs))
	wait := agentStartWait
	agentStartWait = 50 * time.Millisecond
	t.Cleanup(func() { slog.SetDefault(prev); agentStartWait = wait })

	stub, host, port := stubOn(t)
	cfg := withEngine(withBrowser(announceCfg(t, "r:"+port)))
	cfg.SessionGrace, cfg.MaxStopped, cfg.RunningMaxIdle = time.Hour, 10, time.Hour
	f := newFakeDriver(t)
	f.images[cfg.BrowserImage], f.images[cfg.EngineImage] = true, true
	fault := &atomic.Pointer[driverFault]{}
	d := faultyDriver{d: f, fault: func(method string) error { return fault.Load().of(method) }}
	m := NewManager(cfg, d, openStore(t), nil)
	m.ProbeBrowserImage(testCtx(t))
	a := NewAnnouncer(m, cfg, staticLookup(map[string][]string{"r": {host}}), http.DefaultClient)
	return &faultRig{
		apiRig: serveAPI(t, m, f), logs: logs, fault: fault, schemas: loadSchemas(t), ext: newExtension(t, "a"),
		announce: func() []api.NodeAnnouncement {
			before := len(stub.got())
			a.AnnounceOnce(testCtx(t))
			return stub.got()[before:]
		},
	}
}

func (r *faultRig) body(route api.Route) any {
	switch route.Path {
	case "/session/{id}/browser/":
		return browserStartForm(r.t, requestJSON(r.t, r.ext.req(minBrowserMemory, 1)), r.ext.archive)
	case "/session/{id}/seed/":
		return multipartForm(r.t, part{"repo_archive", tarOf(r.t, map[string]string{"f": "x"})})
	case "/session/":
		return map[string]any{"base_image": "alpine:latest", "docker": true}
	}
	if route.Method == http.MethodGet || route.Method == http.MethodDelete {
		return nil
	}
	return r.schemas.sample("", routeSchema(r.t, r.schemas, route))
}

// requests lists every route, the ones that end a session last.
func requests() []api.Route {
	return slices.SortedStableFunc(slices.Values(api.Routes), func(a, b api.Route) int {
		rank := map[bool]int{true: 1}
		return rank[a.Method == http.MethodDelete] - rank[b.Method == http.MethodDelete]
	})
}

func driverMethods() (names []string) {
	d := reflect.TypeFor[driver.Driver]()
	for i := range d.NumMethod() {
		names = append(names, d.Method(i).Name)
	}
	return names
}

// checkAnnouncements: one failed round changes nothing, and a node that still cannot count its sessions drains.
func (r *faultRig) checkAnnouncements(running int) {
	for round, late := range []bool{false, true} {
		sent := r.announce()
		if len(sent) != 1 {
			r.t.Fatalf("round %d: %d announcements, want 1", round, len(sent))
		}
		if a := sent[0]; !late && a.Draining || late && a.Sessions != running && !a.Draining {
			r.t.Errorf("round %d announces %d sessions, draining %v; %d run", round, a.Sessions, a.Draining, running)
		}
	}
}

// Whatever Docker call fails, a request answers by the status contract, a sweep ends and the node stays announced.
func TestAnyDriverFaultKeepsTheContract(t *testing.T) {
	for kind, fault := range map[string]*driverFault{
		"unavailable":           {err: driver.ErrUnavailable},
		"unavailable then gone": {err: driver.ErrUnavailable, gone: true},
		"gone":                  {err: driver.ErrNotFound},
	} {
		for _, method := range driverMethods() {
			if kind == "gone" && strings.HasPrefix(method, "List") {
				continue
			}
			t.Run(kind+"/"+method, func(t *testing.T) {
				r := newFaultRig(t)
				ids := map[string]string{"running": r.createSession(api.StartSessionRequest{Docker: true}), "stopped": r.createSession(api.StartSessionRequest{Docker: true})}
				browser := api.Route{Method: "POST", Path: "/session/{id}/browser/"}
				r.expect(200, "POST", "/session/"+ids["running"]+"/browser/", r.body(browser))
				r.expect(204, "DELETE", "/session/"+ids["stopped"]+"/", nil)

				r.fault.Store(&driverFault{method: method, err: fault.err, gone: fault.gone})
				r.checkAnnouncements(1)
				for _, state := range slices.Sorted(maps.Keys(ids)) {
					for _, route := range requests() {
						path := strings.NewReplacer("{id}", ids[state], "{exec_id}", "none").Replace(route.Path)
						status, raw := r.send(route.Method, path, r.body(route))
						missing := status == 404 && !strings.Contains(string(raw), "Exec not found")
						if status >= 500 && status != 503 || missing && errors.Is(fault.err, driver.ErrUnavailable) {
							t.Errorf("%s session: %s %s = %d %.200s", state, route.Method, route.Path, status, raw)
						}
					}
				}
				r.m.Reap(testCtx(t))
				r.logs.mu.Lock()
				defer r.logs.mu.Unlock()
				for _, rec := range r.logs.records {
					if rec.level >= slog.LevelError && strings.Contains(rec.line, driver.ErrNotFound.Error()) {
						t.Errorf("logged as an error although nothing is wrong: %s", rec.line)
					}
				}
			})
		}
	}
}
