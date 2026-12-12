package obs

import (
	"bufio"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/getsentry/sentry-go"
)

const (
	healthPath    = "/-/health/"
	sessionPrefix = "/session/"
)

type statusWriter struct {
	http.ResponseWriter
	status int
	wrote  bool
}

func (w *statusWriter) WriteHeader(code int) {
	if !w.wrote {
		w.status, w.wrote = code, true
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if !w.wrote {
		w.status, w.wrote = http.StatusOK, true
	}
	return w.ResponseWriter.Write(b)
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *statusWriter) Flush() {
	if !w.wrote {
		w.status, w.wrote = http.StatusOK, true
	}
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *statusWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	h, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("obs: underlying ResponseWriter does not support hijacking")
	}
	conn, rw, err := h.Hijack()
	if err == nil && !w.wrote {
		w.status, w.wrote = http.StatusSwitchingProtocols, true
	}
	return conn, rw, err
}

// AccessLog logs one line per request: method, path, status, duration, session and query keys (never values).
func AccessLog(next http.Handler) http.Handler { return AccessLogQuiet(next) }

// AccessLogQuiet is AccessLog, but a request to one of quiet that succeeds (status below 400) logs at Debug.
func AccessLogQuiet(next http.Handler, quiet ...string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w}
		defer func() {
			aborted := recover()
			if r.URL.Path == healthPath && aborted == nil {
				return
			}
			status := sw.status
			if status == 0 && aborted == nil {
				status = http.StatusOK
			}
			attrs := []any{
				"method", r.Method, "path", r.URL.Path, "status", status,
				"duration_ms", time.Since(start).Milliseconds(),
			}
			if s := sessionOf(r.URL.Path); s != "" {
				attrs = append(attrs, SessionKey, s)
			}
			if q := queryKeys(r); q != "" {
				attrs = append(attrs, "query", q)
			}
			if aborted != nil {
				slog.Warn("request", append(attrs, "aborted", true)...)
				panic(aborted)
			}
			if status >= http.StatusInternalServerError {
				slog.Warn("request", attrs...)
				sentry.AddBreadcrumb(&sentry.Breadcrumb{
					Category: "http", Level: sentry.LevelWarning,
					Message: r.Method + " " + r.URL.Path,
					Data:    map[string]interface{}{"status": status},
				})
				return
			}
			if status < http.StatusBadRequest && slices.Contains(quiet, r.URL.Path) {
				slog.Debug("request", attrs...)
				return
			}
			slog.Info("request", attrs...)
		}()
		next.ServeHTTP(sw, r)
	})
}

func sessionOf(path string) string {
	rest, ok := strings.CutPrefix(path, sessionPrefix)
	if !ok {
		return ""
	}
	id, _, _ := strings.Cut(rest, "/")
	return id
}

func queryKeys(r *http.Request) string {
	q := r.URL.Query()
	if len(q) == 0 {
		return ""
	}
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return strings.Join(keys, ",")
}
