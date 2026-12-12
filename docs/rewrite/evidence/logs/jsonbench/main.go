package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

type readResp struct {
	Content    *string `json:"content"`
	Encoding   *string `json:"encoding"`
	TotalLines *int    `json:"total_lines"`
	EndLine    *int    `json:"end_line"`
	Truncated  bool    `json:"truncated"`
}

type okResponse struct {
	OK     bool `json:"ok"`
	Result any  `json:"result,omitempty"`
}

type response struct {
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result,omitempty"`
}

type writeReq struct {
	Path    string `json:"path"`
	Content []byte `json:"content"`
	Mode    int    `json:"mode"`
}

func ms(r testing.BenchmarkResult) string { return fmt.Sprintf("%.2f ms", float64(r.NsPerOp())/1e6) }

func main() {
	for _, size := range []int{1024, 65536, 512000} {
		s := strings.Repeat("x", size)
		enc, one := "utf-8", 1
		rr := readResp{Content: &s, Encoding: &enc, TotalLines: &one, EndLine: &one}
		frame, _ := json.Marshal(okResponse{OK: true, Result: rr})
		agentMarshal := testing.Benchmark(func(b *testing.B) {
			for b.Loop() {
				_, _ = json.Marshal(okResponse{OK: true, Result: rr})
			}
		})
		nodeEnvelope := testing.Benchmark(func(b *testing.B) {
			for b.Loop() {
				var r response
				_ = json.Unmarshal(frame, &r)
			}
		})
		var env response
		_ = json.Unmarshal(frame, &env)
		nodeResult := testing.Benchmark(func(b *testing.B) {
			for b.Loop() {
				var out readResp
				_ = json.Unmarshal(env.Result, &out)
			}
		})
		nodeWrite := testing.Benchmark(func(b *testing.B) {
			for b.Loop() {
				var buf bytes.Buffer
				e := json.NewEncoder(&buf)
				e.SetEscapeHTML(false)
				_ = e.Encode(rr)
			}
		})
		body, _ := json.Marshal(map[string]any{"path": "/workspace/tmp/w.bin", "content": base64.StdEncoding.EncodeToString([]byte(s)), "mode": 420})
		decodeBody := testing.Benchmark(func(b *testing.B) {
			for b.Loop() {
				var fields map[string]json.RawMessage
				_ = json.Unmarshal(body, &fields)
				var req writeReq
				_ = json.Unmarshal(body, &req)
			}
		})
		decodeOnce := testing.Benchmark(func(b *testing.B) {
			for b.Loop() {
				var req writeReq
				_ = json.Unmarshal(body, &req)
			}
		})
		fmt.Printf("size=%d read: agent marshal %s, node envelope unmarshal %s, node result unmarshal %s, node re-encode %s | write: decodeBody (map+struct) %s, struct only %s\n",
			size, ms(agentMarshal), ms(nodeEnvelope), ms(nodeResult), ms(nodeWrite), ms(decodeBody), ms(decodeOnce))
	}
}
