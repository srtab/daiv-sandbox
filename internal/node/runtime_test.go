package node

import (
	"strings"
	"testing"
)

func TestResolveRuntime(t *testing.T) {
	cases := []struct {
		name, requested string
		registered      []string
		want            string
		warn, errText   string
	}{
		{"auto picks runsc", "auto", []string{"runc", "runsc"}, "runsc", "", ""},
		{"auto falls back to runc", "auto", []string{"runc"}, "runc", "gVisor", ""},
		{"runsc missing", "runsc", []string{"runc"}, "", "", "runsc is not registered"},
		{"runsc registered", "runsc", []string{"runc", "runsc"}, "runsc", "", ""},
		{"runc kept", "runc", []string{"runc", "runsc"}, "runc", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, warn, err := ResolveRuntime(tc.requested, tc.registered)
			if tc.errText != "" {
				if err == nil || !strings.Contains(err.Error(), tc.errText) {
					t.Fatalf("error %v, want %q", err, tc.errText)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("got %q, %v; want %q", got, err, tc.want)
			}
			if (tc.warn == "") != (warn == "") || !strings.Contains(warn, tc.warn) {
				t.Fatalf("warning %q, want containing %q", warn, tc.warn)
			}
		})
	}
}

func TestLoadConfigRuntime(t *testing.T) {
	setEnv(t, map[string]string{"DAIV_SANDBOX_NODE": "n", "DAIV_SANDBOX_API_KEY": "k"})
	cfg, err := LoadConfig()
	if err != nil || cfg.Runtime != "auto" {
		t.Fatalf("default runtime %q, %v", cfg.Runtime, err)
	}
	setEnv(t, map[string]string{"DAIV_SANDBOX_NODE": "n", "DAIV_SANDBOX_API_KEY": "k", "DAIV_SANDBOX_RUNTIME": "kata"})
	if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), "DAIV_SANDBOX_RUNTIME") {
		t.Fatalf("kata: %v", err)
	}
}
