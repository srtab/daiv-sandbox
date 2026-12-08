package main

import (
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/srtab/daiv-sandbox/poc/internal/obs"
)

func TestParseArgs(t *testing.T) {
	for _, tc := range []struct {
		args        []string
		socket      string
		healthcheck bool
	}{
		{nil, defaultSocket, false},
		{[]string{"-socket", "/x.sock"}, "/x.sock", false},
		{[]string{"healthcheck"}, defaultSocket, true},
		{[]string{"-socket", "/x.sock", "healthcheck"}, "/x.sock", true},
		{[]string{"healthcheck", "-socket", "/x.sock"}, "/x.sock", true},
	} {
		o, err := parseArgs(tc.args)
		if err != nil || o.socket != tc.socket || o.healthcheck != tc.healthcheck || o.dialTimeout != 10*time.Second {
			t.Errorf("%q: got %+v, %v", tc.args, o, err)
		}
	}
	for _, args := range [][]string{{"healthcheck", "extra"}, {"serve"}, {"-nope"}} {
		if _, err := parseArgs(args); err == nil {
			t.Errorf("%q: want an error", args)
		}
	}
}

func TestHealthcheckProbesTheGivenSocket(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "dialer.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	o, err := parseArgs([]string{"-socket", sock, "healthcheck"})
	if err != nil || !o.healthcheck {
		t.Fatalf("got %+v, %v", o, err)
	}
	if got := obs.HealthcheckUnix(o.socket, time.Second); got != 0 {
		t.Fatalf("healthcheck of %s = %d, want 0", sock, got)
	}
}
