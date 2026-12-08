package node

import (
	"errors"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/srtab/daiv-sandbox/poc/internal/sessionid"
)

const (
	DeliveryVolume = "volume"
	DeliveryCopy   = "copy"
)

type Config struct {
	Node, Listen, APIKey, Runtime, StateDir, CACertFile, CAKeyFile, DialerSocket, UpstreamExtraCAFile, FrameTapFile, AgentDelivery string

	RunUID, RunGID                  int
	PidsLimit                       int64
	LockWait, CommandTimeout        time.Duration
	LinkKeepAlive, LinkWriteTimeout time.Duration
	DefaultCpus                     float64

	BrowserImage        string
	BrowserStartTimeout time.Duration
	BrowserPidsLimit    int64

	// Set by sandboxd after EnsureAgent, never read from the environment.
	AgentVolume string
	AgentBinary []byte

	Clocksource, ClockWarning string
}

func LoadConfig() (Config, error) {
	var r envReader
	c := Config{
		Node:                r.str("POC_NODE", ""),
		Listen:              r.str("POC_LISTEN", ":8000"),
		APIKey:              r.str("POC_API_KEY", ""),
		Runtime:             r.str("POC_RUNTIME", "runsc"),
		StateDir:            r.str("POC_STATE_DIR", "/var/lib/poc"),
		CACertFile:          r.str("POC_CA_CERT_FILE", ""),
		CAKeyFile:           r.str("POC_CA_KEY_FILE", ""),
		DialerSocket:        r.str("POC_DIALER_SOCKET", ""),
		UpstreamExtraCAFile: r.str("POC_UPSTREAM_EXTRA_CA_FILE", ""),
		FrameTapFile:        r.str("POC_FRAME_TAP_FILE", ""),
		AgentDelivery:       r.str("POC_AGENT_DELIVERY", DeliveryVolume),
		RunUID:              int(r.int("POC_RUN_UID", 1000, 0, math.MaxInt32)),
		RunGID:              int(r.int("POC_RUN_GID", 1000, 0, math.MaxInt32)),
		PidsLimit:           r.int("POC_PIDS_LIMIT", 512, 1, math.MaxInt64),
		LockWait:            r.seconds("POC_LOCK_WAIT_SECONDS", 30),
		LinkKeepAlive:       r.positiveSeconds("POC_LINK_KEEPALIVE_SECONDS", 15),
		LinkWriteTimeout:    r.positiveSeconds("POC_LINK_WRITE_TIMEOUT_SECONDS", 10),
		DefaultCpus:         r.nonNegativeFloat("POC_DEFAULT_CPUS", 2),
		CommandTimeout:      time.Duration(r.int("POC_COMMAND_TIMEOUT", 0, 0, math.MaxInt32)) * time.Second,
		BrowserImage:        r.str("POC_BROWSER_IMAGE", "ghcr.io/srtab/daiv-sandbox-browser:0.6.0"),
		BrowserStartTimeout: r.positiveSeconds("POC_BROWSER_START_TIMEOUT_SECONDS", 20),
		// Twice Chromium's measured peak (poc/evidence/round2/browser-pids.json), rounded up to a multiple of 64.
		BrowserPidsLimit: r.int("POC_BROWSER_PIDS_LIMIT", 576, 1, math.MaxInt64),
	}
	if _, _, err := sessionid.Parse(sessionid.Format(c.Node, strings.Repeat("0", 64))); err != nil {
		r.fail("POC_NODE must be 1-63 letters, digits, '-' or '_', got %q", c.Node)
	}
	if c.APIKey == "" {
		r.fail("POC_API_KEY is required")
	}
	if c.AgentDelivery != DeliveryVolume && c.AgentDelivery != DeliveryCopy {
		r.fail("POC_AGENT_DELIVERY must be %q or %q, got %q", DeliveryVolume, DeliveryCopy, c.AgentDelivery)
	}
	if (c.CACertFile == "") != (c.CAKeyFile == "") {
		r.fail("POC_CA_CERT_FILE and POC_CA_KEY_FILE must be set together")
	}
	return c, errors.Join(r.errs...)
}

type envReader struct{ errs []error }

func (r *envReader) fail(format string, args ...any) {
	r.errs = append(r.errs, fmt.Errorf("config: "+format, args...))
}

func (r *envReader) str(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

func (r *envReader) int(name string, def, lo, hi int64) int64 {
	v := os.Getenv(name)
	if v == "" {
		return def
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < lo || n > hi {
		r.fail("%s must be an integer in [%d, %d], got %q", name, lo, hi, v)
	}
	return n
}

func (r *envReader) seconds(name string, def float64) time.Duration {
	v := os.Getenv(name)
	if v == "" {
		return time.Duration(def * float64(time.Second))
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil || !(f >= 0 && f <= math.MaxInt32) {
		r.fail("%s must be a number of seconds >= 0, got %q", name, v)
		return 0
	}
	return time.Duration(f * float64(time.Second))
}

func (r *envReader) positiveSeconds(name string, def float64) time.Duration {
	d := r.seconds(name, def)
	if d == 0 {
		r.fail("%s must be a number of seconds > 0", name)
	}
	return d
}

func (r *envReader) nonNegativeFloat(name string, def float64) float64 {
	v := os.Getenv(name)
	if v == "" {
		return def
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil || !(f >= 0 && f <= math.MaxInt32) {
		r.fail("%s must be a number >= 0, got %q", name, v)
		return def
	}
	return f
}
