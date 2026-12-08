package node

import (
	"log/slog"
	"math"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/srtab/daiv-sandbox/poc/internal/envcfg"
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

	Routers          []string
	AdvertiseURL     string
	AnnounceInterval time.Duration

	Clocksource, ClockWarning string

	LogLevel               slog.Level
	SentryDSN, Environment string
	SentryTracesSampleRate float64
	SentrySendDefaultPII   bool
}

func LoadConfig() (Config, error) {
	var r envcfg.Reader
	c := Config{
		Node:                r.Str("POC_NODE", ""),
		Listen:              r.Str("POC_LISTEN", ":8000"),
		APIKey:              r.Secret("POC_API_KEY"),
		Runtime:             r.Str("POC_RUNTIME", "runsc"),
		StateDir:            r.Str("POC_STATE_DIR", "/var/lib/poc"),
		CACertFile:          r.Str("POC_CA_CERT_FILE", ""),
		CAKeyFile:           r.Str("POC_CA_KEY_FILE", ""),
		DialerSocket:        r.Str("POC_DIALER_SOCKET", ""),
		UpstreamExtraCAFile: r.Str("POC_UPSTREAM_EXTRA_CA_FILE", ""),
		FrameTapFile:        r.Str("POC_FRAME_TAP_FILE", ""),
		AgentDelivery:       r.Str("POC_AGENT_DELIVERY", DeliveryVolume),
		RunUID:              int(r.Int("POC_RUN_UID", 1000, 0, math.MaxInt32)),
		RunGID:              int(r.Int("POC_RUN_GID", 1000, 0, math.MaxInt32)),
		PidsLimit:           r.Int("POC_PIDS_LIMIT", 512, 1, math.MaxInt64),
		LockWait:            r.Seconds("POC_LOCK_WAIT_SECONDS", 30),
		LinkKeepAlive:       r.PositiveSeconds("POC_LINK_KEEPALIVE_SECONDS", 15),
		LinkWriteTimeout:    r.PositiveSeconds("POC_LINK_WRITE_TIMEOUT_SECONDS", 10),
		DefaultCpus:         r.NonNegativeFloat("POC_DEFAULT_CPUS", 2),
		CommandTimeout:      time.Duration(r.Int("POC_COMMAND_TIMEOUT", 0, 0, math.MaxInt32)) * time.Second,
		BrowserImage:        r.Str("POC_BROWSER_IMAGE", "ghcr.io/srtab/daiv-sandbox-browser:0.6.0"),
		BrowserStartTimeout: r.PositiveSeconds("POC_BROWSER_START_TIMEOUT_SECONDS", 20),
		// poc/evidence/round2/browser-pids.json
		BrowserPidsLimit: r.Int("POC_BROWSER_PIDS_LIMIT", 576, 1, math.MaxInt64),

		DockerTimeout:    r.PositiveSeconds("POC_DOCKER_TIMEOUT_SECONDS", 60),
		ImagePullTimeout: r.PositiveSeconds("POC_IMAGE_PULL_TIMEOUT_SECONDS", 900),
		StopTimeout:      r.Seconds("POC_STOP_TIMEOUT_SECONDS", 2),
		DockerConfig:     r.Str("POC_DOCKER_CONFIG", defaultDockerConfig()),

		ReaperEnabled:  r.Boolean("POC_REAPER_ENABLED", true),
		ReaperInterval: r.PositiveSeconds("POC_REAPER_INTERVAL_SECONDS", 600),
		SessionGrace:   r.Seconds("POC_SESSION_GRACE_SECONDS", 21600),
		MaxStopped:     int(r.Int("POC_MAX_STOPPED_SESSIONS", 30, 0, math.MaxInt32)),
		RunningMaxIdle: r.Seconds("POC_RUNNING_SESSION_MAX_IDLE_SECONDS", 14400),

		Routers:          splitList(r.Str("POC_ROUTERS", "")),
		AdvertiseURL:     r.Str("POC_ADVERTISE_URL", ""),
		AnnounceInterval: r.PositiveSeconds("POC_ANNOUNCE_INTERVAL_SECONDS", 5),

		SentryDSN:              r.Secret("POC_SENTRY_DSN"),
		Environment:            r.Str("POC_ENVIRONMENT", EnvProduction),
		SentryTracesSampleRate: r.Rate("POC_SENTRY_TRACES_SAMPLE_RATE"),
		SentrySendDefaultPII:   r.Boolean("POC_SENTRY_SEND_DEFAULT_PII", false),
	}
	c.LogLevel = r.Level("POC_LOG_LEVEL")
	if c.Environment != EnvProduction && c.Environment != EnvLocal {
		r.Fail("POC_ENVIRONMENT must be %q or %q, got %q", EnvLocal, EnvProduction, c.Environment)
	}
	if _, _, err := sessionid.Parse(sessionid.Format(c.Node, strings.Repeat("0", 64))); err != nil {
		r.Fail("POC_NODE must be 1-63 letters, digits, '-' or '_', got %q", c.Node)
	}
	if c.APIKey == "" {
		r.Fail("POC_API_KEY is required")
	}
	if c.AgentDelivery != DeliveryVolume && c.AgentDelivery != DeliveryCopy {
		r.Fail("POC_AGENT_DELIVERY must be %q or %q, got %q", DeliveryVolume, DeliveryCopy, c.AgentDelivery)
	}
	if (c.CACertFile == "") != (c.CAKeyFile == "") {
		r.Fail("POC_CA_CERT_FILE and POC_CA_KEY_FILE must be set together")
	}
	validateAnnounce(&r, &c)
	return c, r.Err()
}

func splitList(v string) []string {
	var out []string
	for _, p := range strings.Split(v, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func validateAnnounce(r *envcfg.Reader, c *Config) {
	for _, router := range c.Routers {
		if _, _, err := net.SplitHostPort(router); err != nil {
			r.Fail("POC_ROUTERS entries must be host:port, got %q", router)
			return
		}
	}
	if c.AdvertiseURL != "" {
		if u, err := url.Parse(c.AdvertiseURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			r.Fail("POC_ADVERTISE_URL must be an http or https URL, got %q", c.AdvertiseURL)
		}
		return
	}
	if len(c.Routers) == 0 {
		return
	}
	u, err := defaultAdvertiseURL(c.Routers[0], c.Listen)
	if err != nil {
		r.Fail("POC_ADVERTISE_URL is not set and cannot be derived: %v", err)
		return
	}
	c.AdvertiseURL = u
}

// defaultAdvertiseURL uses the local address of a UDP "connection" to the router, which sends no packet.
func defaultAdvertiseURL(router, listen string) (string, error) {
	_, port, err := net.SplitHostPort(listen)
	if err != nil {
		return "", err
	}
	conn, err := net.Dial("udp", router)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	host, _, err := net.SplitHostPort(conn.LocalAddr().String())
	if err != nil {
		return "", err
	}
	return "http://" + net.JoinHostPort(host, port), nil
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
