package envcfg

import (
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/srtab/daiv-sandbox/internal/obs"
)

const maxShown = 64

// Reader collects every bad setting so a misconfiguration is reported once, whole.
type Reader struct {
	errs []error
	used map[string]struct{}
}

func (r *Reader) lookup(name string) string {
	if r.used == nil {
		r.used = map[string]struct{}{}
	}
	r.used[name] = struct{}{}
	v, _, err := obs.Lookup(name)
	if err != nil {
		r.Fail("%v", err)
	}
	return v
}

// Used lists, sorted, every setting name read so far.
func (r *Reader) Used() []string {
	return slices.Sorted(maps.Keys(r.used))
}

// Fail prints no long or multi-line string argument: that is a file's contents pasted into the wrong setting.
func (r *Reader) Fail(format string, args ...any) {
	for i, a := range args {
		if s, ok := a.(string); ok && (len(s) > maxShown || strings.ContainsAny(s, "\r\n")) {
			args[i] = fmt.Sprintf("a value of %d characters", len(s))
		}
	}
	r.errs = append(r.errs, fmt.Errorf("config: "+format, args...))
}

func (r *Reader) Str(name, def string) string {
	if v := r.lookup(name); v != "" {
		return v
	}
	return def
}

func (r *Reader) Int(name string, def, lo, hi int64) int64 {
	v := r.lookup(name)
	if v == "" {
		return def
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < lo || n > hi {
		r.Fail("%s must be an integer in [%d, %d], got %q", name, lo, hi, v)
	}
	return n
}

func (r *Reader) Int32(name string, def, lo, hi int32) int {
	v := r.lookup(name)
	if v == "" {
		return int(def)
	}
	n, err := strconv.ParseInt(v, 10, 32)
	if err != nil || n < int64(lo) || n > int64(hi) {
		r.Fail("%s must be an integer in [%d, %d], got %q", name, lo, hi, v)
		return int(def)
	}
	return int(n)
}

func (r *Reader) Seconds(name string, def float64) time.Duration {
	v := r.lookup(name)
	if v == "" {
		return time.Duration(def * float64(time.Second))
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil || !(f >= 0 && f <= math.MaxInt32) {
		r.Fail("%s must be a number of seconds >= 0, got %q", name, v)
		return 0
	}
	return time.Duration(f * float64(time.Second))
}

func (r *Reader) PositiveSeconds(name string, def float64) time.Duration {
	d := r.Seconds(name, def)
	if d == 0 {
		r.Fail("%s must be a number of seconds > 0", name)
	}
	return d
}

func (r *Reader) NonNegativeFloat(name string, def float64) float64 {
	v := r.lookup(name)
	if v == "" {
		return def
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil || !(f >= 0 && f <= math.MaxInt32) {
		r.Fail("%s must be a number >= 0, got %q", name, v)
		return def
	}
	return f
}

func (r *Reader) Secret(name string) string {
	return r.lookup(name)
}

func (r *Reader) Level(name string) slog.Level {
	v := r.lookup(name)
	l, err := obs.ParseLevel(v)
	if err != nil {
		r.Fail("%s must be debug, info, warning or error, got %q", name, v)
	}
	return l
}

func (r *Reader) Rate(name string) float64 {
	v := r.lookup(name)
	if v == "" {
		return 0
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil || !(f >= 0 && f <= 1) {
		r.Fail("%s must be a number in [0, 1], got %q", name, v)
		return 0
	}
	return f
}

func (r *Reader) Boolean(name string, def bool) bool {
	v := r.lookup(name)
	if v == "" {
		return def
	}
	switch strings.ToLower(v) {
	case "1", "t", "true", "y", "yes", "on":
		return true
	case "0", "f", "false", "n", "no", "off":
		return false
	}
	r.Fail("%s must be true or false, got %q", name, v)
	return def
}

// Listen reads DAIV_SANDBOX_HOST and DAIV_SANDBOX_PORT as one host:port address.
func (r *Reader) Listen() string {
	host := r.Str("DAIV_SANDBOX_HOST", "0.0.0.0")
	port := r.Int("DAIV_SANDBOX_PORT", 8000, 1, 65535)
	return net.JoinHostPort(host, strconv.FormatInt(port, 10))
}

// ListenAddr is Listen for the subcommands that read nothing else.
func ListenAddr() (string, error) {
	var r Reader
	addr := r.Listen()
	return addr, r.Err()
}

var Retired = []string{
	"DAIV_SANDBOX_API_V1_STR",
	"DAIV_SANDBOX_EGRESS_PROXY_IMAGE",
	"DAIV_SANDBOX_EGRESS_PROXY_PORT",
	"DAIV_SANDBOX_EGRESS_PROXY_START_TIMEOUT_SECONDS",
	"DAIV_SANDBOX_EGRESS_PROXY_RUNTIME",
	"DAIV_SANDBOX_EGRESS_PROXY_MEMORY_BYTES",
	"DAIV_SANDBOX_EGRESS_PROXY_CPUS",
	"DAIV_SANDBOX_REDIS_URL",
	"DAIV_SANDBOX_SESSION_LOCK_TTL_SECONDS",
	"DAIV_SANDBOX_SESSION_LOCK_REFRESH_SECONDS",
}

// WarnUnused logs once the DAIV_SANDBOX_* variables and secret files no setting read.
func WarnUnused(used []string) {
	unknown, retired := Unused("DAIV_SANDBOX_", used, Retired)
	if len(unknown) > 0 || len(retired) > 0 {
		slog.Warn("settings ignored", "retired", retired, "unknown", unknown)
	}
}

func (r *Reader) Err() error { return errors.Join(r.errs...) }

// Unused reports environment variables and SecretsDir files under prefix that no setting read (unknown ones, and
// those named in retired); a file that a used _FILE setting points at counts as read.
func Unused(prefix string, used, retired []string) (unknown, retiredSet []string) {
	usedSet, namedFiles := map[string]bool{}, map[string]bool{}
	for _, n := range used {
		usedSet[n] = true
		for _, f := range []string{n, n + "_FILE"} {
			if p := os.Getenv(f); p != "" && strings.HasSuffix(f, "_FILE") {
				namedFiles[filepath.Clean(p)] = true
			}
		}
	}
	retiredNames := map[string]bool{}
	for _, n := range retired {
		retiredNames[n] = true
	}
	seen := map[string]bool{}
	report := func(name string) {
		if !strings.HasPrefix(name, prefix) || seen[name] {
			return
		}
		seen[name] = true
		base := strings.TrimSuffix(name, "_FILE")
		switch {
		case usedSet[name] || usedSet[base]:
		case retiredNames[name] || retiredNames[base]:
			retiredSet = append(retiredSet, base)
		default:
			unknown = append(unknown, name)
		}
	}
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		report(name)
	}
	entries, _ := os.ReadDir(obs.SecretsDir)
	for _, e := range entries {
		path := filepath.Join(obs.SecretsDir, e.Name())
		if namedFiles[path] {
			continue
		}
		if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
			report(strings.ToUpper(e.Name()))
		}
	}
	slices.Sort(unknown)
	slices.Sort(retiredSet)
	return slices.Compact(unknown), slices.Compact(retiredSet)
}
