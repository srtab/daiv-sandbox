package node

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"math"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/srtab/daiv-sandbox/internal/dialer"
	"github.com/srtab/daiv-sandbox/internal/envcfg"
	"github.com/srtab/daiv-sandbox/internal/sessionid"
	"github.com/srtab/daiv-sandbox/internal/wire"
)

const (
	EnvLocal      = "local"
	EnvProduction = "production"

	DeliveryVolume = "volume"
	DeliveryCopy   = "copy"
)

// defaultBrowserImage is overridden at build time with -ldflags -X.
var defaultBrowserImage = "daiv-sandbox-browser:dev"

type Config struct {
	Node, Listen, APIKey, Runtime, StateDir, FrameTapFile, AgentDelivery   string
	CACertFile, CAKeyFile, UpstreamExtraCAFile, DialerImage, EgressNetwork string
	EgressAllowPrivate, EgressInternal                                     []netip.Prefix

	RunUID, RunGID                  int
	PidsLimit                       int64
	LockWait, CommandTimeout        time.Duration
	LinkKeepAlive, LinkWriteTimeout time.Duration
	DefaultCpus                     float64

	BrowserImage        string
	BrowserStartTimeout time.Duration
	BrowserPidsLimit    int64

	EngineRuntime, EngineImage         string
	EngineMemoryBytes, EnginePidsLimit int64
	EngineCpus                         float64

	DockerTimeout, ImagePullTimeout, StopTimeout time.Duration
	DockerConfig                                 string

	ReaperEnabled                                bool
	ReaperInterval, SessionGrace, RunningMaxIdle time.Duration
	MaxStopped                                   int

	// Set by sandboxd after EnsureAgent, never read from the environment.
	AgentVolume string
	AgentBinary []byte

	FsPruneDirs []string

	Routers          []string
	AdvertiseURL     string
	AnnounceInterval time.Duration

	Clocksource, ClockWarning string

	LogLevel               slog.Level
	SentryDSN, Environment string
	SentryTracesSampleRate float64
	SentrySendDefaultPII   bool
}

var Retired = envcfg.Retired

func WarnUnused(used []string) { envcfg.WarnUnused(used) }

func (c Config) ValidateNode() error {
	if _, _, err := sessionid.Parse(sessionid.Format(c.Node, strings.Repeat("0", 64))); err != nil {
		return fmt.Errorf("DAIV_SANDBOX_NODE must be 1-63 letters, digits, '-' or '_', got %q", c.Node)
	}
	return nil
}

func LoadConfig() (Config, error) {
	c, _, err := LoadConfigUsed()
	return c, err
}

func LoadConfigUsed() (Config, []string, error) {
	var r envcfg.Reader
	c := Config{
		Node:                r.Str("DAIV_SANDBOX_NODE", ""),
		Listen:              r.Listen(),
		APIKey:              r.Secret("DAIV_SANDBOX_API_KEY"),
		Runtime:             r.Str("DAIV_SANDBOX_RUNTIME", "auto"),
		StateDir:            r.Str("DAIV_SANDBOX_STATE_DIR", "/var/lib/daiv-sandbox"),
		CACertFile:          r.Str("DAIV_SANDBOX_EGRESS_CA_CERT_FILE", ""),
		CAKeyFile:           r.Str("DAIV_SANDBOX_EGRESS_CA_KEY_FILE", ""),
		DialerImage:         r.Str("DAIV_SANDBOX_DIALER_IMAGE", ""),
		EgressNetwork:       r.Str("DAIV_SANDBOX_EGRESS_PROXY_NETWORK", r.Str("DAIV_SANDBOX_NETWORK", "bridge")),
		UpstreamExtraCAFile: r.Str("DAIV_SANDBOX_EGRESS_UPSTREAM_CA_FILE", ""),
		FrameTapFile:        r.Str("DAIV_SANDBOX_DEBUG_FRAME_TAP_FILE", ""),
		AgentDelivery:       r.Str("DAIV_SANDBOX_AGENT_DELIVERY", DeliveryVolume),
		RunUID:              r.Int32("DAIV_SANDBOX_RUN_UID", 1000, 0, math.MaxInt32),
		RunGID:              r.Int32("DAIV_SANDBOX_RUN_GID", 1000, 0, math.MaxInt32),
		PidsLimit:           r.Int("DAIV_SANDBOX_PIDS_LIMIT", 512, 1, math.MaxInt64),
		LockWait:            r.Seconds("DAIV_SANDBOX_SESSION_LOCK_WAIT_SECONDS", 30),
		LinkKeepAlive:       r.PositiveSeconds("DAIV_SANDBOX_LINK_KEEPALIVE_SECONDS", 15),
		LinkWriteTimeout:    r.PositiveSeconds("DAIV_SANDBOX_LINK_WRITE_TIMEOUT_SECONDS", 10),
		DefaultCpus:         r.NonNegativeFloat("DAIV_SANDBOX_DEFAULT_CPUS", 2),
		CommandTimeout:      wire.Seconds(r.Int32("DAIV_SANDBOX_COMMAND_TIMEOUT", 0, 0, math.MaxInt32)),
		BrowserImage:        r.Str("DAIV_SANDBOX_BROWSER_IMAGE", defaultBrowserImage),
		BrowserStartTimeout: r.PositiveSeconds("DAIV_SANDBOX_BROWSER_START_TIMEOUT_SECONDS", 20),
		// docs/rewrite/evidence/round2/browser-pids.json
		BrowserPidsLimit: r.Int("DAIV_SANDBOX_BROWSER_PIDS_LIMIT", 576, 1, math.MaxInt64),

		EngineRuntime:     r.Str("DAIV_SANDBOX_ENGINE_RUNTIME", ""),
		EngineImage:       r.Str("DAIV_SANDBOX_ENGINE_IMAGE", "docker:29-dind"),
		EngineMemoryBytes: r.Int("DAIV_SANDBOX_ENGINE_MEMORY_BYTES", 4<<30, 512<<20, math.MaxInt64),
		EngineCpus:        r.NonNegativeFloat("DAIV_SANDBOX_ENGINE_CPUS", 2),
		EnginePidsLimit:   r.Int("DAIV_SANDBOX_ENGINE_PIDS_LIMIT", 2048, 1, math.MaxInt32),

		DockerTimeout:    r.PositiveSeconds("DAIV_SANDBOX_DOCKER_TIMEOUT_SECONDS", 60),
		ImagePullTimeout: r.PositiveSeconds("DAIV_SANDBOX_IMAGE_PULL_TIMEOUT_SECONDS", 900),
		StopTimeout:      r.Seconds("DAIV_SANDBOX_STOP_TIMEOUT_SECONDS", 2),
		DockerConfig:     r.Str("DAIV_SANDBOX_DOCKER_CONFIG", ""),

		ReaperEnabled:  r.Boolean("DAIV_SANDBOX_REAPER_ENABLED", true),
		ReaperInterval: r.PositiveSeconds("DAIV_SANDBOX_REAPER_INTERVAL_SECONDS", 600),
		SessionGrace:   r.Seconds("DAIV_SANDBOX_SESSION_GRACE_SECONDS", 21600),
		MaxStopped:     r.Int32("DAIV_SANDBOX_MAX_STOPPED_SESSIONS", 30, 0, math.MaxInt32),
		RunningMaxIdle: r.Seconds("DAIV_SANDBOX_RUNNING_SESSION_MAX_IDLE_SECONDS", 14400),

		FsPruneDirs: splitList(r.Str("DAIV_SANDBOX_FS_PRUNE_DIRS", "")),

		Routers:          splitList(r.Str("DAIV_SANDBOX_ROUTERS", "")),
		AdvertiseURL:     r.Str("DAIV_SANDBOX_ADVERTISE_URL", ""),
		AnnounceInterval: r.PositiveSeconds("DAIV_SANDBOX_ANNOUNCE_INTERVAL_SECONDS", 5),

		SentryDSN:              r.Secret("DAIV_SANDBOX_SENTRY_DSN"),
		Environment:            r.Str("DAIV_SANDBOX_ENVIRONMENT", EnvProduction),
		SentryTracesSampleRate: r.Rate("DAIV_SANDBOX_SENTRY_TRACES_SAMPLE_RATE"),
		SentrySendDefaultPII:   r.Boolean("DAIV_SANDBOX_SENTRY_SEND_DEFAULT_PII", false),
	}
	c.EgressAllowPrivate = readPrefixes(&r, "DAIV_SANDBOX_EGRESS_ALLOW_PRIVATE_CIDRS")
	c.EgressInternal = readPrefixes(&r, "DAIV_SANDBOX_EGRESS_INTERNAL_CIDRS")
	c.LogLevel = r.Level("DAIV_SANDBOX_LOG_LEVEL")
	if c.DockerConfig == "" {
		c.DockerConfig = defaultDockerConfig()
	} else if _, err := os.Stat(c.DockerConfig); errors.Is(err, fs.ErrNotExist) {
		r.Fail("DAIV_SANDBOX_DOCKER_CONFIG names a file that does not exist (it must be a path, not the file's contents)")
	} else if err != nil {
		r.Fail("DAIV_SANDBOX_DOCKER_CONFIG names a file that cannot be read (it must be a path, not the file's contents)")
	}
	if c.Environment != EnvProduction && c.Environment != EnvLocal {
		r.Fail("DAIV_SANDBOX_ENVIRONMENT must be %q or %q, got %q", EnvLocal, EnvProduction, c.Environment)
	}
	if c.APIKey == "" {
		r.Fail("DAIV_SANDBOX_API_KEY is required")
	}
	if c.AgentDelivery != DeliveryVolume && c.AgentDelivery != DeliveryCopy {
		r.Fail("DAIV_SANDBOX_AGENT_DELIVERY must be %q or %q, got %q", DeliveryVolume, DeliveryCopy, c.AgentDelivery)
	}
	if (c.CACertFile == "") != (c.CAKeyFile == "") {
		r.Fail("DAIV_SANDBOX_EGRESS_CA_CERT_FILE and DAIV_SANDBOX_EGRESS_CA_KEY_FILE must be set together")
	}
	if !slices.Contains([]string{"auto", "runsc", "runc"}, c.Runtime) {
		r.Fail("DAIV_SANDBOX_RUNTIME must be auto, runsc or runc, got %q", c.Runtime)
	}
	for _, d := range c.FsPruneDirs {
		if d == "." || d == ".." || strings.ContainsRune(d, '/') {
			r.Fail("DAIV_SANDBOX_FS_PRUNE_DIRS must list plain directory names, got %q", d)
		}
	}
	validateAnnounce(&r, &c)
	return c, r.Used(), r.Err()
}

func readPrefixes(r *envcfg.Reader, name string) []netip.Prefix {
	var out []netip.Prefix
	for i, entry := range splitList(r.Str(name, "")) {
		ps, err := dialer.ParsePrefixes(entry)
		if err != nil {
			r.Fail("%s entry %d must be a CIDR range, got %q", name, i+1, entry)
		}
		out = append(out, ps...)
	}
	return out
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
	needsAdvertiseURL := false
	for i, entry := range c.Routers {
		router, err := parseRouter(entry)
		if err != nil {
			r.Fail("DAIV_SANDBOX_ROUTERS entry %d %v", i+1, err)
			return
		}
		needsAdvertiseURL = needsAdvertiseURL || router.https()
	}
	if c.AdvertiseURL != "" {
		if u, err := url.Parse(c.AdvertiseURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			r.Fail("DAIV_SANDBOX_ADVERTISE_URL must be an http or https URL, got %q", c.AdvertiseURL)
		}
		return
	}
	if needsAdvertiseURL {
		r.Fail("DAIV_SANDBOX_ADVERTISE_URL is required with an https URL in DAIV_SANDBOX_ROUTERS: " +
			"the default is a plain http URL, and the routers send the API key to it")
	}
}

type routerAddr struct {
	host, port string
	// Empty for a host:port entry, whose requests name the resolved address instead.
	baseURL string
}

func (r routerAddr) https() bool { return strings.HasPrefix(r.baseURL, "https://") }

func parseRouter(entry string) (routerAddr, error) {
	scheme, _, found := strings.Cut(entry, "://")
	defaultPort := map[string]string{"http": "80", "https": "443"}[strings.ToLower(scheme)]
	if !found || defaultPort == "" {
		host, port, err := net.SplitHostPort(entry)
		if err != nil {
			return routerAddr{}, errors.New("must be host:port or an http or https URL")
		}
		return routerAddr{host: host, port: port}, nil
	}
	u, err := url.Parse(entry)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return routerAddr{}, errors.New("must be a URL with a host and no credentials, query or fragment")
	}
	return routerAddr{
		host: u.Hostname(), port: cmp.Or(u.Port(), defaultPort), baseURL: strings.TrimRight(u.String(), "/"),
	}, nil
}

// WarnPlainHTTP logs once the configured URLs that carry the API key off this host without TLS.
func WarnPlainHTTP(c Config) {
	var plain []string
	for _, entry := range c.Routers {
		if r, err := parseRouter(entry); err == nil && !r.https() && !isLoopback(r.host) {
			plain = append(plain, entry)
		}
	}
	if u, err := url.Parse(c.AdvertiseURL); err == nil && u.Scheme == "http" && !isLoopback(u.Hostname()) {
		plain = append(plain, u.Redacted())
	}
	if len(plain) > 0 {
		slog.Warn("the API key crosses the network in plain http: use https URLs in DAIV_SANDBOX_ROUTERS and "+
			"DAIV_SANDBOX_ADVERTISE_URL, unless the network itself is encrypted", "plain", plain)
	}
}

func isLoopback(host string) bool {
	return strings.EqualFold(host, "localhost") || net.ParseIP(host).IsLoopback()
}

// localAddrToward uses a UDP "connection" to the router, which sends no packet.
func localAddrToward(router string) (string, error) {
	conn, err := net.Dial("udp", router)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	host, _, err := net.SplitHostPort(conn.LocalAddr().String())
	return host, err
}

// defaultDockerConfig picks the first file that exists, as docker-py did in 0.6.1.
func defaultDockerConfig() string {
	var paths []string
	if dir := os.Getenv("DOCKER_CONFIG"); dir != "" {
		paths = append(paths, filepath.Join(dir, "config.json"))
	}
	if home := os.Getenv("HOME"); home != "" {
		paths = append(paths, filepath.Join(home, ".docker", "config.json"))
	}
	for _, p := range paths {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	if len(paths) == 0 {
		return ""
	}
	return paths[0]
}
