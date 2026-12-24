package egress

import (
	"fmt"

	"github.com/srtab/daiv-sandbox/internal/wire"
)

const LoopbackHosts = "localhost,127.0.0.1,::1"

var proxyURL = fmt.Sprintf("http://127.0.0.1:%d", wire.EgressPort)

// ExecEnv mirrors exec_proxy_env in daiv_sandbox/egress/manager.py.
func ExecEnv(caBundle string) map[string]string {
	env := ProxyEnv()
	for _, name := range []string{
		"NODE_EXTRA_CA_CERTS", "GIT_SSL_CAINFO", "REQUESTS_CA_BUNDLE", "CURL_CA_BUNDLE", "SSL_CERT_FILE", "PIP_CERT",
	} {
		env[name] = caBundle
	}
	return env
}

func ProxyEnv() map[string]string {
	return map[string]string{
		"HTTP_PROXY":  proxyURL,
		"HTTPS_PROXY": proxyURL,
		"http_proxy":  proxyURL,
		"https_proxy": proxyURL,
		"ALL_PROXY":   proxyURL,
		"NO_PROXY":    LoopbackHosts,
		"no_proxy":    LoopbackHosts,
	}
}
