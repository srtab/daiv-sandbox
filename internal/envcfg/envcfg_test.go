package envcfg_test

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/srtab/daiv-sandbox/internal/envcfg"
	"github.com/srtab/daiv-sandbox/internal/obs"
)

func secretsDir(t *testing.T, files map[string]string) {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	old := obs.SecretsDir
	obs.SecretsDir = dir
	t.Cleanup(func() { obs.SecretsDir = old })
}

func TestEveryGetterReadsSecretsDir(t *testing.T) {
	secretsDir(t, map[string]string{
		"daiv_sandbox_str":  "hello\n",
		"daiv_sandbox_int":  "42\n",
		"daiv_sandbox_secs": "1.5\n",
		"daiv_sandbox_bool": "true\n",
	})
	var r envcfg.Reader
	if got := r.Str("DAIV_SANDBOX_STR", ""); got != "hello" {
		t.Errorf("Str = %q", got)
	}
	if got := r.Int("DAIV_SANDBOX_INT", 0, 0, 100); got != 42 {
		t.Errorf("Int = %d", got)
	}
	if got := r.Seconds("DAIV_SANDBOX_SECS", 0); got != 1500*time.Millisecond {
		t.Errorf("Seconds = %v", got)
	}
	if got := r.Boolean("DAIV_SANDBOX_BOOL", false); !got {
		t.Error("Boolean = false")
	}
	if err := r.Err(); err != nil {
		t.Fatal(err)
	}
}

func TestUsedRecordsNames(t *testing.T) {
	secretsDir(t, nil)
	var r envcfg.Reader
	r.Str("DAIV_SANDBOX_A", "")
	if !slices.Contains(r.Used(), "DAIV_SANDBOX_A") {
		t.Errorf("Used() = %v", r.Used())
	}
}

func TestUnused(t *testing.T) {
	secretsDir(t, map[string]string{"daiv_sandbox_c": "x"})
	t.Setenv("DAIV_SANDBOX_A", "1")
	t.Setenv("DAIV_SANDBOX_REDIS_URL", "redis://")
	t.Setenv("DAIV_SANDBOX_TYPO", "1")
	t.Setenv("DAIV_SANDBOX_B_FILE", "/nowhere")
	t.Setenv("UNRELATED_SETTING", "1")

	unknown, retired := envcfg.Unused("DAIV_SANDBOX_",
		[]string{"DAIV_SANDBOX_A", "DAIV_SANDBOX_B"}, []string{"DAIV_SANDBOX_REDIS_URL"})

	if want := []string{"DAIV_SANDBOX_C", "DAIV_SANDBOX_TYPO"}; !reflect.DeepEqual(unknown, want) {
		t.Errorf("unknown = %v, want %v", unknown, want)
	}
	if want := []string{"DAIV_SANDBOX_REDIS_URL"}; !reflect.DeepEqual(retired, want) {
		t.Errorf("retired = %v, want %v", retired, want)
	}
}

func TestBooleanAcceptsPydanticValues(t *testing.T) {
	secretsDir(t, nil)
	for v, want := range map[string]bool{
		"1": true, "t": true, "T": true, "true": true, "TRUE": true, "y": true, "Y": true, "yes": true, "Yes": true,
		"on": true, "ON": true,
		"0": false, "f": false, "F": false, "false": false, "False": false, "n": false, "N": false, "no": false,
		"NO": false, "off": false, "Off": false,
	} {
		t.Setenv("DAIV_SANDBOX_BOOL", v)
		var r envcfg.Reader
		if got := r.Boolean("DAIV_SANDBOX_BOOL", !want); got != want || r.Err() != nil {
			t.Errorf("Boolean(%q) = %v, %v; want %v", v, got, r.Err(), want)
		}
	}
	for _, v := range []string{"2", "1.0", "enable", " true", "yup"} {
		t.Setenv("DAIV_SANDBOX_BOOL", v)
		var r envcfg.Reader
		if got := r.Boolean("DAIV_SANDBOX_BOOL", true); r.Err() == nil || !got {
			t.Errorf("Boolean(%q) = %v, %v; want the default and an error", v, got, r.Err())
		}
	}
}

func TestUnusedSkipsSecretNamedByAFileSetting(t *testing.T) {
	secretsDir(t, map[string]string{"daiv_sandbox_ca_cert": "pem", "daiv_sandbox_node_key": "k", "daiv_sandbox_stray": "x"})
	t.Setenv("DAIV_SANDBOX_CA_FILE", filepath.Join(obs.SecretsDir, "daiv_sandbox_ca_cert"))
	t.Setenv("DAIV_SANDBOX_KEY_FILE", filepath.Join(obs.SecretsDir, "daiv_sandbox_node_key"))
	t.Setenv("DAIV_SANDBOX_IGNORED_FILE", filepath.Join(obs.SecretsDir, "daiv_sandbox_stray"))

	unknown, _ := envcfg.Unused("DAIV_SANDBOX_", []string{"DAIV_SANDBOX_CA_FILE", "DAIV_SANDBOX_KEY"}, nil)

	if want := []string{"DAIV_SANDBOX_IGNORED_FILE", "DAIV_SANDBOX_STRAY"}; !reflect.DeepEqual(unknown, want) {
		t.Errorf("unknown = %v, want %v", unknown, want)
	}
}
