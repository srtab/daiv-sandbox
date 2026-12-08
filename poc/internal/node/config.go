package node

import (
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/srtab/daiv-sandbox/poc/internal/obs"
	"github.com/srtab/daiv-sandbox/poc/internal/sessionid"
)

const (
	EnvLocal      = "local"
	EnvProduction = "production"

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

	DockerTimeout, ImagePullTimeout, StopTimeout time.Duration
	DockerConfig                                 string

	ReaperEnabled                                bool
	ReaperInterval, SessionGrace, RunningMaxIdle time.Duration
	MaxStopped                                   int

	// Set by sandboxd after EnsureAgent, never read from the environment.
	AgentVolume string
	AgentBinary []byte

	Clocksource, ClockWarning string

	LogLevel               slog.Level
	SentryDSN, Environment string
	SentryTracesSampleRate float64
	SentrySendDefaultPII   bool
}

func LoadConfig() (Config, error) {
	var r envReader
	c := Config{
		Node:                r.str("POC_NODE", ""),
		Listen:              r.str("POC_LISTEN", ":8000"),
		APIKey:              r.secret("POC_API_KEY"),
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
		// poc/evidence/round2/browser-pids.json
		BrowserPidsLimit: r.int("POC_BROWSER_PIDS_LIMIT", 576, 1, math.MaxInt64),

		DockerTimeout:    r.positiveSeconds("POC_DOCKER_TIMEOUT_SECONDS", 60),
		ImagePullTimeout: r.positiveSeconds("POC_IMAGE_PULL_TIMEOUT_SECONDS", 900),
		StopTimeout:      r.seconds("POC_STOP_TIMEOUT_SECONDS", 2),
		DockerConfig:     r.str("POC_DOCKER_CONFIG", defaultDockerConfig()),

		ReaperEnabled:  r.boolean("POC_REAPER_ENABLED", true),
		ReaperInterval: r.positiveSeconds("POC_REAPER_INTERVAL_SECONDS", 600),
		SessionGrace:   r.seconds("POC_SESSION_GRACE_SECONDS", 21600),
		MaxStopped:     int(r.int("POC_MAX_STOPPED_SESSIONS", 30, 0, math.MaxInt32)),
		RunningMaxIdle: r.seconds("POC_RUNNING_SESSION_MAX_IDLE_SECONDS", 14400),

		SentryDSN:              r.secret("POC_SENTRY_DSN"),
		Environment:            r.str("POC_ENVIRONMENT", EnvProduction),
		SentryTracesSampleRate: r.rate("POC_SENTRY_TRACES_SAMPLE_RATE"),
		SentrySendDefaultPII:   r.boolean("POC_SENTRY_SEND_DEFAULT_PII", false),
	}
	c.LogLevel = r.level("POC_LOG_LEVEL")
	if c.Environment != EnvProduction && c.Environment != EnvLocal {
		r.fail("POC_ENVIRONMENT must be %q or %q, got %q", EnvLocal, EnvProduction, c.Environment)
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

func defaultDockerConfig() string {
	if dir := os.Getenv("DOCKER_CONFIG"); dir != "" {
		return filepath.Join(dir, "config.json")
	}
	if home := os.Getenv("HOME"); home != "" {
		return filepath.Join(home, ".docker", "config.json")
	}
	return ""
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

func (r *envReader) secret(name string) string {
	v, err := obs.SecretFromEnv(name)
	if err != nil {
		r.fail("%v", err)
	}
	return v
}

func (r *envReader) level(name string) slog.Level {
	l, err := obs.ParseLevel(os.Getenv(name))
	if err != nil {
		r.fail("%s: %v", name, err)
	}
	return l
}

func (r *envReader) rate(name string) float64 {
	v := os.Getenv(name)
	if v == "" {
		return 0
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil || !(f >= 0 && f <= 1) {
		r.fail("%s must be a number in [0, 1], got %q", name, v)
		return 0
	}
	return f
}

func (r *envReader) boolean(name string, def bool) bool {
	v := os.Getenv(name)
	if v == "" {
		return def
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		r.fail("%s must be true or false, got %q", name, v)
		return def
	}
	return b
}
