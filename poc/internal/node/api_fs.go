package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/srtab/daiv-sandbox/poc/internal/api"
	"github.com/srtab/daiv-sandbox/poc/internal/wire"
)

const (
	readLimit   = 2000
	defaultMode = 0o644
	maxMode     = 0o7777
)

func (h *handler) fsRoutes() map[string]http.HandlerFunc {
	return map[string]http.HandlerFunc{
		"ls": fsHandler(h, wire.OpFsLs, api.FsLsRequest{}, []string{"path"}, nil,
			func(r *api.FsLsResponse) { r.Entries = nonNil(r.Entries) }),
		"read": h.fsRead,
		"grep": fsHandler(h, wire.OpFsGrep, api.FsGrepRequest{}, []string{"pattern", "path"}, nil,
			func(r *api.FsGrepResponse) { r.Matches = nonNil(r.Matches) }),
		"glob": fsHandler(h, wire.OpFsGlob, api.FsGlobRequest{}, []string{"pattern", "path"}, nil,
			func(r *api.FsGlobResponse) { r.Matches = nonNil(r.Matches) }),
		"edit": fsHandler[api.FsEditRequest, api.FsEditResponse](h, wire.OpFsEdit, api.FsEditRequest{},
			[]string{"path", "old", "new"}, nil, nil),
		"delete": fsHandler[api.FsDeleteRequest, api.FsDeleteResponse](h, wire.OpFsDelete, api.FsDeleteRequest{},
			[]string{"path"}, nil, nil),
		"write": h.fsWrite,
	}
}

// Per-op fs outcomes stay in the 200 body, as today.
func fsHandler[Req, Resp any](h *handler, op string, defaults Req, required []string, check func(Req) error, normalize func(*Resp)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		req := defaults
		err := decodeBody(w, r, &req, required...)
		if err == nil && check != nil {
			err = check(req)
		}
		if err != nil {
			h.fail(w, r, "", "", err)
			return
		}
		h.session(w, r, true, workspaceNotFound, func(ctx context.Context, id string) error {
			var resp Resp
			if err := h.m.Call(ctx, id, op, req, &resp); err != nil {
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
		resp, err := h.m.ReadFile(ctx, id, req)
		if err != nil {
			return err
		}
		writeJSON(w, http.StatusOK, resp)
		return nil
	})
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
