package node

import (
	"bufio"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"strings"

	"github.com/srtab/daiv-sandbox/internal/api"
	"github.com/srtab/daiv-sandbox/internal/driver"
	"github.com/srtab/daiv-sandbox/internal/obs"
	"github.com/srtab/daiv-sandbox/internal/wire"
)

const (
	maxJSONBody       = 64 << 20
	workspaceNotFound = "Session not found or already closed"
	sessionNotFound   = "Session not found"
	noArchive         = "At least one of repo_archive, skills_archive or repos_archive must be provided"
	badMultipart      = "There was an error parsing the body"
)

var seedKinds = []string{"repo", "skills", "repos"}

type handler struct {
	m   *Manager
	cfg Config
	mux *http.ServeMux

	patterns map[string]bool
}

func NewHandler(m *Manager, cfg Config) http.Handler { return newHandler(m, cfg) }

func newHandler(m *Manager, cfg Config) *handler {
	h := &handler{m: m, cfg: cfg, mux: http.NewServeMux(), patterns: map[string]bool{}}
	routes := map[string]http.HandlerFunc{
		"POST /session/{$}":                h.auth(h.createSession),
		"POST /session/{id}/{$}":           h.auth(h.run),
		"GET /session/{id}/{$}":            h.auth(h.getSession),
		"DELETE /session/{id}/{$}":         h.auth(h.closeSession),
		"POST /session/{id}/seed/{$}":      h.auth(h.seed),
		"PUT /session/{id}/egress/{$}":     h.auth(h.updateEgress),
		"POST /session/{id}/exec/{$}":      h.auth(h.execStart),
		"GET /session/{id}/exec/{exec_id}": h.auth(h.execGet),
		"POST /session/{id}/browser/{$}":   h.auth(h.startBrowser),
		"DELETE /session/{id}/browser/{$}": h.auth(h.stopBrowser),
		"GET /session/{id}/browser/cdp":    h.auth(h.browserCDP),
		"GET /-/health/{$}":                h.health,
		"GET /-/version/{$}":               h.version,
		"GET /-/capabilities/{$}":          h.capabilities,
		"GET /-/node/{$}":                  h.nodeStatus,
		"POST /-/node/drain":               h.auth(h.setDrain(true)),
		"DELETE /-/node/drain":             h.auth(h.setDrain(false)),
	}
	for op, fn := range h.fsRoutes() {
		routes["POST /session/{id}/fs/"+op] = h.auth(fn)
	}
	for pattern, fn := range api.DocRoutes(obs.Version) {
		routes[pattern] = fn
	}
	for pattern, fn := range routes {
		h.mux.HandleFunc(pattern, fn)
		h.patterns[pattern] = true
	}
	return h
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h.redirectSlash(w, r) {
		return
	}
	h.mux.ServeHTTP(w, r)
}

// redirectSlash answers 307 as FastAPI does; ServeMux's own 301 would turn a POST into a GET. matches treats
// a pattern shared with the slashed path as that redirect.
func (h *handler) redirectSlash(w http.ResponseWriter, r *http.Request) bool {
	path := r.URL.Path
	if path == "/" || h.matches(r, path) {
		return false
	}
	other := path + "/"
	if strings.HasSuffix(path, "/") {
		other = strings.TrimSuffix(path, "/")
	}
	if !h.matches(r, other) {
		return false
	}
	api.RedirectTo(w, r, other)
	return true
}

func (h *handler) matches(r *http.Request, path string) bool {
	pattern := h.pattern(r, path)
	return h.patterns[pattern] && (strings.HasSuffix(path, "/") || h.pattern(r, path+"/") != pattern)
}

func (h *handler) pattern(r *http.Request, path string) string {
	probe := r.Clone(r.Context())
	probe.URL.Path, probe.URL.RawPath = path, ""
	_, pattern := h.mux.Handler(probe)
	return pattern
}

func (h *handler) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get("X-API-Key")
		switch {
		case key == "":
			writeDetail(w, http.StatusForbidden, "API Key header is missing")
		case subtle.ConstantTimeCompare([]byte(key), []byte(h.cfg.APIKey)) != 1:
			writeDetail(w, http.StatusForbidden, "Invalid API Key")
		default:
			next(w, r)
		}
	}
}

// httpError is a non-200 answer; detail is a string or a FastAPI validation list.
type httpError struct {
	status int
	detail any
}

func (e *httpError) Error() string { return fmt.Sprintf("http %d: %v", e.status, e.detail) }

func detailError(status int, detail string) error { return &httpError{status: status, detail: detail} }

type validationItem struct {
	Type string `json:"type"`
	Loc  []any  `json:"loc"`
	Msg  string `json:"msg"`
}

func invalid(typ, msg string, loc ...any) error {
	return &httpError{status: http.StatusUnprocessableEntity, detail: []validationItem{{Type: typ, Loc: loc, Msg: msg}}}
}

func atLeast(field string, n int) error {
	return invalid("greater_than_equal", fmt.Sprintf("Input should be greater than or equal to %d", n), "body", field)
}

// sessionFault names what could not be done to a sandbox when Docker or the link fails.
type sessionFault struct {
	action string
	err    error
}

func (e sessionFault) Error() string { return e.err.Error() }
func (e sessionFault) Unwrap() error { return e.err }

func (h *handler) fail(w http.ResponseWriter, r *http.Request, id, notFound string, err error) {
	var he *httpError
	var fault sessionFault
	switch {
	case errors.As(err, &he):
		writeJSON(w, he.status, map[string]any{"detail": he.detail})
	case errors.Is(err, wire.ErrTooLarge):
		writeDetail(w, http.StatusRequestEntityTooLarge, "Request body too large")
	case remoteCode(err) == wire.CodeBadRequest:
		h.fail(w, r, id, notFound, invalid("value_error", "Value error, "+err.Error(), "body"))
	case errors.Is(err, ErrBusy):
		writeDetail(w, http.StatusConflict, "Session is busy")
	case errors.Is(err, ErrSessionNotFound):
		writeDetail(w, http.StatusNotFound, notFound)
	case r.Context().Err() != nil:
		slog.Warn("client went away", "method", r.Method, "path", r.URL.Path, obs.SessionKey, id, "error", err)
	case errors.Is(err, driver.ErrUnavailable), errors.Is(err, context.DeadlineExceeded):
		action := "reached"
		if errors.As(err, &fault) {
			action = fault.action
		}
		slog.Warn("session unavailable", "method", r.Method, "path", r.URL.Path, obs.SessionKey, id, "error", err)
		writeDetail(w, http.StatusServiceUnavailable, fmt.Sprintf("Session '%s' could not be %s", id, action))
	default:
		slog.Error("request failed", "method", r.Method, "path", r.URL.Path, obs.SessionKey, id, "error", err)
		writeDetail(w, http.StatusInternalServerError, "Internal Server Error")
	}
}

func writeDetail(w http.ResponseWriter, status int, detail string) {
	writeJSON(w, status, api.ErrorMessage{Detail: detail})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		slog.Error("encoding a response failed", "status", status, "error", err)
		status = http.StatusInternalServerError
		b = []byte(`{"detail":"Internal Server Error"}`)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(append(b, '\n'))
}

// decodeBody reads a JSON object into v, which already holds the field defaults.
func decodeBody(w http.ResponseWriter, r *http.Request, v any, required ...string) error {
	data, err := readJSONBody(w, r)
	if err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return invalid("json_invalid", "JSON decode error", "body")
	}
	for _, name := range required {
		if _, ok := fields[name]; !ok {
			return invalid("missing", "Field required", "body", name)
		}
	}
	if err := json.Unmarshal(data, v); err != nil {
		return typeError(err)
	}
	return nil
}

func readJSONBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxJSONBody))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return nil, detailError(http.StatusRequestEntityTooLarge, "Request body too large")
		}
		return nil, err
	}
	return data, nil
}

func typeError(err error) error {
	loc := []any{"body"}
	var te *json.UnmarshalTypeError
	if errors.As(err, &te) && te.Field != "" {
		for _, f := range strings.Split(te.Field, ".") {
			loc = append(loc, f)
		}
	}
	return invalid("value_error", err.Error(), loc...)
}

// pydanticBool parses a query flag the way FastAPI does.
func pydanticBool(r *http.Request, name string) (bool, error) {
	if !r.URL.Query().Has(name) {
		return false, nil
	}
	switch strings.ToLower(r.URL.Query().Get(name)) {
	case "1", "on", "t", "true", "y", "yes":
		return true, nil
	case "0", "off", "f", "false", "n", "no":
		return false, nil
	}
	return false, invalid("bool_parsing", "Input should be a valid boolean, unable to interpret input", "query", name)
}

// session holds the session's lock for the whole request, as _workspace_executor does; warm
// restarts a stopped sandbox first, as today's _get_container does on access.
func (h *handler) session(w http.ResponseWriter, r *http.Request, warm bool, notFound string, fn func(ctx context.Context, id string) error) {
	ctx, id := r.Context(), r.PathValue("id")
	release, err := h.m.locks.Acquire(ctx, id, h.cfg.LockWait)
	if err == nil {
		h.m.touch(id)
		defer func() {
			h.m.touch(id)
			release()
		}()
		if warm {
			if err = h.m.Ensure(ctx, id); err != nil {
				err = sessionFault{"restarted", err}
			}
		}
		if err == nil {
			err = fn(ctx, id)
		}
	}
	if err != nil {
		h.fail(w, r, id, notFound, err)
	}
}

func (h *handler) createSession(w http.ResponseWriter, r *http.Request) {
	var req api.StartSessionRequest
	if err := decodeBody(w, r, &req, "base_image"); err != nil {
		h.fail(w, r, "", "", err)
		return
	}
	if req.Egress != nil {
		if err := req.Egress.Validate(); err != nil {
			h.fail(w, r, "", "", invalid("value_error", "Value error, "+err.Error(), "body", "egress"))
			return
		}
	}
	id, err := h.m.Create(r.Context(), req)
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, api.StartSessionResponse{SessionID: id})
	case errors.Is(err, ErrEgressUnavailable):
		writeDetail(w, http.StatusBadRequest, ErrEgressUnavailable.Error())
	case errors.Is(err, ErrDockerUnavailable):
		writeDetail(w, http.StatusBadRequest, ErrDockerUnavailable.Error())
	case (errors.Is(err, driver.ErrUnavailable) || errors.Is(err, driver.ErrNotFound)) && r.Context().Err() == nil:
		slog.Warn("sandbox could not be started", "error", err)
		writeDetail(w, http.StatusServiceUnavailable, "Sandbox could not be started")
	default:
		h.fail(w, r, "", "", err)
	}
}

func (h *handler) getSession(w http.ResponseWriter, r *http.Request) {
	h.session(w, r, true, workspaceNotFound, func(context.Context, string) error {
		w.WriteHeader(http.StatusNoContent)
		return nil
	})
}

// closeSession stops the browser first, never restarts a stopped sandbox and, like today, answers 204 for
// one that is gone.
func (h *handler) closeSession(w http.ResponseWriter, r *http.Request) {
	force, err := pydanticBool(r, "force")
	if err != nil {
		h.fail(w, r, "", "", err)
		return
	}
	h.session(w, r, false, workspaceNotFound, func(ctx context.Context, id string) error {
		if _, err := h.m.StopBrowser(ctx, id, force); err != nil {
			slog.Warn("closing the browser failed", obs.SessionKey, id, "error", err)
		}
		op, action := h.m.Stop, "stopped"
		if force {
			op, action = h.m.Remove, "removed"
		}
		if err := op(ctx, id); err != nil && !errors.Is(err, ErrSessionNotFound) {
			return sessionFault{action, err}
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	})
}

// updateEgress, like today, does not warm a stopped sandbox: the policy lives on the node.
func (h *handler) updateEgress(w http.ResponseWriter, r *http.Request) {
	var cfg api.EgressConfigRequest
	if err := decodeBody(w, r, &cfg); err != nil {
		h.fail(w, r, "", "", err)
		return
	}
	if err := cfg.Validate(); err != nil {
		h.fail(w, r, "", "", invalid("value_error", "Value error, "+err.Error(), "body"))
		return
	}
	h.session(w, r, false, sessionNotFound, func(ctx context.Context, id string) error {
		if err := h.m.SetEgress(ctx, id, cfg); errors.Is(err, ErrNoEgress) {
			return detailError(http.StatusConflict, ErrNoEgress.Error())
		} else if err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	})
}

// seed streams each archive part to the agent as it arrives, then marks the session seeded.
func (h *handler) seed(w http.ResponseWriter, r *http.Request) {
	parts, err := r.MultipartReader()
	if err != nil {
		h.fail(w, r, "", "", detailError(http.StatusUnprocessableEntity, noArchive))
		return
	}
	first, err := nextArchive(parts)
	if err == nil && first == nil {
		err = detailError(http.StatusUnprocessableEntity, noArchive)
	}
	if err != nil {
		h.fail(w, r, "", "", err)
		return
	}
	h.session(w, r, true, workspaceNotFound, func(ctx context.Context, id string) error {
		seen := map[string]bool{}
		for p := first; p != nil; {
			kind := strings.TrimSuffix(p.FormName(), "_archive")
			if seen[kind] {
				return detailError(http.StatusUnprocessableEntity, p.FormName()+" was provided more than once")
			}
			seen[kind] = true
			if err := h.m.CallWithBody(ctx, id, wire.OpSeed, wire.SeedArgs{Kind: kind}, p, nil); err != nil {
				return seedError(kind, err)
			}
			var err error
			if p, err = nextArchive(parts); err != nil {
				return err
			}
		}
		if err := h.m.Call(ctx, id, wire.OpSeedDone, nil, nil); err != nil {
			return seedError("", err)
		}
		seeded := []string{}
		for _, kind := range seedKinds {
			if seen[kind] {
				seeded = append(seeded, kind)
			}
		}
		writeJSON(w, http.StatusOK, api.SeedSessionResponse{Seeded: seeded})
		return nil
	})
}

// nextArchive skips form fields that are not archives, as FastAPI ignores unknown fields.
func nextArchive(mr *multipart.Reader) (*multipart.Part, error) {
	for {
		p, err := mr.NextPart()
		if err == io.EOF {
			return nil, nil
		}
		if err != nil {
			return nil, detailError(http.StatusBadRequest, badMultipart)
		}
		for _, kind := range seedKinds {
			if p.FormName() == kind+"_archive" {
				return p, nil
			}
		}
	}
}

func seedError(kind string, err error) error {
	var be *bodyError
	switch {
	case remoteCode(err) == wire.CodeAlreadySeeded:
		return detailError(http.StatusConflict, "Session already seeded")
	case remoteCode(err) == wire.CodeInvalidArchive:
		var re *wire.RemoteError
		errors.As(err, &re)
		return detailError(http.StatusUnprocessableEntity, fmt.Sprintf("%s_archive is invalid: %s", kind, re.Message))
	case errors.As(err, &be):
		return detailError(http.StatusBadRequest, badMultipart)
	}
	return err
}

func remoteCode(err error) string {
	var re *wire.RemoteError
	if errors.As(err, &re) {
		return re.Code
	}
	return ""
}

func (h *handler) health(w http.ResponseWriter, r *http.Request) {
	if _, err := h.m.Count(r.Context()); err != nil {
		slog.Warn("health check failed", "error", err)
		writeDetail(w, http.StatusServiceUnavailable, "Docker client is not responding")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (h *handler) version(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"version": obs.Version})
}

func (h *handler) capabilities(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, api.Capabilities{Browser: h.m.BrowserAvailable(), Docker: h.m.EngineAvailable()})
}

func (h *handler) nodeStatus(w http.ResponseWriter, r *http.Request) {
	n, err := h.m.Count(r.Context())
	if err != nil {
		slog.Warn("counting sessions failed", "error", err)
		writeDetail(w, http.StatusServiceUnavailable, "Docker client is not responding")
		return
	}
	writeJSON(w, http.StatusOK, api.NodeStatus{
		Node: h.cfg.Node, Sessions: n, Goroutines: runtime.NumGoroutine(), RSSBytes: rssBytes(), Draining: h.m.Draining(),
		Runtime:     h.cfg.Runtime,
		Clocksource: h.cfg.Clocksource, ClockWarning: h.cfg.ClockWarning,
	})
}

func (h *handler) setDrain(on bool) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		if err := h.m.SetDraining(on); err != nil {
			slog.Error("persisting the drain flag failed", "draining", on, "error", err)
			writeDetail(w, http.StatusInternalServerError, "Could not persist the drain flag")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func rssBytes() int64 {
	f, err := os.Open("/proc/self/status")
	if err != nil {
		return 0
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if rest, ok := strings.CutPrefix(sc.Text(), "VmRSS:"); ok {
			kb, err := strconv.ParseInt(strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(rest), "kB")), 10, 64)
			if err != nil {
				return 0
			}
			return kb << 10
		}
	}
	return 0
}
