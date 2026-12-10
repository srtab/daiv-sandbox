package node

import (
	"bytes"
	"encoding/json"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/srtab/daiv-sandbox/poc/internal/agent"
	"github.com/srtab/daiv-sandbox/poc/internal/api"
)

func TestAppendJSONStringMatchesEncodingJSON(t *testing.T) {
	every := make([]byte, 256)
	for i := range every {
		every[i] = byte(i)
	}
	inputs := []string{
		"", "plain", string(every),
		"\"\\<>&\b\f\n\r\t\x00\x1f\x7f",
		"caf\u00e9 \u2028 \u2029 \U0001f600 \u201cq\u201d",
		"\xff\xfe bad \xc3 \xe2\x80 \xed\xa0\x80 end\xe2",
		strings.Repeat("x", 100_000),
	}
	rnd := rand.New(rand.NewPCG(1, 2))
	for range 500 {
		b := make([]byte, rnd.IntN(80))
		for i := range b {
			b[i] = byte(rnd.IntN(256))
		}
		inputs = append(inputs, string(b))
	}
	for _, in := range inputs {
		want, err := json.Marshal(in)
		if err != nil {
			t.Fatal(err)
		}
		if got := appendJSONString([]byte("prefix"), []byte(in)); !bytes.Equal(got, append([]byte("prefix"), want...)) {
			want = append([]byte("prefix"), want...)
			i := 0
			for i < min(len(got), len(want)) && got[i] == want[i] {
				i++
			}
			t.Fatalf("%q: differs at %d: got %q, want %q", clip(in), i, clip(string(got[i:])), clip(string(want[i:])))
		}
	}
}

func TestWriteFsReadMatchesWriteJSON(t *testing.T) {
	utf8Enc, b64Enc := "utf-8", "base64"
	total, end := 3, 2
	cases := []struct {
		name string
		resp api.FsReadResponse
		body []byte
	}{
		{"text", api.FsReadResponse{Encoding: &utf8Enc, TotalLines: &total, EndLine: &end}, []byte("say \"hi\" <b> & \\ \x00\n\u2028")},
		{"truncated text", api.FsReadResponse{Encoding: &utf8Enc, TotalLines: &total, EndLine: &end, Truncated: true}, []byte(strings.Repeat("x", 512_000))},
		{"text over the read limit", api.FsReadResponse{Encoding: &utf8Enc}, []byte(strings.Repeat("y", agent.ReadMaxBytes+1))},
		{"binary", api.FsReadResponse{Encoding: &b64Enc}, []byte{0xff, 0x00, 0xfe, '<'}},
		{"empty binary", api.FsReadResponse{Encoding: &b64Enc}, nil},
		{"error", api.FsReadResponse{Error: &api.FsError{Code: api.FsNotFound, Message: "No such file: <x>"}}, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			want := httptest.NewRecorder()
			writeJSON(want, http.StatusOK, withContent(c.resp, c.body))
			got := httptest.NewRecorder()
			writeFsRead(got, c.resp, c.body)
			if got.Code != want.Code || !bytes.Equal(got.Body.Bytes(), want.Body.Bytes()) {
				t.Fatalf("got %d %s, want %d %s", got.Code, clip(got.Body.String()), want.Code, clip(want.Body.String()))
			}
			if g, w := got.Header().Get("Content-Type"), want.Header().Get("Content-Type"); g != w {
				t.Fatalf("Content-Type %q, want %q", g, w)
			}
		})
	}
}

func clip(s string) string {
	if len(s) > 200 {
		return s[:200] + "..."
	}
	return s
}
