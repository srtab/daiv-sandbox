// Command echo-upstream is the local HTTPS upstream the e2e tests and benchmarks reach through egress.
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"log"
	"math/rand/v2"
	"net/http"
	"net/http/cgi"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

const blobSize = 200 << 20

type echoReply struct {
	Method              string            `json:"method"`
	Host                string            `json:"host"`
	Path                string            `json:"path"`
	Query               string            `json:"query"`
	Headers             map[string]string `json:"headers"`
	AuthorizationSHA256 *string           `json:"authorization_sha256"`
}

type wsReply struct {
	AuthorizationSHA256 *string `json:"authorization_sha256"`
	Origin              string  `json:"origin"`
	SecFetchSite        string  `json:"sec_fetch_site"`
	Echo                string  `json:"echo"`
}

func main() {
	addr := flag.String("addr", ":443", "listen address")
	httpAddr := flag.String("http-addr", ":80", "plain HTTP listen address, empty for none")
	cert := flag.String("cert", "/run/secrets/daiv-sandbox/upstream.crt", "TLS certificate")
	key := flag.String("key", "/run/secrets/daiv-sandbox/upstream.key", "TLS key")
	gitRoot := flag.String("git-root", "/srv/git", "directory holding the bare repositories served under /git/")
	git := flag.String("git", "git", "git binary")
	flag.Parse()

	h := newHandler(*gitRoot, *git)
	if *httpAddr != "" {
		plain := &http.Server{Addr: *httpAddr, Handler: h, ReadHeaderTimeout: 30 * time.Second}
		go func() { log.Fatal(plain.ListenAndServe()) }()
	}
	srv := &http.Server{Addr: *addr, Handler: h, ReadHeaderTimeout: 30 * time.Second}
	log.Printf("echo-upstream listening on %s (TLS) and %q (plain HTTP)", *addr, *httpAddr)
	log.Fatal(srv.ListenAndServeTLS(*cert, *key))
}

func newHandler(gitRoot, git string) http.Handler {
	if path, err := exec.LookPath(git); err == nil {
		git = path
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/echo", echo)
	mux.HandleFunc("GET /ws", ws)
	mux.HandleFunc("GET /blob/200m", blob)
	mux.Handle("/git/", &cgi.Handler{
		Path: git,
		Args: []string{"http-backend"},
		Root: "/git",
		Env:  []string{"GIT_PROJECT_ROOT=" + gitRoot, "GIT_HTTP_EXPORT_ALL=1"},
	})
	return mux
}

func authorizationSHA256(h http.Header) *string {
	values, ok := h["Authorization"]
	if !ok {
		return nil
	}
	sum := sha256.Sum256([]byte(strings.Join(values, ", ")))
	digest := hex.EncodeToString(sum[:])
	return &digest
}

func echo(w http.ResponseWriter, r *http.Request) {
	reply := echoReply{
		Method: r.Method, Host: r.Host, Path: r.URL.Path, Query: r.URL.RawQuery, Headers: map[string]string{},
		AuthorizationSHA256: authorizationSHA256(r.Header),
	}
	for name, values := range r.Header {
		if name != "Authorization" {
			reply.Headers[name] = strings.Join(values, ", ")
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	if err := json.NewEncoder(w).Encode(reply); err != nil {
		log.Printf("echo: %v", err)
	}
}

func ws(w http.ResponseWriter, r *http.Request) {
	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		log.Printf("ws: %v", err)
		return
	}
	defer c.CloseNow()
	reply := wsReply{
		AuthorizationSHA256: authorizationSHA256(r.Header),
		Origin:              r.Header.Get("Origin"),
		SecFetchSite:        r.Header.Get("Sec-Fetch-Site"),
	}
	for {
		_, msg, err := c.Read(r.Context())
		if err != nil {
			return
		}
		reply.Echo = string(msg)
		if err := wsjson.Write(r.Context(), c, reply); err != nil {
			return
		}
	}
}

func blob(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.Itoa(blobSize))
	src := rand.NewChaCha8([32]byte{})
	buf := make([]byte, 64<<10)
	for sent := 0; sent < blobSize; sent += len(buf) {
		_, _ = src.Read(buf)
		if _, err := w.Write(buf); err != nil {
			return
		}
	}
}
