package docker

import (
	"slices"
	"testing"

	"github.com/srtab/daiv-sandbox/internal/driver"
)

func TestSandboxEntrypoint(t *testing.T) {
	cases := []struct {
		name string
		dirs []string
		want []string
	}{
		{"default", nil, []string{driver.AgentPath, "init"}},
		{"empty", []string{}, []string{driver.AgentPath, "init"}},
		{"custom", []string{".git", "dist"}, []string{driver.AgentPath, "init", "--prune-dirs", ".git,dist"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := sandboxEntrypoint(driver.SandboxSpec{PruneDirs: c.dirs}); !slices.Equal(got, c.want) {
				t.Fatalf("got %q, want %q", got, c.want)
			}
		})
	}
}
