package obs

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"time"
)

const drainPath = "/-/node/drain"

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
