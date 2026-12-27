package node

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"unicode/utf8"

	"github.com/srtab/daiv-sandbox/internal/agent"
	"github.com/srtab/daiv-sandbox/internal/api"
	"github.com/srtab/daiv-sandbox/internal/wire"
)

// withContent sets resp's content from the body of an agent read: the page's text, or a binary file's bytes.
func withContent(resp api.FsReadResponse, body []byte) api.FsReadResponse {
	if resp.Encoding == nil {
		return resp
	}
	content := string(body)
	if *resp.Encoding == "base64" {
		content = base64.StdEncoding.EncodeToString(body)
	}
	resp.Content = &content
	return resp
}

const nullContent = `{"content":null`

// writeFsRead writes exactly what writeJSON writes for withContent(resp, body), without building the content string.
func writeFsRead(w http.ResponseWriter, resp api.FsReadResponse, body []byte) {
	meta, err := json.Marshal(resp)
	rest, ok := bytes.CutPrefix(meta, []byte(nullContent))
	if resp.Encoding == nil || resp.Content != nil || err != nil || !ok ||
		len(rest) > wire.MaxMsgBytes || len(body) > agent.ReadMaxBytes {
		writeJSON(w, http.StatusOK, withContent(resp, body))
		return
	}
	out := make([]byte, 0, len(`{"content":""`)+base64.StdEncoding.EncodedLen(len(body))+len(rest)+1) //nolint:gocritic // bounded above
	out = append(out, `{"content":`...)
	if *resp.Encoding == "base64" {
		out = append(base64.StdEncoding.AppendEncode(append(out, '"'), body), '"')
	} else {
		out = appendJSONString(out, body)
	}
	out = append(append(out, rest...), '\n')
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(out)
}

// jsonSafe marks the bytes encoding/json copies into a string as they are; it escapes <, > and & for HTML.
var jsonSafe = func() (safe [256]bool) {
	for b := ' '; b < utf8.RuneSelf; b++ {
		safe[b] = b != '"' && b != '\\' && b != '<' && b != '>' && b != '&'
	}
	return safe
}()

// appendJSONString appends s quoted as encoding/json quotes a string, byte for byte.
func appendJSONString(dst, s []byte) []byte {
	const hex = "0123456789abcdef"
	dst = append(dst, '"')
	start := 0
	for i := 0; i < len(s); {
		for i < len(s) && jsonSafe[s[i]] {
			i++
		}
		if i == len(s) {
			break
		}
		if b := s[i]; b < utf8.RuneSelf {
			dst = append(dst, s[start:i]...)
			switch b {
			case '"', '\\':
				dst = append(dst, '\\', b)
			case '\b':
				dst = append(dst, '\\', 'b')
			case '\f':
				dst = append(dst, '\\', 'f')
			case '\n':
				dst = append(dst, '\\', 'n')
			case '\r':
				dst = append(dst, '\\', 'r')
			case '\t':
				dst = append(dst, '\\', 't')
			default:
				dst = append(dst, '\\', 'u', '0', '0', hex[b>>4], hex[b&0xF])
			}
			i++
			start = i
			continue
		}
		r, size := utf8.DecodeRune(s[i:])
		switch {
		case r == utf8.RuneError && size == 1:
			dst = append(append(dst, s[start:i]...), "\ufffd"...)
		case r == '\u2028' || r == '\u2029':
			dst = append(append(dst, s[start:i]...), '\\', 'u', '2', '0', '2', hex[r&0xF])
		default:
			i += size
			continue
		}
		i += size
		start = i
	}
	return append(append(dst, s[start:]...), '"')
}
