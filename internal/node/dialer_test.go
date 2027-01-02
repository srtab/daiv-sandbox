package node

import (
	"io"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/srtab/daiv-sandbox/internal/dialer"
	"github.com/srtab/daiv-sandbox/internal/driver"
)

func dialerSpec(image string) driver.DialerSpec {
	return driver.DialerSpec{Image: image, Node: "n", Network: "egress"}
}

func openDialer(t *testing.T, sup *DialerSupervisor) {
	t.Helper()
	rw, err := sup.Open(testCtx(t))
	if err != nil {
		t.Fatal(err)
	}
	rw.Close()
}

func TestSupervisorEnsuresThenAttaches(t *testing.T) {
	f := newFakeDriver(t)
	openDialer(t, NewDialerSupervisor(f, driver.DialerSpec{Image: "img@1", Node: "n", Network: "egress"}))
	created, _ := f.dialerLists()
	if len(created) != 1 {
		t.Fatalf("created %v, want one dialer", created)
	}
	if want := []string{"EnsureDialer img@1", "AttachDialer " + created[0]}; !slices.Equal(f.journal(), want) {
		t.Fatalf("calls %q, want %q", f.journal(), want)
	}
	if got, _ := f.dialerSpecOf(created[0]); got != (driver.DialerSpec{Image: "img@1", Node: "n", Network: "egress"}) {
		t.Fatalf("EnsureDialer spec %+v", got)
	}
}

func TestSupervisorReusesRunningDialer(t *testing.T) {
	f := newFakeDriver(t)
	sup := NewDialerSupervisor(f, dialerSpec("img@1"))
	openDialer(t, sup)
	openDialer(t, sup)
	if created, removed := f.dialerLists(); len(created) != 1 || len(removed) != 0 {
		t.Fatalf("created %v, removed %v; want the first dialer reused", created, removed)
	}
}

func TestSupervisorRecreatesRemovedDialer(t *testing.T) {
	f := newFakeDriver(t)
	sup := NewDialerSupervisor(f, dialerSpec("img@1"))
	openDialer(t, sup)
	first, _ := f.dialerLists()
	f.removeDialerByHand(first[0])

	openDialer(t, sup)
	created, removed := f.dialerLists()
	if len(created) != 2 || created[1] == first[0] || len(removed) != 0 {
		t.Fatalf("created %v, removed %v; want a second dialer", created, removed)
	}
	if j := f.journal(); j[len(j)-1] != "AttachDialer "+created[1] {
		t.Fatalf("calls %q: want the last to attach the new dialer", j)
	}
}

func TestSupervisorReplacesDialerOfAnotherImage(t *testing.T) {
	f := newFakeDriver(t)
	old := f.addDialer(dialerSpec("img@0"), true)
	otherNode := f.addDialer(driver.DialerSpec{Image: "img@0", Node: "other", Network: "egress"}, true)
	openDialer(t, NewDialerSupervisor(f, dialerSpec("img@1")))

	created, removed := f.dialerLists()
	if !slices.Equal(removed, []string{old}) {
		t.Fatalf("removed %v, want only the dialer of img@0 for this node", removed)
	}
	if len(created) != 1 {
		t.Fatalf("created %v, want one dialer", created)
	}
	if got, _ := f.dialerSpecOf(created[0]); got.Image != "img@1" {
		t.Fatalf("new dialer runs %q, want img@1", got.Image)
	}
	if _, ok := f.dialerSpecOf(otherNode); !ok {
		t.Fatal("removed another node's dialer")
	}
}

func TestSupervisorReplacesStoppedDialer(t *testing.T) {
	f := newFakeDriver(t)
	stopped := f.addDialer(dialerSpec("img@1"), false)
	openDialer(t, NewDialerSupervisor(f, dialerSpec("img@1")))
	if created, removed := f.dialerLists(); len(created) != 1 || !slices.Equal(removed, []string{stopped}) {
		t.Fatalf("created %v, removed %v; want the stopped dialer replaced", created, removed)
	}
}

func TestSupervisorReplacesDialerOfOtherSettings(t *testing.T) {
	f := newFakeDriver(t)
	onOld := f.addDialer(driver.DialerSpec{Image: "img@1", Node: "n", Network: "old"}, true)
	sup := NewDialerSupervisor(f, dialerSpec("img@1"))
	openDialer(t, sup)
	created, removed := f.dialerLists()
	if len(created) != 1 || !slices.Equal(removed, []string{onOld}) {
		t.Fatalf("created %v, removed %v; want the dialer on another network replaced", created, removed)
	}
	if got, _ := f.dialerSpecOf(created[0]); got.Network != "egress" {
		t.Fatalf("new dialer on %q, want egress", got.Network)
	}

	debug := dialerSpec("img@1")
	debug.LogLevel = "debug"
	openDialer(t, NewDialerSupervisor(f, debug))
	created, removed = f.dialerLists()
	if len(created) != 2 || !slices.Equal(removed, []string{onOld, created[0]}) {
		t.Fatalf("created %v, removed %v; want the dialer of another log level replaced", created, removed)
	}
}

func TestSupervisorRecreatesDialerThatWillNotAttach(t *testing.T) {
	f := newFakeDriver(t)
	stuck := f.addDialer(dialerSpec("img@1"), true)
	f.set(func(f *fakeDriver) { f.dialerAttachErrs = 1 })
	sup := NewDialerSupervisor(f, dialerSpec("img@1"))
	openDialer(t, sup)

	created, removed := f.dialerLists()
	if len(created) != 1 || !slices.Equal(removed, []string{stuck}) {
		t.Fatalf("created %v, removed %v; want the stuck dialer replaced", created, removed)
	}
	want := []string{"EnsureDialer img@1", "AttachDialer " + stuck, "RemoveDialer " + stuck, "EnsureDialer img@1", "AttachDialer " + created[0]}
	if !slices.Equal(f.journal(), want) {
		t.Fatalf("calls %q, want %q", f.journal(), want)
	}

	f.set(func(f *fakeDriver) { f.dialerAttachErrs = 2 })
	rw, err := sup.Open(testCtx(t))
	if err == nil {
		rw.Close()
		t.Fatal("Open succeeded with every attach failing")
	}
	if !strings.Contains(err.Error(), "dialer unavailable") {
		t.Fatalf("error %q does not say the dialer is unavailable", err)
	}
}

func TestDialAfterDialerRemovedByHand(t *testing.T) {
	f := newFakeDriver(t)
	port, _ := echoListener(t, "127.0.0.1:0")
	target := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	client := dialer.NewClient(NewDialerSupervisor(f, dialerSpec("img@1")).Open)
	t.Cleanup(func() { client.Close() })
	echo := func() {
		t.Helper()
		conn, err := client.Dial(testCtx(t), target, true)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		conn.SetDeadline(time.Now().Add(5 * time.Second))
		if _, err := conn.Write([]byte("ping")); err != nil {
			t.Fatal(err)
		}
		got := make([]byte, 4)
		if _, err := io.ReadFull(conn, got); err != nil || string(got) != "ping" {
			t.Fatalf("echo %q, %v", got, err)
		}
	}

	echo()
	first, _ := f.dialerLists()
	f.removeDialerByHand(first[0])
	echo()
	if created, _ := f.dialerLists(); len(created) != 2 {
		t.Fatalf("created %v, want the removed dialer recreated", created)
	}
}

func TestReaperKeepsDialer(t *testing.T) {
	r := newReapRig(t)
	dl := r.f.addDialer(driver.DialerSpec{Image: "img@1", Node: "node-a", Network: "bridge"}, false)
	r.stopped(7 * time.Hour)
	r.reap(ReapResult{Stopped: 1})
	if _, ok := r.f.dialerSpecOf(dl); !ok {
		t.Fatal("the reaper removed the dialer")
	}
	if _, removed := r.f.dialerLists(); len(removed) != 0 {
		t.Fatalf("removed dialers %v", removed)
	}
}

func egressConfig() Config {
	cfg := testConfig()
	cfg.Node, cfg.EgressNetwork, cfg.LogLevel = "n", "egress", slog.LevelDebug
	cfg.CACertFile, cfg.CAKeyFile = "/ca.crt", "/ca.key"
	return cfg
}

func TestDialerImageFromSelf(t *testing.T) {
	f := newFakeDriver(t)
	f.set(func(f *fakeDriver) { f.selfImages["self"] = "sha256:self" })
	sup, err := StartDialer(testCtx(t), f, egressConfig(), "self")
	if err != nil {
		t.Fatal(err)
	}
	want := driver.DialerSpec{Image: "sha256:self", Node: "n", Network: "egress", LogLevel: "debug"}
	created, _ := f.dialerLists()
	if sup == nil || len(created) != 1 {
		t.Fatalf("StartDialer = %v and created %v, want a supervisor and one dialer", sup, created)
	}
	if got, _ := f.dialerSpecOf(created[0]); got != want {
		t.Fatalf("dialer spec %+v, want %+v", got, want)
	}

	cfg := egressConfig()
	cfg.DialerImage = "daiv-sandbox:dev"
	if _, err := StartDialer(testCtx(t), f, cfg, ""); err != nil {
		t.Fatal(err)
	}
	created, _ = f.dialerLists()
	if got, _ := f.dialerSpecOf(created[len(created)-1]); got.Image != "daiv-sandbox:dev" {
		t.Fatalf("outside a container the dialer runs %q, want the DAIV_SANDBOX_DIALER_IMAGE value", got.Image)
	}

	if _, err := StartDialer(testCtx(t), f, egressConfig(), ""); err == nil || !strings.Contains(err.Error(), "DAIV_SANDBOX_DIALER_IMAGE") {
		t.Fatalf("outside a container without DAIV_SANDBOX_DIALER_IMAGE: err %v", err)
	}
	if _, err := StartDialer(testCtx(t), f, egressConfig(), "elsewhere"); err == nil || !strings.Contains(err.Error(), "DAIV_SANDBOX_DIALER_IMAGE") {
		t.Fatalf("own container not on the Docker daemon: err %v, want it to name DAIV_SANDBOX_DIALER_IMAGE", err)
	}
}

func TestStartDialerPassesTheRefusedRanges(t *testing.T) {
	f := newFakeDriver(t)
	f.set(func(f *fakeDriver) {
		f.selfImages["self"] = "sha256:self"
		f.hostNetworks = []netip.Prefix{netip.MustParsePrefix("192.0.2.7/32"), netip.MustParsePrefix("2001:db8::/64")}
	})
	cfg := egressConfig()
	cfg.EgressInternal = []netip.Prefix{netip.MustParsePrefix("198.51.100.0/24")}
	cfg.EgressAllowPrivate = []netip.Prefix{netip.MustParsePrefix("10.1.0.0/16")}
	if _, err := StartDialer(testCtx(t), f, cfg, "self"); err != nil {
		t.Fatal(err)
	}
	created, _ := f.dialerLists()
	want := []string{
		"HostNetworks sha256:self", "EnsureDialer sha256:self",
		"AttachDialer " + created[0] + " -internal=192.0.2.7/32,2001:db8::/64,198.51.100.0/24 -allow=10.1.0.0/16",
	}
	if !slices.Equal(f.journal(), want) {
		t.Fatalf("calls %q, want %q", f.journal(), want)
	}
}

func TestStartDialerNeedsTheHostsAddresses(t *testing.T) {
	f := newFakeDriver(t)
	f.set(func(f *fakeDriver) {
		f.selfImages["self"] = "sha256:self"
		f.hostNetworks = nil
	})
	if _, err := StartDialer(testCtx(t), f, egressConfig(), "self"); err == nil || !strings.Contains(err.Error(), "host's own addresses") {
		t.Fatalf("err %v, want the start to fail without the host's addresses", err)
	}
	if created, _ := f.dialerLists(); len(created) != 0 {
		t.Fatalf("created %v, want no dialer", created)
	}
}

func TestDialerOnSandboxdNetworkWarns(t *testing.T) {
	for _, tc := range []struct {
		name, network string
		warn          bool
	}{
		{"default network that sandboxd is on", "bridge", true},
		{"named network that sandboxd is on", "internal", true},
		{"network that sandboxd is not on", "egress", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := &logRecorder{}
			prev := slog.Default()
			slog.SetDefault(slog.New(logs))
			t.Cleanup(func() { slog.SetDefault(prev) })
			f := newFakeDriver(t)
			f.set(func(f *fakeDriver) {
				f.selfImages["self"] = "sha256:self"
				f.selfNetworks["self"] = []string{"bridge", "internal"}
			})
			cfg := egressConfig()
			cfg.EgressNetwork = tc.network
			if _, err := StartDialer(testCtx(t), f, cfg, "self"); err != nil {
				t.Fatal(err)
			}
			var warnings []string
			logs.mu.Lock()
			for _, r := range logs.records {
				if r.level == slog.LevelWarn {
					warnings = append(warnings, r.line)
				}
			}
			logs.mu.Unlock()
			if !tc.warn {
				if len(warnings) != 0 {
					t.Fatalf("warnings %q", warnings)
				}
				return
			}
			if len(warnings) != 1 || !strings.Contains(warnings[0], cfg.EgressNetwork) ||
				!strings.Contains(warnings[0], "DAIV_SANDBOX_EGRESS_PROXY_NETWORK") {
				t.Fatalf("warnings %q, want one naming %s and DAIV_SANDBOX_EGRESS_PROXY_NETWORK", warnings, cfg.EgressNetwork)
			}
		})
	}
}

func TestNoDialerWithoutEgress(t *testing.T) {
	f := newFakeDriver(t)
	cfg := egressConfig()
	cfg.CACertFile, cfg.CAKeyFile = "", ""
	sup, err := StartDialer(testCtx(t), f, cfg, "")
	if err != nil || sup != nil {
		t.Fatalf("StartDialer without egress = %v, %v; want no dialer and no error", sup, err)
	}
	if len(f.journal()) != 0 {
		t.Fatalf("calls %q without egress", f.journal())
	}
}
