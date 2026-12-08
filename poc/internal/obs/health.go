package obs

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"time"
)

const (
	drainPath = "/-/node/drain"
	nodePath  = "/-/node/"
)

// LocalURL builds a loopback URL for a listen address such as ":8000" or "0.0.0.0:8000".
func LocalURL(listen, path string) string {
	_, port, err := net.SplitHostPort(listen)
	if err != nil {
		port = listen
	}
	return "http://" + net.JoinHostPort("127.0.0.1", port) + path
}

// HealthcheckHTTP returns the process exit code: 0 on a 200 within timeout, else 1.
func HealthcheckHTTP(url string, timeout time.Duration) int {
	if status, err := request(http.MethodGet, url, "", timeout); err != nil || status != http.StatusOK {
		return 1
	}
	return 0
}

// HealthcheckUnix returns 0 when the socket accepts a connection within timeout, else 1.
func HealthcheckUnix(socket string, timeout time.Duration) int {
	conn, err := net.DialTimeout("unix", socket, timeout)
	if err != nil {
		return 1
	}
	conn.Close()
	return 0
}

// SetDrain sets (POST) or clears (DELETE) the node's drain flag at baseURL and returns the process exit code.
// Failures go to stderr as a status or a fixed message, never with the key.
func SetDrain(baseURL, key string, on bool, timeout time.Duration) int {
	method := http.MethodDelete
	if on {
		method = http.MethodPost
	}
	status, err := request(method, baseURL+drainPath, key, timeout)
	switch {
	case err != nil:
		fmt.Fprintln(os.Stderr, "drain request failed")
		return 1
	case status != http.StatusNoContent:
		fmt.Fprintf(os.Stderr, "drain request failed: HTTP %d\n", status)
		return 1
	}
	return 0
}

// NodeStatus prints the node's drain flag and running sessions from baseURL to out and returns the process exit code.
func NodeStatus(baseURL string, out io.Writer, timeout time.Duration) int {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+nodePath, nil)
	if err != nil {
		fmt.Fprintln(os.Stderr, "status request failed")
		return 1
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		fmt.Fprintln(os.Stderr, "status request failed")
		return 1
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintf(os.Stderr, "status request failed: HTTP %d\n", resp.StatusCode)
		return 1
	}
	var s struct {
		Draining *bool `json:"draining"`
		Sessions *int  `json:"sessions"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&s); err != nil || s.Draining == nil || s.Sessions == nil {
		fmt.Fprintln(os.Stderr, "status response unreadable")
		return 1
	}
	fmt.Fprintf(out, "draining=%t sessions=%d\n", *s.Draining, *s.Sessions)
	return 0
}

func request(method, url, key string, timeout time.Duration) (int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, url, nil)
	if err != nil {
		return 0, err
	}
	if key != "" {
		req.Header.Set("X-API-Key", key)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err
	}
	resp.Body.Close()
	return resp.StatusCode, nil
}
