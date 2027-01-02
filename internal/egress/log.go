package egress

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"github.com/srtab/daiv-sandbox/internal/obs"
)

const (
	maxLoggedValue = 256
	maxLoggedError = 1 << 10
	maxLogLines    = 30
	logWindow      = time.Minute

	// Must match net/http's text (persistConn.readLoopPeekFailLocked): the line has no level or type to filter on.
	unsolicitedPrefix = "Unsolicited response received on idle HTTP channel"
)

type logKey struct{ session, msg string }

type logLimit struct {
	mu    sync.Mutex
	lines map[logKey]int
}

func newLogLimit() *logLimit { return &logLimit{lines: map[logKey]int{}} }

func (l *logLimit) log(level slog.Level, session, msg string, args ...any) {
	ctx := context.Background()
	if !slog.Default().Enabled(ctx, level) {
		return
	}
	key := logKey{session, msg}
	l.mu.Lock()
	l.lines[key]++
	n := l.lines[key]
	l.mu.Unlock()
	if n == 1 {
		time.AfterFunc(logWindow, func() { obs.Go("end egress log window", func() { l.endWindow(level, key) }) })
	}
	if n <= maxLogLines {
		slog.Log(ctx, level, msg, append([]any{obs.SessionKey, session}, args...)...)
	}
}

func (l *logLimit) endWindow(level slog.Level, key logKey) {
	l.mu.Lock()
	dropped := l.lines[key] - maxLogLines
	delete(l.lines, key)
	l.mu.Unlock()
	if dropped > 0 {
		slog.Log(context.Background(), level, "egress log lines dropped", obs.SessionKey, key.session, "message", key.msg, "dropped", dropped)
	}
}

func clip(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	return fmt.Sprintf("%s... (%d bytes)", s[:limit], len(s))
}

func requestLabel(method, host string) string {
	return clip(method, maxLoggedValue) + " " + strconv.Quote(clip(host, maxLoggedValue))
}

func clipError(err error) string { return clip(err.Error(), maxLoggedError) }

type unsolicitedFilter struct{ w io.Writer }

// DropUnsolicited filters out the line net/http's transport logs, past any session's limit, when an upstream sends
// bytes that belong to no response.
func DropUnsolicited(w io.Writer) io.Writer { return unsolicitedFilter{w} }

func (f unsolicitedFilter) Write(p []byte) (int, error) {
	if bytes.HasPrefix(p, []byte(unsolicitedPrefix)) {
		return len(p), nil
	}
	return f.w.Write(p)
}
