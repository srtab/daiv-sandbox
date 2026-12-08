package envcfg

import (
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"strconv"
	"time"

	"github.com/srtab/daiv-sandbox/poc/internal/obs"
)

// Reader collects every bad setting so a misconfiguration is reported once, whole.
type Reader struct{ errs []error }

func (r *Reader) Fail(format string, args ...any) {
	r.errs = append(r.errs, fmt.Errorf("config: "+format, args...))
}

func (r *Reader) Str(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

func (r *Reader) Int(name string, def, lo, hi int64) int64 {
	v := os.Getenv(name)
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
	v := os.Getenv(name)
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
	v := os.Getenv(name)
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
	v := os.Getenv(name)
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
	v, err := obs.SecretFromEnv(name)
	if err != nil {
		r.Fail("%v", err)
	}
	return v
}

func (r *Reader) Level(name string) slog.Level {
	l, err := obs.ParseLevel(os.Getenv(name))
	if err != nil {
		r.Fail("%s: %v", name, err)
	}
	return l
}

func (r *Reader) Rate(name string) float64 {
	v := os.Getenv(name)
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
	v := os.Getenv(name)
	if v == "" {
		return def
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		r.Fail("%s must be true or false, got %q", name, v)
		return def
	}
	return b
}

func (r *Reader) Err() error { return errors.Join(r.errs...) }
