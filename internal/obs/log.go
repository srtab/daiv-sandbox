package obs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/getsentry/sentry-go"
)

// Version is set at build time with -ldflags -X.
var Version = "poc-dev"

const (
	SessionKey       = "session"
	traceKey         = "trace"
	localEnvironment = "local"
	flushTimeout     = 2 * time.Second
)

type Options struct {
	Service          string
	Level            slog.Level
	SentryDSN        string
	Environment      string
	TracesSampleRate float64
	SendDefaultPII   bool
	Writer           io.Writer
	Transport        sentry.Transport
}

func ParseLevel(s string) (slog.Level, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "info":
		return slog.LevelInfo, nil
	case "debug":
		return slog.LevelDebug, nil
	case "warning", "warn":
		return slog.LevelWarn, nil
	case "error", "critical":
		return slog.LevelError, nil
	}
	return 0, fmt.Errorf("unknown log level %q: want debug, info, warning or error", s)
}

// Setup installs the default slog logger (which also routes the stdlib log package)
// and, when configured, Sentry. The returned flush drains pending Sentry events.
func Setup(o Options) (func(), error) {
	w := o.Writer
	if w == nil {
		w = os.Stderr
	}
	var h slog.Handler = slog.NewTextHandler(w, &slog.HandlerOptions{Level: o.Level}).
		WithAttrs([]slog.Attr{slog.String("service", o.Service)})

	sentry.CurrentHub().BindClient(nil)
	flush := func() {}
	if o.SentryDSN != "" && o.Environment != localEnvironment {
		err := sentry.Init(sentry.ClientOptions{
			Dsn:              o.SentryDSN,
			Environment:      o.Environment,
			Release:          Version,
			TracesSampleRate: o.TracesSampleRate,
			SendDefaultPII:   o.SendDefaultPII,
			Transport:        o.Transport,
		})
		if err != nil {
			return nil, fmt.Errorf("init sentry: %w", err)
		}
		h = &sentryHandler{Handler: h}
		flush = func() { sentry.Flush(flushTimeout) }
	}
	slog.SetDefault(slog.New(h))
	return flush, nil
}

type sentryHandler struct {
	slog.Handler
	attrs  []slog.Attr
	groups []string
}

func (h *sentryHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	c := *h
	c.Handler = h.Handler.WithAttrs(attrs)
	c.attrs = append(append([]slog.Attr(nil), h.attrs...), qualify(h.groups, attrs)...)
	return &c
}

func (h *sentryHandler) WithGroup(name string) slog.Handler {
	c := *h
	c.Handler = h.Handler.WithGroup(name)
	c.groups = append(append([]string(nil), h.groups...), name)
	return &c
}

func (h *sentryHandler) Handle(ctx context.Context, r slog.Record) error {
	if r.Level >= slog.LevelError {
		h.capture(r)
	}
	return h.Handler.Handle(ctx, r)
}

func (h *sentryHandler) capture(r slog.Record) {
	fields := map[string]interface{}{}
	var session string
	var stack *sentry.Stacktrace
	var rootErr string
	var collect func(prefix string, a slog.Attr)
	collect = func(prefix string, a slog.Attr) {
		v := a.Value.Resolve()
		key := prefix + a.Key
		if v.Kind() == slog.KindGroup {
			for _, g := range v.Group() {
				collect(key+".", g)
			}
			return
		}
		if sv, ok := v.Any().(stackValue); ok {
			stack = sv.st
			return
		}
		if err, ok := v.Any().(error); ok && rootErr == "" {
			rootErr = rootType(err)
		}
		fields[key] = plainValue(v)
		if key == SessionKey {
			session = v.String()
		}
	}
	for _, a := range h.attrs {
		collect("", a)
	}
	r.Attrs(func(a slog.Attr) bool {
		for _, q := range qualify(h.groups, []slog.Attr{a}) {
			collect("", q)
		}
		return true
	})
	hub := sentry.CurrentHub().Clone()
	hub.WithScope(func(scope *sentry.Scope) {
		if session != "" {
			scope.SetTag(SessionKey, session)
		}
		scope.SetContext("log", fields)
		event := &sentry.Event{Level: sentry.LevelError, Message: r.Message}
		if stack != nil {
			event.Exception = []sentry.Exception{{
				Type: fmt.Sprint(fields["name"]), Value: fmt.Sprint(fields["panic"]), Stacktrace: stack,
			}}
		} else {
			event.Fingerprint = []string{"{{ default }}", callerOf(r.PC)}
			if rootErr != "" {
				event.Fingerprint = append(event.Fingerprint, rootErr)
			}
		}
		hub.CaptureEvent(event)
	})
}

// stackValue carries a panic's stacktrace to the Sentry handler; its text form is the innermost frame.
type stackValue struct{ st *sentry.Stacktrace }

func (s stackValue) String() string {
	if s.st == nil || len(s.st.Frames) == 0 {
		return ""
	}
	f := s.st.Frames[len(s.st.Frames)-1]
	return fmt.Sprintf("%s %s:%d", f.Function, f.Filename, f.Lineno)
}

func callerOf(pc uintptr) string {
	if pc == 0 {
		return "unknown"
	}
	f, _ := runtime.CallersFrames([]uintptr{pc}).Next()
	return f.Function
}

func rootType(err error) (name string) {
	defer func() {
		if recover() != nil {
			name = fmt.Sprintf("%T", err)
		}
	}()
	for {
		next := errors.Unwrap(err)
		if next == nil {
			return fmt.Sprintf("%T", err)
		}
		err = next
	}
}

func plainValue(v slog.Value) (out any) {
	defer func() {
		if recover() != nil {
			out = fmt.Sprintf("%v", v.Any())
		}
	}()
	switch x := v.Any().(type) {
	case error:
		return x.Error()
	case fmt.Stringer:
		return x.String()
	default:
		return x
	}
}

func qualify(groups []string, attrs []slog.Attr) []slog.Attr {
	if len(groups) == 0 {
		return attrs
	}
	prefix := strings.Join(groups, ".") + "."
	out := make([]slog.Attr, len(attrs))
	for i, a := range attrs {
		a.Key = prefix + a.Key
		out[i] = a
	}
	return out
}
