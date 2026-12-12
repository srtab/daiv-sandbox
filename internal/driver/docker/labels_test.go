//go:build docker

package docker

import (
	"strings"
	"testing"
)

func TestLabelKeysAvoidTodaysKeys(t *testing.T) {
	today := map[string]bool{"daiv.sandbox.type": true, "daiv.sandbox.session": true, "daiv.sandbox.egress": true}
	for _, k := range []string{labelNode, labelKind, labelWorkspace, labelOwner} {
		if today[k] || !strings.HasPrefix(k, "daiv.sandbox.") {
			t.Errorf("label %q must be a daiv.sandbox.* key today's service does not use", k)
		}
	}
}

func TestVolumeNames(t *testing.T) {
	if agentVolumePrefix != "daiv-sandbox-agent-" || workspacePrefix != "daiv-sandbox-ws-" || helperPrefix != "daiv-sandbox-agent-fill-" {
		t.Fatalf("prefixes = %q %q %q", agentVolumePrefix, workspacePrefix, helperPrefix)
	}
}
