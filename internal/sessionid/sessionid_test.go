package sessionid

import (
	"strings"
	"testing"
)

func TestSessionIDRoundTrip(t *testing.T) {
	cid := strings.Repeat("0123456789abcdef", 4)
	id := Format("node-a", cid)
	if id != "node-a."+cid {
		t.Fatalf("Format = %q", id)
	}
	node, got, err := Parse(id)
	if err != nil || node != "node-a" || got != cid {
		t.Fatalf("Parse(%q) = %q, %q, %v", id, node, got, err)
	}

	for _, bad := range []string{
		"", "node-a", ".x", "node-a.zz", "node-a.", "." + cid,
		"node-a." + cid[:63], "node-a." + cid + "0", "node-a." + strings.ToUpper(cid),
		"node-a." + cid[:62] + ".x", "node/a." + cid, "node a." + cid, "node-a.." + cid,
	} {
		if n, c, err := Parse(bad); err == nil {
			t.Errorf("Parse(%q) = %q, %q, want error", bad, n, c)
		}
	}
}
