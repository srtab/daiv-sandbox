package docker

import (
	"testing"
	"time"
)

func TestParseDockerTime(t *testing.T) {
	want := time.Date(2026, 6, 1, 12, 34, 56, 123456789, time.UTC)
	if got := parseDockerTime("2026-06-01T12:34:56.123456789Z"); !got.Equal(want) {
		t.Errorf("got %v, want %v", got, want)
	}
	for _, s := range []string{"0001-01-01T00:00:00Z", "", "garbage"} {
		if got := parseDockerTime(s); !got.IsZero() {
			t.Errorf("parseDockerTime(%q) = %v, want zero", s, got)
		}
	}
}
