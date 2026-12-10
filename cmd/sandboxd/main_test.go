package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/srtab/daiv-sandbox/internal/obs"
)

func TestDrainWithoutKey(t *testing.T) {
	old := obs.SecretsDir
	obs.SecretsDir = t.TempDir()
	t.Cleanup(func() { obs.SecretsDir = old })
	t.Setenv("DAIV_SANDBOX_API_KEY", "")
	t.Setenv("DAIV_SANDBOX_API_KEY_FILE", "")

	var stderr bytes.Buffer
	if code := subcommand([]string{"drain", "on"}, &stderr); code != 1 {
		t.Fatalf("exit %d, want 1", code)
	}
	if got, want := stderr.String(), "drain: DAIV_SANDBOX_API_KEY (or _FILE) must be set\n"; got != want {
		t.Fatalf("stderr %q, want %q", got, want)
	}

	t.Setenv("DAIV_SANDBOX_API_KEY", "k")
	t.Setenv("DAIV_SANDBOX_API_KEY_FILE", "/k")
	stderr.Reset()
	if code := subcommand([]string{"drain", "on"}, &stderr); code != 1 {
		t.Fatalf("both set: exit %d, want 1", code)
	}
	if got := stderr.String(); !strings.HasPrefix(got, "drain: ") || !strings.Contains(got, "both DAIV_SANDBOX_API_KEY and") ||
		strings.Contains(got, "<nil>") {
		t.Fatalf("both set: stderr %q", got)
	}
}
