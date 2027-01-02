package node

import (
	"bytes"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

var configEnv = []string{
	"DAIV_SANDBOX_NODE", "DAIV_SANDBOX_HOST", "DAIV_SANDBOX_PORT", "DAIV_SANDBOX_API_KEY", "DAIV_SANDBOX_RUNTIME", "DAIV_SANDBOX_STATE_DIR", "DAIV_SANDBOX_EGRESS_CA_CERT_FILE", "DAIV_SANDBOX_EGRESS_CA_KEY_FILE",
	"DAIV_SANDBOX_EGRESS_ALLOW_PRIVATE_CIDRS", "DAIV_SANDBOX_EGRESS_INTERNAL_CIDRS",
	"DAIV_SANDBOX_DIALER_IMAGE", "DAIV_SANDBOX_EGRESS_PROXY_NETWORK", "DAIV_SANDBOX_NETWORK", "DAIV_SANDBOX_EGRESS_UPSTREAM_CA_FILE", "DAIV_SANDBOX_DEBUG_FRAME_TAP_FILE", "DAIV_SANDBOX_AGENT_DELIVERY", "DAIV_SANDBOX_RUN_UID",
	"DAIV_SANDBOX_RUN_GID", "DAIV_SANDBOX_PIDS_LIMIT", "DAIV_SANDBOX_SESSION_LOCK_WAIT_SECONDS", "DAIV_SANDBOX_COMMAND_TIMEOUT",
	"DAIV_SANDBOX_LINK_KEEPALIVE_SECONDS", "DAIV_SANDBOX_LINK_WRITE_TIMEOUT_SECONDS", "DAIV_SANDBOX_DEFAULT_CPUS",
	"DAIV_SANDBOX_BROWSER_IMAGE", "DAIV_SANDBOX_BROWSER_START_TIMEOUT_SECONDS", "DAIV_SANDBOX_BROWSER_PIDS_LIMIT",
	"DAIV_SANDBOX_API_KEY_FILE", "DAIV_SANDBOX_LOG_LEVEL", "DAIV_SANDBOX_SENTRY_DSN", "DAIV_SANDBOX_SENTRY_DSN_FILE", "DAIV_SANDBOX_ENVIRONMENT",
	"DAIV_SANDBOX_SENTRY_TRACES_SAMPLE_RATE", "DAIV_SANDBOX_SENTRY_SEND_DEFAULT_PII",
	"DAIV_SANDBOX_DOCKER_TIMEOUT_SECONDS", "DAIV_SANDBOX_IMAGE_PULL_TIMEOUT_SECONDS", "DAIV_SANDBOX_STOP_TIMEOUT_SECONDS",
	"DAIV_SANDBOX_DOCKER_CONFIG", "DOCKER_CONFIG",
	"DAIV_SANDBOX_ENGINE_RUNTIME", "DAIV_SANDBOX_ENGINE_IMAGE", "DAIV_SANDBOX_ENGINE_MEMORY_BYTES", "DAIV_SANDBOX_ENGINE_CPUS",
	"DAIV_SANDBOX_ENGINE_PIDS_LIMIT",
	"DAIV_SANDBOX_REAPER_ENABLED", "DAIV_SANDBOX_REAPER_INTERVAL_SECONDS", "DAIV_SANDBOX_SESSION_GRACE_SECONDS", "DAIV_SANDBOX_MAX_STOPPED_SESSIONS",
	"DAIV_SANDBOX_RUNNING_SESSION_MAX_IDLE_SECONDS",
	"DAIV_SANDBOX_FS_PRUNE_DIRS", "DAIV_SANDBOX_ROUTERS", "DAIV_SANDBOX_ADVERTISE_URL", "DAIV_SANDBOX_ANNOUNCE_INTERVAL_SECONDS",
}

func setEnv(t *testing.T, kv map[string]string) {
	t.Helper()
	for _, k := range configEnv {
		t.Setenv(k, "")
	}
	t.Setenv("HOME", "/h")
	for k, v := range kv {
		t.Setenv(k, v)
	}
}

func TestLoadConfig(t *testing.T) {
	setEnv(t, map[string]string{"DAIV_SANDBOX_NODE": "node-a", "DAIV_SANDBOX_API_KEY": "k"})
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	want := Config{
		Node: "node-a", Listen: "0.0.0.0:8000", APIKey: "k", Runtime: "auto", StateDir: "/var/lib/daiv-sandbox",
		EgressNetwork: "bridge", AgentDelivery: DeliveryVolume, RunUID: 1000, RunGID: 1000, PidsLimit: 512, LockWait: 30 * time.Second,
		LinkKeepAlive: 15 * time.Second, LinkWriteTimeout: 10 * time.Second, DefaultCpus: 2,
		BrowserImage: defaultBrowserImage, BrowserStartTimeout: 20 * time.Second,
		BrowserPidsLimit: 576, LogLevel: slog.LevelInfo, Environment: EnvProduction,
		EngineImage: "docker:29-dind", EngineMemoryBytes: 4 << 30, EngineCpus: 2, EnginePidsLimit: 2048,
		DockerTimeout: 60 * time.Second, ImagePullTimeout: 900 * time.Second, StopTimeout: 2 * time.Second,
		DockerConfig: "/h/.docker/config.json", ReaperEnabled: true, ReaperInterval: 600 * time.Second,
		SessionGrace: 21600 * time.Second, MaxStopped: 30, RunningMaxIdle: 14400 * time.Second,
		AnnounceInterval: 5 * time.Second,
	}
	if !reflect.DeepEqual(cfg, want) {
		t.Fatalf("defaults:\n got %+v\nwant %+v", cfg, want)
	}

	dockerConfig := filepath.Join(t.TempDir(), "cfg.json")
	if err := os.WriteFile(dockerConfig, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	setEnv(t, map[string]string{
		"DAIV_SANDBOX_NODE": "node-b", "DAIV_SANDBOX_HOST": "10.0.0.2", "DAIV_SANDBOX_PORT": "9102", "DAIV_SANDBOX_API_KEY": "k2", "DAIV_SANDBOX_RUNTIME": "runc", "DAIV_SANDBOX_STATE_DIR": "/s",
		"DAIV_SANDBOX_EGRESS_CA_CERT_FILE": "/ca.crt", "DAIV_SANDBOX_EGRESS_CA_KEY_FILE": "/ca.key", "DAIV_SANDBOX_DIALER_IMAGE": "daiv-sandbox:dev",
		"DAIV_SANDBOX_EGRESS_PROXY_NETWORK": "egress", "DAIV_SANDBOX_EGRESS_UPSTREAM_CA_FILE": "/up.crt",
		"DAIV_SANDBOX_EGRESS_ALLOW_PRIVATE_CIDRS": "10.1.2.3/16, fd12::/16", "DAIV_SANDBOX_EGRESS_INTERNAL_CIDRS": "192.0.2.7",
		"DAIV_SANDBOX_DEBUG_FRAME_TAP_FILE": "/tap", "DAIV_SANDBOX_AGENT_DELIVERY": "copy",
		"DAIV_SANDBOX_RUN_UID": "1001", "DAIV_SANDBOX_RUN_GID": "1002", "DAIV_SANDBOX_PIDS_LIMIT": "64", "DAIV_SANDBOX_SESSION_LOCK_WAIT_SECONDS": "0.5",
		"DAIV_SANDBOX_COMMAND_TIMEOUT": "600", "DAIV_SANDBOX_LINK_KEEPALIVE_SECONDS": "20", "DAIV_SANDBOX_LINK_WRITE_TIMEOUT_SECONDS": "5",
		"DAIV_SANDBOX_DEFAULT_CPUS": "0.5", "DAIV_SANDBOX_BROWSER_IMAGE": "browser:dev", "DAIV_SANDBOX_BROWSER_START_TIMEOUT_SECONDS": "2.5",
		"DAIV_SANDBOX_ENGINE_RUNTIME": "runsc-docker", "DAIV_SANDBOX_ENGINE_IMAGE": "docker:x",
		"DAIV_SANDBOX_ENGINE_MEMORY_BYTES": "1073741824", "DAIV_SANDBOX_ENGINE_CPUS": "1.5", "DAIV_SANDBOX_ENGINE_PIDS_LIMIT": "99",
		"DAIV_SANDBOX_BROWSER_PIDS_LIMIT": "256", "DAIV_SANDBOX_LOG_LEVEL": "debug", "DAIV_SANDBOX_SENTRY_DSN": "https://k@o.example/1",
		"DAIV_SANDBOX_ENVIRONMENT": "local", "DAIV_SANDBOX_SENTRY_TRACES_SAMPLE_RATE": "0.25", "DAIV_SANDBOX_SENTRY_SEND_DEFAULT_PII": "true",
		"DAIV_SANDBOX_DOCKER_TIMEOUT_SECONDS": "30", "DAIV_SANDBOX_IMAGE_PULL_TIMEOUT_SECONDS": "120", "DAIV_SANDBOX_STOP_TIMEOUT_SECONDS": "5",
		"DAIV_SANDBOX_DOCKER_CONFIG": dockerConfig, "DAIV_SANDBOX_REAPER_ENABLED": "0", "DAIV_SANDBOX_REAPER_INTERVAL_SECONDS": "60",
		"DAIV_SANDBOX_SESSION_GRACE_SECONDS": "0", "DAIV_SANDBOX_MAX_STOPPED_SESSIONS": "0", "DAIV_SANDBOX_RUNNING_SESSION_MAX_IDLE_SECONDS": "0",
	})
	cfg, err = LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	want = Config{
		Node: "node-b", Listen: "10.0.0.2:9102", APIKey: "k2", Runtime: "runc", StateDir: "/s", CACertFile: "/ca.crt",
		CAKeyFile: "/ca.key", DialerImage: "daiv-sandbox:dev", EgressNetwork: "egress",
		UpstreamExtraCAFile: "/up.crt", FrameTapFile: "/tap",
		EgressInternal: []netip.Prefix{netip.MustParsePrefix("192.0.2.7/32")}, EgressAllowPrivate: []netip.Prefix{
			netip.MustParsePrefix("10.1.0.0/16"), netip.MustParsePrefix("fd12::/16"),
		},
		AgentDelivery: DeliveryCopy, RunUID: 1001, RunGID: 1002, PidsLimit: 64, LockWait: 500 * time.Millisecond,
		CommandTimeout: 10 * time.Minute, LinkKeepAlive: 20 * time.Second, LinkWriteTimeout: 5 * time.Second,
		DefaultCpus: 0.5, BrowserImage: "browser:dev", BrowserStartTimeout: 2500 * time.Millisecond, EngineRuntime: "runsc-docker", EngineImage: "docker:x", EngineMemoryBytes: 1 << 30, EngineCpus: 1.5, EnginePidsLimit: 99,
		BrowserPidsLimit: 256,
		LogLevel:         slog.LevelDebug, SentryDSN: "https://k@o.example/1", Environment: EnvLocal,
		SentryTracesSampleRate: 0.25, SentrySendDefaultPII: true,
		DockerTimeout: 30 * time.Second, ImagePullTimeout: 120 * time.Second, StopTimeout: 5 * time.Second, DockerConfig: dockerConfig,
		ReaperInterval: 60 * time.Second, AnnounceInterval: 5 * time.Second,
	}
	if !reflect.DeepEqual(cfg, want) {
		t.Fatalf("overrides:\n got %+v\nwant %+v", cfg, want)
	}

	for _, bad := range []map[string]string{
		{"DAIV_SANDBOX_API_KEY": ""},
		{"DAIV_SANDBOX_AGENT_DELIVERY": "scp"},
		{"DAIV_SANDBOX_RUN_UID": "x"},
		{"DAIV_SANDBOX_RUN_GID": "-1"},
		{"DAIV_SANDBOX_RUN_UID": "2147483648"},
		{"DAIV_SANDBOX_RUN_GID": "9223372036854775807"},
		{"DAIV_SANDBOX_MAX_STOPPED_SESSIONS": "2147483648"},
		{"DAIV_SANDBOX_PIDS_LIMIT": "0"},
		{"DAIV_SANDBOX_SESSION_LOCK_WAIT_SECONDS": "soon"},
		{"DAIV_SANDBOX_SESSION_LOCK_WAIT_SECONDS": "-1"},
		{"DAIV_SANDBOX_COMMAND_TIMEOUT": "-5"},
		{"DAIV_SANDBOX_COMMAND_TIMEOUT": "1.5"},
		{"DAIV_SANDBOX_LINK_KEEPALIVE_SECONDS": "0"},
		{"DAIV_SANDBOX_LINK_KEEPALIVE_SECONDS": "-1"},
		{"DAIV_SANDBOX_LINK_KEEPALIVE_SECONDS": "x"},
		{"DAIV_SANDBOX_LINK_WRITE_TIMEOUT_SECONDS": "0"},
		{"DAIV_SANDBOX_LINK_WRITE_TIMEOUT_SECONDS": "-1"},
		{"DAIV_SANDBOX_LINK_WRITE_TIMEOUT_SECONDS": "x"},
		{"DAIV_SANDBOX_DEFAULT_CPUS": "-1"},
		{"DAIV_SANDBOX_DEFAULT_CPUS": "x"},
		{"DAIV_SANDBOX_BROWSER_START_TIMEOUT_SECONDS": "0"},
		{"DAIV_SANDBOX_BROWSER_START_TIMEOUT_SECONDS": "x"},
		{"DAIV_SANDBOX_BROWSER_PIDS_LIMIT": "0"},
		{"DAIV_SANDBOX_EGRESS_CA_CERT_FILE": "/ca.crt"},
		{"DAIV_SANDBOX_EGRESS_CA_KEY_FILE": "/ca.key"},
		{"DAIV_SANDBOX_EGRESS_ALLOW_PRIVATE_CIDRS": "10.0.0.0/33"},
		{"DAIV_SANDBOX_EGRESS_INTERNAL_CIDRS": "intranet"},
		{"DAIV_SANDBOX_SENTRY_TRACES_SAMPLE_RATE": "1.5"},
		{"DAIV_SANDBOX_SENTRY_TRACES_SAMPLE_RATE": "x"},
		{"DAIV_SANDBOX_SENTRY_SEND_DEFAULT_PII": "maybe"},
		{"DAIV_SANDBOX_DOCKER_TIMEOUT_SECONDS": "0"},
		{"DAIV_SANDBOX_IMAGE_PULL_TIMEOUT_SECONDS": "0"},
		{"DAIV_SANDBOX_STOP_TIMEOUT_SECONDS": "-1"},
	} {
		env := map[string]string{"DAIV_SANDBOX_NODE": "node-a", "DAIV_SANDBOX_API_KEY": "k"}
		for k, v := range bad {
			env[k] = v
		}
		setEnv(t, env)
		if cfg, err := LoadConfig(); err == nil {
			t.Errorf("LoadConfig with %v = %+v, want error", bad, cfg)
		}
	}
}

func validEnv(extra map[string]string) map[string]string {
	env := map[string]string{"DAIV_SANDBOX_NODE": "node-a", "DAIV_SANDBOX_API_KEY": "k"}
	for k, v := range extra {
		env[k] = v
	}
	return env
}

func TestConfigLogAndSentryDefaults(t *testing.T) {
	setEnv(t, validEnv(nil))
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.LogLevel != slog.LevelInfo || cfg.Environment != "production" || cfg.SentryDSN != "" ||
		cfg.SentryTracesSampleRate != 0 || cfg.SentrySendDefaultPII {
		t.Fatalf("defaults: %+v", cfg)
	}
}

func writeSecret(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestConfigAPIKeyFromFile(t *testing.T) {
	setEnv(t, map[string]string{"DAIV_SANDBOX_NODE": "node-a", "DAIV_SANDBOX_API_KEY_FILE": writeSecret(t, "k\n")})
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.APIKey != "k" {
		t.Fatalf("APIKey = %q", cfg.APIKey)
	}
}

func TestConfigSentryDSNFromFile(t *testing.T) {
	setEnv(t, validEnv(map[string]string{"DAIV_SANDBOX_SENTRY_DSN_FILE": writeSecret(t, "https://k@o.example/1\n")}))
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.SentryDSN != "https://k@o.example/1" {
		t.Fatalf("SentryDSN = %q", cfg.SentryDSN)
	}
}

func TestConfigAPIKeyBothFormsRejected(t *testing.T) {
	setEnv(t, validEnv(map[string]string{"DAIV_SANDBOX_API_KEY_FILE": writeSecret(t, "other")}))
	_, err := LoadConfig()
	if err == nil || !strings.Contains(err.Error(), "DAIV_SANDBOX_API_KEY_FILE") {
		t.Fatalf("err = %v", err)
	}
}

func TestConfigRejectsBadLogLevel(t *testing.T) {
	setEnv(t, validEnv(map[string]string{"DAIV_SANDBOX_LOG_LEVEL": "loud"}))
	_, err := LoadConfig()
	if err == nil || !strings.Contains(err.Error(), "DAIV_SANDBOX_LOG_LEVEL") {
		t.Fatalf("err = %v", err)
	}
}

func TestConfigRejectsBadEnvironment(t *testing.T) {
	setEnv(t, validEnv(map[string]string{"DAIV_SANDBOX_ENVIRONMENT": "staging"}))
	_, err := LoadConfig()
	if err == nil || !strings.Contains(err.Error(), "DAIV_SANDBOX_ENVIRONMENT") {
		t.Fatalf("err = %v", err)
	}
}

func TestConfigDockerTimeoutDefaults(t *testing.T) {
	setEnv(t, validEnv(nil))
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DockerTimeout != 60*time.Second || cfg.ImagePullTimeout != 900*time.Second || cfg.StopTimeout != 2*time.Second {
		t.Fatalf("got %v %v %v", cfg.DockerTimeout, cfg.ImagePullTimeout, cfg.StopTimeout)
	}
}

func TestConfigStopTimeoutZeroAllowed(t *testing.T) {
	setEnv(t, validEnv(map[string]string{"DAIV_SANDBOX_STOP_TIMEOUT_SECONDS": "0"}))
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.StopTimeout != 0 {
		t.Fatalf("StopTimeout = %v, want 0", cfg.StopTimeout)
	}
}

func TestConfigDockerConfigDefault(t *testing.T) {
	touch := func(t *testing.T, path string) string {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	cases := []struct {
		name  string
		setup func(t *testing.T, home, dir string) (env map[string]string, want string)
	}{
		{"home, missing", func(t *testing.T, home, _ string) (map[string]string, string) {
			return map[string]string{"HOME": home}, filepath.Join(home, ".docker", "config.json")
		}},
		{"docker config dir", func(t *testing.T, home, dir string) (map[string]string, string) {
			touch(t, filepath.Join(home, ".docker", "config.json"))
			return map[string]string{"HOME": home, "DOCKER_CONFIG": dir}, touch(t, filepath.Join(dir, "config.json"))
		}},
		{"docker config dir without a file falls back to home", func(t *testing.T, home, dir string) (map[string]string, string) {
			return map[string]string{"HOME": home, "DOCKER_CONFIG": dir}, touch(t, filepath.Join(home, ".docker", "config.json"))
		}},
		{"neither exists", func(t *testing.T, home, dir string) (map[string]string, string) {
			return map[string]string{"HOME": home, "DOCKER_CONFIG": dir}, filepath.Join(dir, "config.json")
		}},
		{"explicit wins", func(t *testing.T, home, dir string) (map[string]string, string) {
			touch(t, filepath.Join(dir, "config.json"))
			x := touch(t, filepath.Join(t.TempDir(), "x.json"))
			return map[string]string{"HOME": home, "DOCKER_CONFIG": dir, "DAIV_SANDBOX_DOCKER_CONFIG": x}, x
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env, want := tc.setup(t, t.TempDir(), t.TempDir())
			env["DAIV_SANDBOX_NODE"], env["DAIV_SANDBOX_API_KEY"] = "node-a", "k"
			setEnv(t, env)
			cfg, err := LoadConfig()
			if err != nil {
				t.Fatal(err)
			}
			if cfg.DockerConfig != want {
				t.Fatalf("DockerConfig = %q, want %q", cfg.DockerConfig, want)
			}
		})
	}
}

func TestConfigExplicitDockerConfigMustExist(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "config.json")
	setEnv(t, map[string]string{"DAIV_SANDBOX_NODE": "node-a", "DAIV_SANDBOX_API_KEY": "k", "DAIV_SANDBOX_DOCKER_CONFIG": missing})
	_, err := LoadConfig()
	if err == nil || !strings.Contains(err.Error(), "DAIV_SANDBOX_DOCKER_CONFIG") {
		t.Fatalf("err = %v, want one naming DAIV_SANDBOX_DOCKER_CONFIG", err)
	}
}

func TestConfigDockerConfigErrorKeepsValueOut(t *testing.T) {
	const secret = "s3cr3t-registry-token"
	inline := `{"auths":{"registry.example.com":{"auth":"` + secret + `"}}}`
	setEnv(t, map[string]string{"DAIV_SANDBOX_NODE": "node-a", "DAIV_SANDBOX_API_KEY": "k", "DAIV_SANDBOX_DOCKER_CONFIG": inline})
	_, err := LoadConfig()
	if err == nil || !strings.Contains(err.Error(), "DAIV_SANDBOX_DOCKER_CONFIG") {
		t.Fatalf("err = %v, want one naming DAIV_SANDBOX_DOCKER_CONFIG", err)
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("err leaks the configured value: %v", err)
	}

	long := strings.Repeat("x", 5000)
	setEnv(t, map[string]string{"DAIV_SANDBOX_NODE": "node-a", "DAIV_SANDBOX_API_KEY": "k", "DAIV_SANDBOX_DOCKER_CONFIG": long})
	_, err = LoadConfig()
	if err == nil || !strings.Contains(err.Error(), "DAIV_SANDBOX_DOCKER_CONFIG") {
		t.Fatalf("a 5000-byte value: err = %v, want one naming DAIV_SANDBOX_DOCKER_CONFIG", err)
	}
	if strings.Contains(err.Error(), long[:100]) {
		t.Fatalf("err leaks the configured value: %v", err)
	}
}

func TestConfigReaperDefaults(t *testing.T) {
	setEnv(t, validEnv(nil))
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.ReaperEnabled || cfg.ReaperInterval != 600*time.Second || cfg.SessionGrace != 21600*time.Second ||
		cfg.MaxStopped != 30 || cfg.RunningMaxIdle != 14400*time.Second {
		t.Fatalf("got enabled %v, interval %v, grace %v, cap %d, idle %v",
			cfg.ReaperEnabled, cfg.ReaperInterval, cfg.SessionGrace, cfg.MaxStopped, cfg.RunningMaxIdle)
	}
}

func TestConfigReaperRejectsBadValues(t *testing.T) {
	for name, value := range map[string]string{
		"DAIV_SANDBOX_REAPER_INTERVAL_SECONDS":          "0",
		"DAIV_SANDBOX_SESSION_GRACE_SECONDS":            "-1",
		"DAIV_SANDBOX_MAX_STOPPED_SESSIONS":             "-1",
		"DAIV_SANDBOX_RUNNING_SESSION_MAX_IDLE_SECONDS": "-1",
		"DAIV_SANDBOX_REAPER_ENABLED":                   "maybe",
	} {
		setEnv(t, validEnv(map[string]string{name: value}))
		if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s=%q: err = %v, want one naming it", name, value, err)
		}
	}
}

func TestConfigAnnounceDefaults(t *testing.T) {
	setEnv(t, map[string]string{"DAIV_SANDBOX_NODE": "node-a", "DAIV_SANDBOX_API_KEY": "k"})
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Routers) != 0 || cfg.AdvertiseURL != "" || cfg.AnnounceInterval != 5*time.Second {
		t.Fatalf("defaults: routers %v advertise %q interval %v", cfg.Routers, cfg.AdvertiseURL, cfg.AnnounceInterval)
	}
}

func TestConfigDoesNotResolveRouters(t *testing.T) {
	setEnv(t, map[string]string{
		"DAIV_SANDBOX_NODE": "node-a", "DAIV_SANDBOX_API_KEY": "k", "DAIV_SANDBOX_ROUTERS": "no-such-host.invalid:9000",
	})
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AdvertiseURL != "" {
		t.Fatalf("advertise url %q derived at load", cfg.AdvertiseURL)
	}
}

func TestConfigAnnounceOverrides(t *testing.T) {
	setEnv(t, map[string]string{
		"DAIV_SANDBOX_NODE": "node-a", "DAIV_SANDBOX_API_KEY": "k", "DAIV_SANDBOX_ROUTERS": "a:1, b:2", "DAIV_SANDBOX_ADVERTISE_URL": "http://n1:8000",
		"DAIV_SANDBOX_ANNOUNCE_INTERVAL_SECONDS": "2",
	})
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AdvertiseURL != "http://n1:8000" || !reflect.DeepEqual(cfg.Routers, []string{"a:1", "b:2"}) || cfg.AnnounceInterval != 2*time.Second {
		t.Fatalf("overrides: %+v", cfg)
	}

	for _, bad := range []map[string]string{
		{"DAIV_SANDBOX_ROUTERS": "nohostport"},
		{"DAIV_SANDBOX_ROUTERS": "r:1", "DAIV_SANDBOX_ADVERTISE_URL": "n1:8000"},
		{"DAIV_SANDBOX_ANNOUNCE_INTERVAL_SECONDS": "0"},
	} {
		env := map[string]string{"DAIV_SANDBOX_NODE": "node-a", "DAIV_SANDBOX_API_KEY": "k"}
		for k, v := range bad {
			env[k] = v
		}
		setEnv(t, env)
		if _, err := LoadConfig(); err == nil {
			t.Errorf("accepted %v", bad)
		}
	}
}

func TestParseRouter(t *testing.T) {
	for entry, want := range map[string]routerAddr{
		"r:8000":                    {host: "r", port: "8000"},
		"r:8000/prefix":             {host: "r", port: "8000/prefix"},
		"r:":                        {host: "r"},
		"[::1]:8000":                {host: "::1", port: "8000"},
		"http://r":                  {host: "r", port: "80", baseURL: "http://r"},
		"https://r":                 {host: "r", port: "443", baseURL: "https://r"},
		"HTTPS://r:8443/a%20b/":     {host: "r", port: "8443", baseURL: "https://r:8443/a%20b"},
		"https://[fd00::1]:8443":    {host: "fd00::1", port: "8443", baseURL: "https://[fd00::1]:8443"},
		"https://r.example.com:/p/": {host: "r.example.com", port: "443", baseURL: "https://r.example.com:/p"},
	} {
		if got, err := parseRouter(entry); err != nil || got != want {
			t.Errorf("parseRouter(%q) = %+v, %v, want %+v", entry, got, err, want)
		}
	}
}

func TestConfigRejectsBadRouterURLs(t *testing.T) {
	for _, entry := range []string{"https://", "https://:443", "https://r?", "https://r?a=b", "https://r#f", "https://u:made-up-pass@r"} {
		setEnv(t, validEnv(map[string]string{"DAIV_SANDBOX_ROUTERS": entry, "DAIV_SANDBOX_ADVERTISE_URL": "https://n1"}))
		_, err := LoadConfig()
		if err == nil || !strings.Contains(err.Error(), "DAIV_SANDBOX_ROUTERS") {
			t.Errorf("%q: err = %v, want one naming DAIV_SANDBOX_ROUTERS", entry, err)
		} else if strings.Contains(err.Error(), "made-up-pass") {
			t.Errorf("err leaks the password: %v", err)
		}
	}
}

func TestConfigHTTPSRouterNeedsAdvertiseURL(t *testing.T) {
	setEnv(t, validEnv(map[string]string{"DAIV_SANDBOX_ROUTERS": "r1:8000,https://r2"}))
	if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), "DAIV_SANDBOX_ADVERTISE_URL is required") {
		t.Fatalf("err = %v, want one asking for DAIV_SANDBOX_ADVERTISE_URL", err)
	}
	setEnv(t, validEnv(map[string]string{"DAIV_SANDBOX_ROUTERS": "https://r", "DAIV_SANDBOX_ADVERTISE_URL": "https://n1"}))
	if _, err := LoadConfig(); err != nil {
		t.Fatal(err)
	}
	setEnv(t, validEnv(map[string]string{"DAIV_SANDBOX_ROUTERS": "r:8000,r:8000/prefix,r:,http://r"}))
	if _, err := LoadConfig(); err != nil {
		t.Fatal(err)
	}
}

func TestWarnPlainHTTP(t *testing.T) {
	for _, tc := range []struct {
		routers   []string
		advertise string
		want      string
	}{
		{[]string{"r:8000"}, "", "[r:8000]"},
		{[]string{"10.0.0.1:8000/prefix", "http://r", "https://r"}, "https://n1", "[10.0.0.1:8000/prefix http://r]"},
		{[]string{"https://r"}, "http://n1:8000", "[http://n1:8000]"},
		{[]string{"https://r"}, "https://n1", ""},
		{[]string{"127.0.0.1:8000", "127.0.0.1:8000/prefix", "[::1]:8000", "localhost:8000", "http://127.0.0.1"}, "", ""},
		{[]string{"127.0.0.1:8000"}, "http://127.0.0.1:8001", ""},
	} {
		logs := &logRecorder{}
		prev := slog.Default()
		slog.SetDefault(slog.New(logs))
		WarnPlainHTTP(Config{Routers: tc.routers, AdvertiseURL: tc.advertise})
		slog.SetDefault(prev)

		lines := logs.lines()
		if tc.want == "" && len(lines) == 0 {
			continue
		}
		if tc.want == "" || len(lines) != 1 || logs.count(slog.LevelWarn) != 1 || !strings.HasSuffix(lines[0], " plain="+tc.want) {
			t.Errorf("%v, advertise %q: logged %q, want one warning about %q", tc.routers, tc.advertise, lines, tc.want)
		}
	}
}

func TestConfigBrowserImageDefault(t *testing.T) {
	setEnv(t, map[string]string{"DAIV_SANDBOX_NODE": "n", "DAIV_SANDBOX_API_KEY": "k"})
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.BrowserImage != defaultBrowserImage {
		t.Fatalf("BrowserImage = %q, want %q", cfg.BrowserImage, defaultBrowserImage)
	}
}

func TestEgressNetworkFallback(t *testing.T) {
	for _, tc := range []struct {
		env  map[string]string
		want string
	}{
		{map[string]string{}, "bridge"},
		{map[string]string{"DAIV_SANDBOX_NETWORK": "a"}, "a"},
		{map[string]string{"DAIV_SANDBOX_EGRESS_PROXY_NETWORK": "b"}, "b"},
		{map[string]string{"DAIV_SANDBOX_NETWORK": "a", "DAIV_SANDBOX_EGRESS_PROXY_NETWORK": "b"}, "b"},
	} {
		tc.env["DAIV_SANDBOX_NODE"], tc.env["DAIV_SANDBOX_API_KEY"] = "n", "k"
		setEnv(t, tc.env)
		cfg, err := LoadConfig()
		if err != nil {
			t.Fatal(err)
		}
		if cfg.EgressNetwork != tc.want {
			t.Errorf("%v: EgressNetwork = %q, want %q", tc.env, cfg.EgressNetwork, tc.want)
		}
	}
}

func TestListenFromHostAndPort(t *testing.T) {
	setEnv(t, map[string]string{
		"DAIV_SANDBOX_NODE": "n", "DAIV_SANDBOX_API_KEY": "k", "DAIV_SANDBOX_HOST": "127.0.0.1", "DAIV_SANDBOX_PORT": "9100",
	})
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Listen != "127.0.0.1:9100" {
		t.Fatalf("Listen = %q", cfg.Listen)
	}

	setEnv(t, map[string]string{"DAIV_SANDBOX_NODE": "n", "DAIV_SANDBOX_API_KEY": "k"})
	if cfg, err = LoadConfig(); err != nil || cfg.Listen != "0.0.0.0:8000" {
		t.Fatalf("default Listen = %q, %v", cfg.Listen, err)
	}
}

func TestListenRejectsBadPort(t *testing.T) {
	for _, port := range []string{"x", "0", "70000", "-1"} {
		setEnv(t, map[string]string{"DAIV_SANDBOX_NODE": "n", "DAIV_SANDBOX_API_KEY": "k", "DAIV_SANDBOX_PORT": port})
		if _, err := LoadConfig(); err == nil {
			t.Errorf("accepted port %q", port)
		}
	}
}

func TestStartWarnsAboutUnusedSettings(t *testing.T) {
	setEnv(t, map[string]string{"DAIV_SANDBOX_NODE": "n", "DAIV_SANDBOX_API_KEY": "k"})
	t.Setenv("DAIV_SANDBOX_REDIS_URL", "x")
	t.Setenv("DAIV_SANDBOX_TYPO", "y")
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	_, used, err := LoadConfigUsed()
	if err != nil {
		t.Fatal(err)
	}
	WarnUnused(used)

	out := buf.String()
	if strings.Count(out, "\n") != 1 || !strings.Contains(out, "level=WARN") || !strings.Contains(out, `msg="settings ignored"`) ||
		!strings.Contains(out, "retired=[DAIV_SANDBOX_REDIS_URL]") || !strings.Contains(out, "unknown=[DAIV_SANDBOX_TYPO]") {
		t.Fatalf("log output:\n%s", out)
	}
}

func TestWarnUnusedIsSilentWhenClean(t *testing.T) {
	setEnv(t, map[string]string{"DAIV_SANDBOX_NODE": "n", "DAIV_SANDBOX_API_KEY": "k"})
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	_, used, _ := LoadConfigUsed()
	WarnUnused(used)
	if buf.Len() != 0 {
		t.Fatalf("log output: %s", buf.String())
	}
}

func TestConfigFsPruneDirs(t *testing.T) {
	cases := []struct {
		name, value string
		want        []string
	}{
		{"unset", "", nil},
		{"blank items", " , ", nil},
		{"list", ".git, node_modules", []string{".git", "node_modules"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			setEnv(t, validEnv(map[string]string{"DAIV_SANDBOX_FS_PRUNE_DIRS": c.value}))
			cfg, err := LoadConfig()
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(cfg.FsPruneDirs, c.want) {
				t.Fatalf("FsPruneDirs = %#v, want %#v", cfg.FsPruneDirs, c.want)
			}
		})
	}
}

func TestConfigFsPruneDirsRejectsPaths(t *testing.T) {
	for _, v := range []string{"a/b", "..", ".", ".git,/abs"} {
		setEnv(t, validEnv(map[string]string{"DAIV_SANDBOX_FS_PRUNE_DIRS": v}))
		if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), "DAIV_SANDBOX_FS_PRUNE_DIRS") {
			t.Errorf("%q: err = %v", v, err)
		}
	}
}

// A secret pasted into any setting, or into its _FILE, must not reach the error, which goes to logs and Sentry.
func TestConfigErrorsNeverShowAPastedSecret(t *testing.T) {
	const secret = "-----BEGIN PRIVATE KEY-----\nMC4CAQAwBQYDK2VwBCIEIHNlY3JldA\n-----END PRIVATE KEY-----"
	_, used, _ := LoadConfigUsed()
	if len(used) < 20 {
		t.Fatalf("only %d settings read: %v", len(used), used)
	}
	for _, name := range used {
		for _, name := range []string{name, name + "_FILE"} {
			t.Run(name, func(t *testing.T) {
				t.Setenv(name, secret)
				if _, _, err := LoadConfigUsed(); err != nil && strings.Contains(err.Error(), "BEGIN PRIVATE") {
					t.Errorf("the error shows the value: %.200v", err)
				}
			})
		}
	}
}

// anyText are the settings that may hold any text at load. Every other one must refuse junk, not ignore it.
var anyText = map[string]bool{
	"DAIV_SANDBOX_API_KEY": true, "DAIV_SANDBOX_BROWSER_IMAGE": true, "DAIV_SANDBOX_DEBUG_FRAME_TAP_FILE": true,
	"DAIV_SANDBOX_DIALER_IMAGE": true, "DAIV_SANDBOX_EGRESS_PROXY_NETWORK": true, "DAIV_SANDBOX_EGRESS_UPSTREAM_CA_FILE": true,
	"DAIV_SANDBOX_ENGINE_IMAGE": true, "DAIV_SANDBOX_ENGINE_RUNTIME": true,
	"DAIV_SANDBOX_HOST": true, "DAIV_SANDBOX_NETWORK": true, "DAIV_SANDBOX_NODE": true, "DAIV_SANDBOX_SENTRY_DSN": true,
	"DAIV_SANDBOX_STATE_DIR": true,
}

func TestJunkSettingsAreRefused(t *testing.T) {
	_, used, _ := LoadConfigUsed()
	for _, name := range used {
		if anyText[name] {
			continue
		}
		t.Run(name, func(t *testing.T) {
			t.Setenv(name, strings.Repeat("/x", 3000))
			if _, _, err := LoadConfigUsed(); err == nil || !strings.Contains(err.Error(), name) {
				t.Errorf("no error names the setting: %v", err)
			}
		})
	}
}
