package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/srtab/daiv-sandbox/internal/api"
	"github.com/srtab/daiv-sandbox/internal/wire"
)

const (
	readLimit   = 2000
	defaultMode = 0o644
	maxMode     = 0o7777
)

func (h *handler) fsRoutes() map[string]http.HandlerFunc {
	return map[string]http.HandlerFunc{
		"ls": fsHandler(h, wire.OpFsLs, api.FsLsRequest{}, []string{"path"},
			func(err error, r *api.FsLsResponse) error {
				return listingTooLarge(err, &r.Error, "List a subdirectory")
			},
			func(r *api.FsLsResponse) { r.Entries = nonNil(r.Entries) }),
		"read": h.fsRead,
		"grep": fsHandler(h, wire.OpFsGrep, api.FsGrepRequest{}, []string{"pattern", "path"}, nil,
			func(r *api.FsGrepResponse) { r.Matches = nonNil(r.Matches) }),
		"glob": fsHandler(h, wire.OpFsGlob, api.FsGlobRequest{}, []string{"pattern", "path"},
			func(err error, r *api.FsGlobResponse) error {
				return listingTooLarge(err, &r.Error, "Use a narrower pattern or path")
			},
			func(r *api.FsGlobResponse) { r.Matches = nonNil(r.Matches) }),
		"edit": fsHandler(h, wire.OpFsEdit, api.FsEditRequest{}, []string{"path", "old", "new"}, editTooLarge, nil),
		"delete": fsHandler[api.FsDeleteRequest, api.FsDeleteResponse](h, wire.OpFsDelete, api.FsDeleteRequest{},
			[]string{"path"}, nil, nil),
		"write": h.fsWrite,
	}
}

// Per-op fs outcomes stay in the 200 body, as today.
func fsHandler[Req, Resp any](h *handler, op wire.Op, defaults Req, required []string, onError func(error, *Resp) error, normalize func(*Resp)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		req := defaults
		if err := decodeBody(w, r, &req, required...); err != nil {
			h.fail(w, r, "", "", err)
			return
		}
		h.session(w, r, true, workspaceNotFound, func(ctx context.Context, id string) error {
			var resp Resp
			err := h.m.Call(ctx, id, op, req, &resp)
			if err != nil && onError != nil {
				err = onError(err, &resp)
			}
			if err != nil {
				return err
			}
			if normalize != nil {
				normalize(&resp)
			}
			writeJSON(w, http.StatusOK, resp)
			return nil
		})
	}
}

func checkRead(r api.FsReadRequest) error {
	if r.Offset < 0 {
		return atLeast("offset", 0)
	}
	if r.Limit < 1 {
		return atLeast("limit", 1)
	}
	return nil
}

func (h *handler) fsRead(w http.ResponseWriter, r *http.Request) {
	req := api.FsReadRequest{Limit: readLimit}
	err := decodeBody(w, r, &req, "path")
	if err == nil {
		err = checkRead(req)
	}
	if err != nil {
		h.fail(w, r, "", "", err)
		return
	}
	h.session(w, r, true, workspaceNotFound, func(ctx context.Context, id string) error {
		resp, body, err := h.m.ReadFile(ctx, id, req)
		if err != nil {
			return err
		}
		writeFsRead(w, resp, body)
		return nil
	})
}

func listingTooLarge(err error, field **api.FsError, advice string) error {
	if remoteCode(err) != wire.CodeTooLarge {
		return err
	}
	*field = &api.FsError{Code: api.FsTooLarge, Message: fmt.Sprintf(
		"the result has too many entries to return (over %d MiB). %s, or count and filter the entries with a command.",
		wire.MaxMsgBytes>>20, advice)}
	return nil
}

func editTooLarge(err error, resp *api.FsEditResponse) error {
	if !errors.Is(err, wire.ErrTooLarge) {
		return err
	}
	resp.Error = &api.FsError{Code: api.FsTooLarge, Message: fmt.Sprintf(
		"old_string and new_string together are over the %d MiB limit of one edit. "+
			"Make several smaller edits, or change the file with a command.", wire.MaxMsgBytes>>20)}
	return nil
}

type fsWriteBody struct {
	Path    *string `json:"path"`
	Content *[]byte `json:"content"`
	Mode    *int    `json:"mode"`
}

func decodeFsWrite(w http.ResponseWriter, r *http.Request) (fsWriteBody, error) {
	var b fsWriteBody
	data, err := readJSONBody(w, r)
	if err != nil {
		return b, err
	}
	err = json.Unmarshal(data, &b)
	var syntax *json.SyntaxError
	var te *json.UnmarshalTypeError
	switch {
	case errors.As(err, &syntax), errors.As(err, &te) && te.Field == "":
		return b, invalid("json_invalid", "JSON decode error", "body")
	case b.Path == nil:
		return b, invalid("missing", "Field required", "body", "path")
	case errors.As(err, &te):
		return b, typeError(err)
	case err != nil:
		return b, invalid("value_error", err.Error(), "body", "content")
	case b.Content == nil:
		return b, invalid("missing", "Field required", "body", "content")
	}
	return b, nil
}

func (h *handler) fsWrite(w http.ResponseWriter, r *http.Request) {
	body, err := decodeFsWrite(w, r)
	mode := defaultMode
	if err == nil && body.Mode != nil {
		mode = *body.Mode
	}
	switch {
	case err != nil:
	case mode < 0:
		err = atLeast("mode", 0)
	case mode > maxMode:
		err = invalid("less_than_equal", "Input should be less than or equal to 4095", "body", "mode")
	}
	if err != nil {
		h.fail(w, r, "", "", err)
		return
	}
	h.session(w, r, true, workspaceNotFound, func(ctx context.Context, id string) error {
		var resp api.FsWriteResponse
		args := wire.FsWriteArgs{Path: *body.Path, Mode: mode}
		if err := h.m.CallWithBody(ctx, id, wire.OpFsWrite, args, bytes.NewReader(*body.Content), &resp); err != nil {
			return err
		}
		writeJSON(w, http.StatusOK, resp)
		return nil
	})
}

func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}
