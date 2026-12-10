package node

import (
	"strings"
	"testing"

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
	err := CheckSingle("a", "n", "", []driver.NodeService{{ID: "a"}, {ID: "b", Node: "n"}})
	if err == nil {
		t.Fatal("want an error")
	}
	for _, s := range []string{"another sandboxd", `node "n"`, "order: stop-first", "router"} {
		if !strings.Contains(err.Error(), s) {
			t.Errorf("error %q lacks %q", err, s)
		}
	}
	if err := CheckSingle("a", "n", "", []driver.NodeService{{ID: "b", Node: "m"}}); err != nil {
		t.Errorf("different node: %v", err)
	}
	if err := CheckSingle("a", "n", "n", []driver.NodeService{{ID: "b"}}); err == nil {
		t.Error("unset node name resolves to the default and must conflict")
	}
	if err := CheckSingle("a", "n", "", []driver.NodeService{{ID: "d", Kind: "dialer"}}); err != nil {
		t.Errorf("dialer: %v", err)
	}
	if err := CheckSingle("a", "n", "n", []driver.NodeService{{ID: "d", Kind: "dialer"}}); err != nil {
		t.Errorf("dialer, default node: %v", err)
	}
}
