package node

import (
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

var configEnv = []string{
	"POC_NODE", "POC_LISTEN", "POC_API_KEY", "POC_RUNTIME", "POC_STATE_DIR", "POC_CA_CERT_FILE", "POC_CA_KEY_FILE",
	"POC_DIALER_SOCKET", "POC_UPSTREAM_EXTRA_CA_FILE", "POC_FRAME_TAP_FILE", "POC_AGENT_DELIVERY", "POC_RUN_UID",
	"POC_RUN_GID", "POC_PIDS_LIMIT", "POC_LOCK_WAIT_SECONDS", "POC_COMMAND_TIMEOUT",
	"POC_LINK_KEEPALIVE_SECONDS", "POC_LINK_WRITE_TIMEOUT_SECONDS", "POC_DEFAULT_CPUS",
	"POC_BROWSER_IMAGE", "POC_BROWSER_START_TIMEOUT_SECONDS", "POC_BROWSER_PIDS_LIMIT",
	"POC_API_KEY_FILE", "POC_LOG_LEVEL", "POC_SENTRY_DSN", "POC_SENTRY_DSN_FILE", "POC_ENVIRONMENT",
	"POC_SENTRY_TRACES_SAMPLE_RATE", "POC_SENTRY_SEND_DEFAULT_PII",
	"POC_DOCKER_TIMEOUT_SECONDS", "POC_IMAGE_PULL_TIMEOUT_SECONDS", "POC_STOP_TIMEOUT_SECONDS",
	"POC_DOCKER_CONFIG", "DOCKER_CONFIG",
	"POC_REAPER_ENABLED", "POC_REAPER_INTERVAL_SECONDS", "POC_SESSION_GRACE_SECONDS", "POC_MAX_STOPPED_SESSIONS",
	"POC_RUNNING_SESSION_MAX_IDLE_SECONDS",
	"POC_ROUTERS", "POC_ADVERTISE_URL", "POC_ANNOUNCE_INTERVAL_SECONDS",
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
	setEnv(t, map[string]string{"POC_NODE": "node-a", "POC_API_KEY": "k"})
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	want := Config{
		Node: "node-a", Listen: ":8000", APIKey: "k", Runtime: "runsc", StateDir: "/var/lib/poc",
		AgentDelivery: DeliveryVolume, RunUID: 1000, RunGID: 1000, PidsLimit: 512, LockWait: 30 * time.Second,
		LinkKeepAlive: 15 * time.Second, LinkWriteTimeout: 10 * time.Second, DefaultCpus: 2,
		BrowserImage: defaultBrowserImage, BrowserStartTimeout: 20 * time.Second,
		BrowserPidsLimit: 576, LogLevel: slog.LevelInfo, Environment: EnvProduction,
		DockerTimeout: 60 * time.Second, ImagePullTimeout: 900 * time.Second, StopTimeout: 2 * time.Second,
		DockerConfig: "/h/.docker/config.json", ReaperEnabled: true, ReaperInterval: 600 * time.Second,
		SessionGrace: 21600 * time.Second, MaxStopped: 30, RunningMaxIdle: 14400 * time.Second,
		AnnounceInterval: 5 * time.Second,
	}
	if !reflect.DeepEqual(cfg, want) {
		t.Fatalf("defaults:\n got %+v\nwant %+v", cfg, want)
	}

	setEnv(t, map[string]string{
		"POC_NODE": "node-b", "POC_LISTEN": ":9102", "POC_API_KEY": "k2", "POC_RUNTIME": "runc", "POC_STATE_DIR": "/s",
		"POC_CA_CERT_FILE": "/ca.crt", "POC_CA_KEY_FILE": "/ca.key", "POC_DIALER_SOCKET": "/d.sock",
		"POC_UPSTREAM_EXTRA_CA_FILE": "/up.crt", "POC_FRAME_TAP_FILE": "/tap", "POC_AGENT_DELIVERY": "copy",
		"POC_RUN_UID": "1001", "POC_RUN_GID": "1002", "POC_PIDS_LIMIT": "64", "POC_LOCK_WAIT_SECONDS": "0.5",
		"POC_COMMAND_TIMEOUT": "600", "POC_LINK_KEEPALIVE_SECONDS": "20", "POC_LINK_WRITE_TIMEOUT_SECONDS": "5",
		"POC_DEFAULT_CPUS": "0.5", "POC_BROWSER_IMAGE": "browser:dev", "POC_BROWSER_START_TIMEOUT_SECONDS": "2.5",
		"POC_BROWSER_PIDS_LIMIT": "256", "POC_LOG_LEVEL": "debug", "POC_SENTRY_DSN": "https://k@o.example/1",
		"POC_ENVIRONMENT": "local", "POC_SENTRY_TRACES_SAMPLE_RATE": "0.25", "POC_SENTRY_SEND_DEFAULT_PII": "true",
		"POC_DOCKER_TIMEOUT_SECONDS": "30", "POC_IMAGE_PULL_TIMEOUT_SECONDS": "120", "POC_STOP_TIMEOUT_SECONDS": "5",
		"POC_DOCKER_CONFIG": "/cfg.json", "POC_REAPER_ENABLED": "0", "POC_REAPER_INTERVAL_SECONDS": "60",
		"POC_SESSION_GRACE_SECONDS": "0", "POC_MAX_STOPPED_SESSIONS": "0", "POC_RUNNING_SESSION_MAX_IDLE_SECONDS": "0",
	})
	cfg, err = LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	want = Config{
		Node: "node-b", Listen: ":9102", APIKey: "k2", Runtime: "runc", StateDir: "/s", CACertFile: "/ca.crt",
		CAKeyFile: "/ca.key", DialerSocket: "/d.sock", UpstreamExtraCAFile: "/up.crt", FrameTapFile: "/tap",
		AgentDelivery: DeliveryCopy, RunUID: 1001, RunGID: 1002, PidsLimit: 64, LockWait: 500 * time.Millisecond,
		CommandTimeout: 10 * time.Minute, LinkKeepAlive: 20 * time.Second, LinkWriteTimeout: 5 * time.Second,
		DefaultCpus: 0.5, BrowserImage: "browser:dev", BrowserStartTimeout: 2500 * time.Millisecond, BrowserPidsLimit: 256,
		LogLevel: slog.LevelDebug, SentryDSN: "https://k@o.example/1", Environment: EnvLocal,
		SentryTracesSampleRate: 0.25, SentrySendDefaultPII: true,
		DockerTimeout: 30 * time.Second, ImagePullTimeout: 120 * time.Second, StopTimeout: 5 * time.Second, DockerConfig: "/cfg.json",
		ReaperInterval: 60 * time.Second, AnnounceInterval: 5 * time.Second,
	}
	if !reflect.DeepEqual(cfg, want) {
		t.Fatalf("overrides:\n got %+v\nwant %+v", cfg, want)
	}

	for _, bad := range []map[string]string{
		{"POC_NODE": ""},
		{"POC_NODE": "node.a"},
		{"POC_API_KEY": ""},
		{"POC_AGENT_DELIVERY": "scp"},
		{"POC_RUN_UID": "x"},
		{"POC_RUN_GID": "-1"},
		{"POC_RUN_UID": "2147483648"},
		{"POC_RUN_GID": "9223372036854775807"},
		{"POC_MAX_STOPPED_SESSIONS": "2147483648"},
		{"POC_PIDS_LIMIT": "0"},
		{"POC_LOCK_WAIT_SECONDS": "soon"},
		{"POC_LOCK_WAIT_SECONDS": "-1"},
		{"POC_COMMAND_TIMEOUT": "-5"},
		{"POC_COMMAND_TIMEOUT": "1.5"},
		{"POC_LINK_KEEPALIVE_SECONDS": "0"},
		{"POC_LINK_KEEPALIVE_SECONDS": "-1"},
		{"POC_LINK_KEEPALIVE_SECONDS": "x"},
		{"POC_LINK_WRITE_TIMEOUT_SECONDS": "0"},
		{"POC_LINK_WRITE_TIMEOUT_SECONDS": "-1"},
		{"POC_LINK_WRITE_TIMEOUT_SECONDS": "x"},
		{"POC_DEFAULT_CPUS": "-1"},
		{"POC_DEFAULT_CPUS": "x"},
		{"POC_BROWSER_START_TIMEOUT_SECONDS": "0"},
		{"POC_BROWSER_START_TIMEOUT_SECONDS": "x"},
		{"POC_BROWSER_PIDS_LIMIT": "0"},
		{"POC_CA_CERT_FILE": "/ca.crt"},
		{"POC_CA_KEY_FILE": "/ca.key"},
		{"POC_SENTRY_TRACES_SAMPLE_RATE": "1.5"},
		{"POC_SENTRY_TRACES_SAMPLE_RATE": "x"},
		{"POC_SENTRY_SEND_DEFAULT_PII": "maybe"},
		{"POC_DOCKER_TIMEOUT_SECONDS": "0"},
		{"POC_IMAGE_PULL_TIMEOUT_SECONDS": "0"},
		{"POC_STOP_TIMEOUT_SECONDS": "-1"},
	} {
		env := map[string]string{"POC_NODE": "node-a", "POC_API_KEY": "k"}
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
	env := map[string]string{"POC_NODE": "node-a", "POC_API_KEY": "k"}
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
	setEnv(t, map[string]string{"POC_NODE": "node-a", "POC_API_KEY_FILE": writeSecret(t, "k\n")})
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.APIKey != "k" {
		t.Fatalf("APIKey = %q", cfg.APIKey)
	}
}

func TestConfigSentryDSNFromFile(t *testing.T) {
	setEnv(t, validEnv(map[string]string{"POC_SENTRY_DSN_FILE": writeSecret(t, "https://k@o.example/1\n")}))
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.SentryDSN != "https://k@o.example/1" {
		t.Fatalf("SentryDSN = %q", cfg.SentryDSN)
	}
}

func TestConfigAPIKeyBothFormsRejected(t *testing.T) {
	setEnv(t, validEnv(map[string]string{"POC_API_KEY_FILE": writeSecret(t, "other")}))
	_, err := LoadConfig()
	if err == nil || !strings.Contains(err.Error(), "POC_API_KEY_FILE") {
		t.Fatalf("err = %v", err)
	}
}

func TestConfigRejectsBadLogLevel(t *testing.T) {
	setEnv(t, validEnv(map[string]string{"POC_LOG_LEVEL": "loud"}))
	_, err := LoadConfig()
	if err == nil || !strings.Contains(err.Error(), "POC_LOG_LEVEL") {
		t.Fatalf("err = %v", err)
	}
}

func TestConfigRejectsBadEnvironment(t *testing.T) {
	setEnv(t, validEnv(map[string]string{"POC_ENVIRONMENT": "staging"}))
	_, err := LoadConfig()
	if err == nil || !strings.Contains(err.Error(), "POC_ENVIRONMENT") {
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
	setEnv(t, validEnv(map[string]string{"POC_STOP_TIMEOUT_SECONDS": "0"}))
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.StopTimeout != 0 {
		t.Fatalf("StopTimeout = %v, want 0", cfg.StopTimeout)
	}
}

func TestConfigDockerConfigDefault(t *testing.T) {
	base := map[string]string{"POC_NODE": "node-a", "POC_API_KEY": "k"}
	cases := []struct {
		name string
		env  map[string]string
		want string
	}{
		{"home", map[string]string{"HOME": "/h"}, "/h/.docker/config.json"},
		{"docker config dir", map[string]string{"HOME": "/h", "DOCKER_CONFIG": "/d"}, "/d/config.json"},
		{"explicit wins", map[string]string{"HOME": "/h", "DOCKER_CONFIG": "/d", "POC_DOCKER_CONFIG": "/x.json"}, "/x.json"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := map[string]string{}
			for k, v := range base {
				env[k] = v
			}
			for k, v := range tc.env {
				env[k] = v
			}
			setEnv(t, env)
			cfg, err := LoadConfig()
			if err != nil {
				t.Fatal(err)
			}
			if cfg.DockerConfig != tc.want {
				t.Fatalf("DockerConfig = %q, want %q", cfg.DockerConfig, tc.want)
			}
		})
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
		"POC_REAPER_INTERVAL_SECONDS":          "0",
		"POC_SESSION_GRACE_SECONDS":            "-1",
		"POC_MAX_STOPPED_SESSIONS":             "-1",
		"POC_RUNNING_SESSION_MAX_IDLE_SECONDS": "-1",
		"POC_REAPER_ENABLED":                   "maybe",
	} {
		setEnv(t, validEnv(map[string]string{name: value}))
		if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s=%q: err = %v, want one naming it", name, value, err)
		}
	}
}

func TestConfigAnnounceDefaults(t *testing.T) {
	setEnv(t, map[string]string{"POC_NODE": "node-a", "POC_API_KEY": "k"})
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
		"POC_NODE": "node-a", "POC_API_KEY": "k", "POC_ROUTERS": "no-such-host.invalid:9000",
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
		"POC_NODE": "node-a", "POC_API_KEY": "k", "POC_ROUTERS": "a:1, b:2", "POC_ADVERTISE_URL": "http://n1:8000",
		"POC_ANNOUNCE_INTERVAL_SECONDS": "2",
	})
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AdvertiseURL != "http://n1:8000" || !reflect.DeepEqual(cfg.Routers, []string{"a:1", "b:2"}) || cfg.AnnounceInterval != 2*time.Second {
		t.Fatalf("overrides: %+v", cfg)
	}

	for _, bad := range []map[string]string{
		{"POC_ROUTERS": "nohostport"},
		{"POC_ROUTERS": "r:1", "POC_ADVERTISE_URL": "n1:8000"},
		{"POC_ANNOUNCE_INTERVAL_SECONDS": "0"},
	} {
		env := map[string]string{"POC_NODE": "node-a", "POC_API_KEY": "k"}
		for k, v := range bad {
			env[k] = v
		}
		setEnv(t, env)
		if _, err := LoadConfig(); err == nil {
			t.Errorf("accepted %v", bad)
		}
	}
}

func TestConfigBrowserImageDefault(t *testing.T) {
	setEnv(t, map[string]string{"POC_NODE": "n", "POC_API_KEY": "k"})
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.BrowserImage != defaultBrowserImage {
		t.Fatalf("BrowserImage = %q, want %q", cfg.BrowserImage, defaultBrowserImage)
	}
}
