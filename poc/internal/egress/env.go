package egress

import (
	"fmt"

	"github.com/srtab/daiv-sandbox/poc/internal/wire"
)

const loopbackHosts = "localhost,127.0.0.1,::1"

var proxyURL = fmt.Sprintf("http://127.0.0.1:%d", wire.EgressPort)

// ExecEnv mirrors exec_proxy_env in daiv_sandbox/egress/manager.py.
func ExecEnv(caBundle string) map[string]string {
	return map[string]string{
		"HTTP_PROXY":          proxyURL,
		"HTTPS_PROXY":         proxyURL,
		"http_proxy":          proxyURL,
		"https_proxy":         proxyURL,
		"ALL_PROXY":           proxyURL,
		"NO_PROXY":            loopbackHosts,
		"no_proxy":            loopbackHosts,
		"NODE_EXTRA_CA_CERTS": caBundle,
		"GIT_SSL_CAINFO":      caBundle,
		"REQUESTS_CA_BUNDLE":  caBundle,
		"CURL_CA_BUNDLE":      caBundle,
		"SSL_CERT_FILE":       caBundle,
		"PIP_CERT":            caBundle,
	}
}
