package main

import (
	"slices"
	"testing"
)

func TestParseInitPrune(t *testing.T) {
	if cfg := parseInit(nil); cfg.Prune != nil {
		t.Fatalf("no flag: Prune = %q, want nil", cfg.Prune)
	}
	cfg := parseInit([]string{"--prune-dirs", ".git,dist"})
	if want := []string{".git", "dist"}; !slices.Equal(cfg.Prune, want) {
		t.Fatalf("Prune = %q, want %q", cfg.Prune, want)
	}
}
