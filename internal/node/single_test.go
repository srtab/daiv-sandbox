package node

import (
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"github.com/srtab/daiv-sandbox/internal/driver"
)

func TestDefaultNodeName(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"dip-daiv", "dip-daiv"},
		{"host.example.com", "host-example-com"},
		{strings.Repeat("a", 70), strings.Repeat("a", 63)},
		{"", "node"},
		{"...", "node"},
	} {
		if got := DefaultNodeName(tc.in); got != tc.want {
			t.Errorf("DefaultNodeName(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestValidateNode(t *testing.T) {
	for _, bad := range []string{"", "node.a", strings.Repeat("a", 64)} {
		if err := (Config{Node: bad}).ValidateNode(); err == nil || !strings.Contains(err.Error(), "DAIV_SANDBOX_NODE") {
			t.Errorf("ValidateNode(%q) = %v", bad, err)
		}
	}
	if err := (Config{Node: "node-a_1"}).ValidateNode(); err != nil {
		t.Fatal(err)
	}
}

func TestSelfContainerID(t *testing.T) {
	id := strings.Repeat("ab12", 16)
	with := "1 2 0:3 / /proc rw - proc proc rw\n" +
		"690 680 8:1 /var/lib/docker/containers/" + id + "/hostname /etc/hostname rw,relatime - ext4 /dev/sda1 rw\n"
	got, ok := SelfContainerID(strings.NewReader(with))
	if !ok || got != id {
		t.Fatalf("got %q, %v", got, ok)
	}
	other := strings.Replace(with, "/var/lib/docker", "/data/docker", 1)
	if got, ok := SelfContainerID(strings.NewReader(other)); !ok || got != id {
		t.Fatalf("other data root: %q, %v", got, ok)
	}
	if got, ok := SelfContainerID(strings.NewReader("1 2 0:3 / /proc rw - proc proc rw\n")); ok || got != "" {
		t.Fatalf("without: %q, %v", got, ok)
	}
}

func TestCheckSingle(t *testing.T) {
	t0 := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Second)
	err := CheckSingle("a", "n", "", []driver.NodeService{{ID: "a", Started: t1}, {ID: "b", Node: "n", Started: t0}})
	if err == nil {
		t.Fatal("want an error")
	}
	for _, s := range []string{"another sandboxd", `node "n"`, "order: stop-first", "router"} {
		if !strings.Contains(err.Error(), s) {
			t.Errorf("error %q lacks %q", err, s)
		}
	}
	if err := CheckSingle("a", "n", "", []driver.NodeService{{ID: "a", Started: t1}, {ID: "b", Node: "m", Started: t0}}); err != nil {
		t.Errorf("different node: %v", err)
	}
	if err := CheckSingle("a", "n", "n", []driver.NodeService{{ID: "a", Started: t1}, {ID: "b", Started: t0}}); err == nil {
		t.Error("unset node name resolves to the default and must conflict")
	}
	if err := CheckSingle("a", "n", "", []driver.NodeService{{ID: "d", Kind: "dialer"}}); err != nil {
		t.Errorf("dialer: %v", err)
	}
	if err := CheckSingle("a", "n", "n", []driver.NodeService{{ID: "d", Kind: "dialer"}}); err != nil {
		t.Errorf("dialer, default node: %v", err)
	}
}

func TestCheckSingleEarliestStays(t *testing.T) {
	t0 := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Millisecond)
	for _, tc := range []struct {
		name  string
		self  driver.NodeService
		other driver.NodeService
		exit  bool
	}{
		{"other started earlier", driver.NodeService{ID: "b", Started: t1}, driver.NodeService{ID: "c", Node: "n", Started: t0}, true},
		{"self started earlier", driver.NodeService{ID: "b", Started: t0}, driver.NodeService{ID: "a", Node: "n", Started: t1}, false},
		{"same instant, other id lower", driver.NodeService{ID: "b", Started: t0}, driver.NodeService{ID: "a", Node: "n", Started: t0}, true},
		{"same instant, other id higher", driver.NodeService{ID: "b", Started: t0}, driver.NodeService{ID: "c", Node: "n", Started: t0}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := CheckSingle(tc.self.ID, "n", "", []driver.NodeService{tc.self, tc.other})
			if (err != nil) != tc.exit {
				t.Fatalf("CheckSingle = %v, want exit %v", err, tc.exit)
			}
		})
	}
	if err := CheckSingle("b", "n", "", []driver.NodeService{{ID: "c", Node: "n", Started: t1}}); err == nil {
		t.Error("own container not listed: another sandboxd on the node must still conflict")
	}
}

func TestExactlyOneSandboxdStays(t *testing.T) {
	t0 := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	for seed := range uint64(500) {
		rng := rand.New(rand.NewPCG(seed, 0))
		all := make([]driver.NodeService, 2+rng.IntN(3))
		for i := range all {
			all[i] = driver.NodeService{ID: string(rune('a' + i)), Node: "n", Started: t0.Add(time.Duration(rng.IntN(3)) * time.Second)}
		}
		rng.Shuffle(len(all), func(i, j int) { all[i], all[j] = all[j], all[i] })
		var stay []string
		for _, s := range all {
			if CheckSingle(s.ID, "n", "", all) == nil {
				stay = append(stay, s.ID)
			}
		}
		if len(stay) != 1 {
			t.Fatalf("%v stay of %+v, want one", stay, all)
		}
	}
}
