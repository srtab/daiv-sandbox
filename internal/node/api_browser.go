package node

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime/multipart"
	"net"
	"net/http"
	"regexp"
	"time"

	"github.com/coder/websocket"

	"github.com/srtab/daiv-sandbox/internal/api"
	"github.com/srtab/daiv-sandbox/internal/driver"
	"github.com/srtab/daiv-sandbox/internal/obs"
)

const (
	maxBrowserRequest = 64 << 10
	minBrowserMemory  = 256 << 20
	minBrowserCpus    = 0.25
	formOverhead      = 1 << 20
	cdpReadSize       = 32 << 10

	wsCloseNotFound websocket.StatusCode = 4404
)

var digestPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// startForm is the whole multipart body; FastAPI reads it all before checking any field.
type startForm struct {
	request, archive                 []byte // nil when the field is missing
	requestTooLarge, archiveTooLarge bool
}

// startBrowser checks the request, the image and the archive size in today's order, before the lock.
func (h *handler) startBrowser(w http.ResponseWriter, r *http.Request) {
	f, err := readStartForm(w, r)
	var req api.BrowserStartRequest
	if err == nil {
		req, err = f.parse()
	}
	switch {
	case err != nil:
	case !h.m.BrowserAvailable():
		err = detailError(http.StatusServiceUnavailable, "browser image unavailable")
	case f.archiveTooLarge:
		err = detailError(http.StatusUnprocessableEntity, "extension archive is too large")
	}
	if err != nil {
		h.fail(w, r, "", "", err)
		return
	}
	h.session(w, r, true, workspaceNotFound, func(ctx context.Context, id string) error {
		resp, err := h.m.StartBrowser(ctx, id, req, f.archive)
		if err != nil {
			return browserFault(r, err, "browser failed to start")
		}
		writeJSON(w, http.StatusOK, resp)
		return nil
	})
}

func (h *handler) stopBrowser(w http.ResponseWriter, r *http.Request) {
	force, err := pydanticBool(r, "force")
	if err != nil {
		h.fail(w, r, "", "", err)
		return
	}
	h.session(w, r, false, workspaceNotFound, func(ctx context.Context, id string) error {
		resp, err := h.m.StopBrowser(ctx, id, force)
		if err != nil {
			return browserFault(r, err, "browser failed to stop")
		}
		writeJSON(w, http.StatusOK, resp)
		return nil
	})
}

// browserCDP relays one stream to the browser's DevTools port as binary messages, without the session lock.
func (h *handler) browserCDP(w http.ResponseWriter, r *http.Request) {
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true, CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		return
	}
	ws.SetReadLimit(-1)
	id := r.PathValue("id")
	tunnel, cancel := context.WithCancel(r.Context())
	defer cancel()
	key := h.m.trackTunnel(id, cancel)
	defer h.m.untrackTunnel(id, key)
	st, err := h.m.OpenCDP(tunnel, id)
	code := websocket.StatusInternalError
	switch {
	case err == nil:
		relayCDP(tunnel, ws, st)
		return
	case errors.Is(err, ErrSessionNotFound), errors.Is(err, ErrBrowserNotRunning):
		code = wsCloseNotFound
	case tunnel.Err() != nil:
		code = websocket.StatusNormalClosure
	default:
		slog.Warn("opening a CDP tunnel failed", obs.SessionKey, id, "error", err)
	}
	_ = ws.Close(code, "")
}

// relayCDP pumps until either side ends or the tunnel is closed, then closes both and waits for the pumps.
// The pumps' websocket calls take no tunnel context: cancelling one drops the connection without a close frame.
func relayCDP(tunnel context.Context, ws *websocket.Conn, st net.Conn) {
	ended := make(chan websocket.StatusCode, 2)
	pump := func(name string, fn func(*websocket.Conn, net.Conn) websocket.StatusCode) {
		obs.Go(name, func() {
			code := websocket.StatusInternalError
			defer func() { ended <- code }()
			code = fn(ws, st)
		})
	}
	pump("cdp to browser", cdpToBrowser)
	pump("cdp to client", cdpToClient)
	code, pending := websocket.StatusNormalClosure, 2
	select {
	case code = <-ended:
		pending--
	case <-tunnel.Done():
	}
	_ = st.SetDeadline(time.Now())
	_ = st.Close()
	_ = ws.Close(code, "")
	for ; pending > 0; pending-- {
		<-ended
	}
}

func cdpToBrowser(ws *websocket.Conn, st net.Conn) websocket.StatusCode {
	for {
		typ, msg, err := ws.Reader(context.Background())
		switch {
		case err != nil:
			return websocket.StatusNormalClosure
		case typ != websocket.MessageBinary:
			return websocket.StatusUnsupportedData
		}
		if _, err := io.Copy(st, msg); err != nil {
			return websocket.StatusNormalClosure
		}
	}
}

func cdpToClient(ws *websocket.Conn, st net.Conn) websocket.StatusCode {
	buf := make([]byte, cdpReadSize)
	for {
		n, err := st.Read(buf)
		if n > 0 && ws.Write(context.Background(), websocket.MessageBinary, buf[:n]) != nil {
			return websocket.StatusNormalClosure
		}
		if err != nil {
			return websocket.StatusNormalClosure
		}
	}
}

// browserFault maps a browser failure to today's answers; session errors keep their own.
func browserFault(r *http.Request, err error, failed string) error {
	var he *httpError
	var fault sessionFault
	switch {
	case errors.As(err, &he), errors.As(err, &fault), errors.Is(err, ErrBusy), errors.Is(err, ErrSessionNotFound),
		r.Context().Err() != nil:
		return err
	case errors.Is(err, driver.ErrUnavailable), errors.Is(err, driver.ErrNotFound),
		errors.Is(err, ErrBrowserNotRunning), errors.Is(err, context.DeadlineExceeded):
		slog.Warn("browser unavailable", "method", r.Method, "path", r.URL.Path, "error", err)
		return detailError(http.StatusServiceUnavailable, "browser unavailable")
	}
	slog.Error("browser request failed", "method", r.Method, "path", r.URL.Path, obs.SessionKey, r.PathValue("id"), "error", err)
	return detailError(http.StatusInternalServerError, failed)
}

// readStartForm ends at a body over both caps and counts it as an oversized archive.
func readStartForm(w http.ResponseWriter, r *http.Request) (startForm, error) {
	var f startForm
	r.Body = http.MaxBytesReader(w, r.Body, maxExtensionBytes+maxBrowserRequest+formOverhead)
	mr, err := r.MultipartReader()
	if err != nil {
		return f, nil //nolint:nilerr // parse answers 422 for the missing request field
	}
	for {
		p, err := mr.NextPart()
		switch {
		case err == io.EOF:
			return f, nil
		case err == nil:
			switch p.FormName() {
			case "request":
				f.request, f.requestTooLarge, err = readField(p, maxBrowserRequest)
			case "extension_archive":
				f.archive, f.archiveTooLarge, err = readField(p, maxExtensionBytes)
			}
		}
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			f.archive, f.archiveTooLarge = nil, true
			return f, nil
		}
		if err != nil {
			return f, detailError(http.StatusBadRequest, badMultipart)
		}
	}
}

func readField(p *multipart.Part, limit int64) ([]byte, bool, error) {
	data, err := io.ReadAll(io.LimitReader(p, limit+1))
	if err != nil {
		return nil, false, err
	}
	if int64(len(data)) > limit {
		return nil, true, nil
	}
	return data, false, nil
}

// parse validates the request as BrowserStartRequest does; every failure is today's one 422.
func (f startForm) parse() (api.BrowserStartRequest, error) {
	if f.request == nil && !f.requestTooLarge {
		return api.BrowserStartRequest{}, invalid("missing", "Field required", "body", "request")
	}
	var in struct {
		MemoryBytes     *int64   `json:"memory_bytes"`
		Cpus            *float64 `json:"cpus"`
		ExtensionSHA256 *string  `json:"extension_sha256"`
	}
	if f.requestTooLarge || json.Unmarshal(f.request, &in) != nil || in.MemoryBytes == nil || in.Cpus == nil ||
		in.ExtensionSHA256 == nil || *in.MemoryBytes < minBrowserMemory || !(*in.Cpus >= minBrowserCpus) ||
		!digestPattern.MatchString(*in.ExtensionSHA256) {
		return api.BrowserStartRequest{}, detailError(http.StatusUnprocessableEntity, "request is invalid")
	}
	return api.BrowserStartRequest{MemoryBytes: *in.MemoryBytes, Cpus: *in.Cpus, ExtensionSHA256: *in.ExtensionSHA256}, nil
}
