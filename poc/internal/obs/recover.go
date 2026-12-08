package obs

import (
	"fmt"
	"log/slog"
	"net/http"
	"runtime/debug"
)

func logPanic(name string, v any, extra ...any) {
	args := append([]any{"name", name, "panic", fmt.Sprint(v), "stack", string(debug.Stack())}, extra...)
	slog.Error("goroutine panicked", args...)
}

// Go runs fn in a goroutine that survives a panic in fn.
func Go(name string, fn func()) {
	go func() {
		defer func() {
			if v := recover(); v != nil {
				logPanic(name, v)
			}
		}()
		fn()
	}()
}

func Safe(name string, fn func() error) (err error) {
	defer func() {
		if v := recover(); v != nil {
			logPanic(name, v)
			err = fmt.Errorf("panic in %s: %v", name, v)
		}
	}()
	return fn()
}

func Recover(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sw := &statusWriter{ResponseWriter: w}
		defer func() {
			v := recover()
			if v == nil {
				return
			}
			if v == http.ErrAbortHandler {
				panic(v)
			}
			logPanic("http", v, "method", r.Method, "path", r.URL.Path)
			if !sw.wrote {
				http.Error(sw, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			}
		}()
		next.ServeHTTP(sw, r)
	})
}
