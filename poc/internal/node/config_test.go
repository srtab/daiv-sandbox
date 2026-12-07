package node

import (
	"reflect"
	"testing"
	"time"
)

var configEnv = []string{
	"POC_NODE", "POC_LISTEN", "POC_API_KEY", "POC_RUNTIME", "POC_STATE_DIR", "POC_CA_CERT_FILE", "POC_CA_KEY_FILE",
	"POC_DIALER_SOCKET", "POC_UPSTREAM_EXTRA_CA_FILE", "POC_FRAME_TAP_FILE", "POC_AGENT_DELIVERY", "POC_RUN_UID",
	"POC_RUN_GID", "POC_PIDS_LIMIT", "POC_LOCK_WAIT_SECONDS", "POC_COMMAND_TIMEOUT",
	"POC_LINK_KEEPALIVE_SECONDS", "POC_LINK_WRITE_TIMEOUT_SECONDS", "POC_DEFAULT_CPUS",
	"POC_BROWSER_IMAGE", "POC_BROWSER_START_TIMEOUT_SECONDS", "POC_BROWSER_PIDS_LIMIT",
}

func setEnv(t *testing.T, kv map[string]string) {
	t.Helper()
	for _, k := range configEnv {
		t.Setenv(k, "")
	}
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
		BrowserImage: "ghcr.io/srtab/daiv-sandbox-browser:0.6.0", BrowserStartTimeout: 20 * time.Second,
		BrowserPidsLimit: 1024,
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
		"POC_BROWSER_PIDS_LIMIT": "256",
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
