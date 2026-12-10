package api

import (
	"net/http"
	"net/url"
	"strings"
)

// RedirectTo answers 307 with a Location relative to the request path, so it still lands behind a path-prefix proxy.
func RedirectTo(w http.ResponseWriter, r *http.Request, target string) {
	dir, up := r.URL.Path[:strings.LastIndex(r.URL.Path, "/")+1], ""
	for !strings.HasPrefix(target, dir) {
		dir, up = dir[:strings.LastIndex(strings.TrimSuffix(dir, "/"), "/")+1], up+"../"
	}
	loc := url.URL{Path: up + target[len(dir):], RawQuery: r.URL.RawQuery}
	w.Header().Set("Location", loc.String())
	w.WriteHeader(http.StatusTemporaryRedirect)
}
