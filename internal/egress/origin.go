package egress

import (
	"net/http"
	"strings"
)

func originOf(scheme, host, port string) string {
	host = strings.ToLower(host)
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if port == "" || (scheme == "http" && port == "80") || (scheme == "https" && port == "443") {
		return scheme + "://" + host
	}
	return scheme + "://" + host + ":" + port
}

func fromAnotherOrigin(h http.Header, scheme, host, port string, browser bool) bool {
	if site := h.Values("Sec-Fetch-Site"); len(site) == 0 {
		if browser {
			return true
		}
	} else {
		switch strings.ToLower(strings.TrimSpace(strings.Join(site, ", "))) {
		case "same-origin", "none":
		default:
			return true
		}
	}
	origin := h.Values("Origin")
	return len(origin) > 0 &&
		strings.ToLower(strings.TrimSpace(strings.Join(origin, ", "))) != originOf(scheme, host, port)
}
