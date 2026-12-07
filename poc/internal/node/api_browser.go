package node

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"regexp"

	"github.com/srtab/daiv-sandbox/poc/internal/api"
	"github.com/srtab/daiv-sandbox/poc/internal/driver"
)

const (
	maxBrowserRequest = 64 << 10
	minBrowserMemory  = 256 << 20
	minBrowserCpus    = 0.25
	formOverhead      = 1 << 20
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

// browserFault maps a browser failure to today's answers; session errors keep their own.
func browserFault(r *http.Request, err error, failed string) error {
	var he *httpError
	var fault sessionFault
	switch {
	case errors.As(err, &he), errors.As(err, &fault), errors.Is(err, ErrBusy), errors.Is(err, ErrSessionNotFound),
		r.Context().Err() != nil:
		return err
	case errors.Is(err, driver.ErrUnavailable), errors.Is(err, context.DeadlineExceeded):
		log.Printf("node: %s %s: %v", r.Method, r.URL.Path, err)
		return detailError(http.StatusServiceUnavailable, "browser unavailable")
	}
	log.Printf("node: %s %s: %v", r.Method, r.URL.Path, err)
	return detailError(http.StatusInternalServerError, failed)
}

// readStartForm ends at a body over both caps and counts it as an oversized archive.
func readStartForm(w http.ResponseWriter, r *http.Request) (startForm, error) {
	var f startForm
	r.Body = http.MaxBytesReader(w, r.Body, maxExtensionBytes+maxBrowserRequest+formOverhead)
	mr, err := r.MultipartReader()
	if err != nil {
		return f, nil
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
