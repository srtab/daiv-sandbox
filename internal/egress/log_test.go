package egress

import (
	"bufio"
	"bytes"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/srtab/daiv-sandbox/internal/api"
)

type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *logBuffer) lines(parts ...string) (found []string) {
next:
	for line := range strings.Lines(b.String()) {
		for _, part := range parts {
			if !strings.Contains(line, part) {
				continue next
			}
		}
		found = append(found, line)
	}
	return found
}

func captureLog(t *testing.T, level slog.Level) *logBuffer {
	t.Helper()
	prev, out, flags := slog.Default(), log.Writer(), log.Flags()
	b := &logBuffer{}
	slog.SetDefault(slog.New(slog.NewTextHandler(b, &slog.HandlerOptions{Level: level})))
	t.Cleanup(func() {
		slog.SetDefault(prev)
		log.SetOutput(out)
		log.SetFlags(flags)
	})
	return b
}

func TestDeniedRequestLogsShortLine(t *testing.T) {
	const denied = "192.0.2.1"
	long := strings.Repeat("a", 900<<10)
	quoted := strings.Repeat("\xff", 900<<10)
	path := "/ok"
	withPath := injectConfig("127.0.0.1", "A")
	withPath.Policy.Rules[0].PathPrefix = &path

	for _, tc := range []struct {
		name, request, want string
		cfg                 api.EgressConfigRequest
	}{
		{"CONNECT host", "CONNECT " + long + ":1 HTTP/1.1\r\n\r\n", "invalid-host", injectConfig("127.0.0.1", "A")},
		{"escaped host", "CONNECT " + quoted + ":1 HTTP/1.1\r\n\r\n", "invalid-host", injectConfig("127.0.0.1", "A")},
		{"method", long + " http://" + denied + "/ HTTP/1.1\r\n\r\n", denied, injectConfig("127.0.0.1", "A")},
		{"path", "GET http://127.0.0.1/" + long + " HTTP/1.1\r\n\r\n", "path-not-listed", withPath},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.set("s", tc.cfg)
			logs := captureLog(t, slog.LevelInfo)
			c := e.open("s")
			resp, body := c.roundTrip(t, tc.request)
			wantForbidden(t, resp, body)
			c.Close()
			<-c.served
			blocked := logs.lines(`msg="egress blocked"`, "session=s", tc.want, " bytes)")
			if len(blocked) != 1 || len(logs.String()) > 4<<10 {
				t.Fatalf("%d matching lines in a log of %d bytes: %.4096s", len(blocked), len(logs.String()), logs.String())
			}
			if d := e.dials(); len(d) != 0 {
				t.Fatalf("denied request dialed %v", d)
			}
		})
	}
}

func TestLongHostHeaderLogsShortLine(t *testing.T) {
	e := newEnv(t)
	e.set("s", injectConfig("127.0.0.1", "A"))
	logs := captureLog(t, slog.LevelInfo)
	c := e.open("s")
	if resp, _ := c.roundTrip(t, "CONNECT 127.0.0.1:1 HTTP/1.1\r\n\r\n"); resp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT = %d", resp.StatusCode)
	}
	resp, body := c.roundTrip(t, "GET / HTTP/1.1\r\nHost: "+strings.Repeat("a", 900<<10)+"\r\n\r\n")
	wantForbidden(t, resp, body)
	c.Close()
	<-c.served
	if n := len(logs.lines(`msg="egress blocked"`, `127.0.0.1`, "Host header", " bytes)")); n != 1 || len(logs.String()) > 4<<10 {
		t.Fatalf("%d matching lines in a log of %d bytes", n, len(logs.String()))
	}
	if d := e.dials(); len(d) != 0 {
		t.Fatalf("denied request dialed %v", d)
	}
}

func TestClosedConnectionLogsShortLimitedLines(t *testing.T) {
	e := newEnv(t)
	e.set("s", injectConfig("127.0.0.1", "A"))
	logs := captureLog(t, slog.LevelInfo)
	x := &exchange{p: e.proxy, session: "s", end: func() {}}
	for range maxLogLines + 10 {
		x.track("192.0.2.1", strings.Repeat("a", 900<<10), nil, false)()
	}
	n := len(logs.lines("closing an egress connection", "session=s", " bytes)"))
	if n != maxLogLines || len(logs.String()) > maxLogLines<<10 {
		t.Fatalf("%d matching lines in a log of %d bytes", n, len(logs.String()))
	}
}

func TestLinesLimitedPerSession(t *testing.T) {
	const connect = "CONNECT 192.0.2.1:443 HTTP/1.1\r\n\r\n"
	const get = "GET http://192.0.2.1/ HTTP/1.1\r\n\r\n"
	allow := api.EgressConfigRequest{Policy: api.EgressPolicy{Default: "allow", Intercept: "credentialed"}}
	deny := injectConfig("127.0.0.1", "A")

	for _, tc := range []struct {
		msg, request string
		status       int
		cfg          *api.EgressConfigRequest
	}{
		{"egress blocked", connect, http.StatusForbidden, &deny},
		{"session has no egress policy, failing closed", connect, http.StatusForbidden, nil},
		{"egress dial failed", connect, http.StatusBadGateway, &allow},
		{"egress dial", connect, http.StatusBadGateway, &allow},
		{"egress upstream failed", get, http.StatusBadGateway, &allow},
	} {
		t.Run(tc.msg, func(t *testing.T) {
			e := newEnv(t)
			if tc.cfg != nil {
				e.set("noisy", *tc.cfg)
				e.set("quiet", *tc.cfg)
			}
			logs := captureLog(t, slog.LevelDebug)
			send := func(session string) {
				t.Helper()
				c := e.open(session)
				if resp, _ := c.roundTrip(t, tc.request); resp.StatusCode != tc.status {
					t.Fatalf("status %d, want %d", resp.StatusCode, tc.status)
				}
				c.Close()
				<-c.served
			}
			for range maxLogLines + 10 {
				send("noisy")
			}
			send("quiet")
			msg := `msg="` + tc.msg + `"`
			if n := len(logs.lines(msg, "session=noisy")); n != maxLogLines {
				t.Errorf("noisy session logged %d lines, want %d", n, maxLogLines)
			}
			if n := len(logs.lines(msg, "session=quiet")); n != 1 {
				t.Errorf("quiet session logged %d lines, want 1", n)
			}
		})
	}
}

func TestDroppedLinesAreCounted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logs := captureLog(t, slog.LevelInfo)
		l := newLogLimit()
		for range maxLogLines + 5 {
			l.log(slog.LevelInfo, "noisy", "egress blocked")
		}
		l.log(slog.LevelInfo, "quiet", "egress blocked")
		l.log(slog.LevelDebug, "noisy", "egress dial")
		time.Sleep(logWindow)
		synctest.Wait()
		dropped := logs.lines("egress log lines dropped")
		if len(dropped) != 1 || !strings.Contains(dropped[0], `session=noisy message="egress blocked" dropped=5`) {
			t.Fatalf("dropped lines reported as %q", dropped)
		}
		if len(l.lines) != 0 {
			t.Fatalf("ended windows still held: %v", l.lines)
		}
		l.log(slog.LevelInfo, "noisy", "egress blocked")
		if n := len(logs.lines(`msg="egress blocked"`, "session=noisy")); n != maxLogLines+1 {
			t.Fatalf("%d lines, want logging to resume after the window", n)
		}
	})
}

func replyWith(t *testing.T, response string) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		if _, err := http.ReadRequest(bufio.NewReader(c)); err != nil {
			return
		}
		io.WriteString(c, response)
		io.Copy(io.Discard, c)
	}()
	return ln.Addr().String()
}

func TestUpstreamErrorLogsShortLine(t *testing.T) {
	e := newEnv(t)
	e.set("s", api.EgressConfigRequest{Policy: api.EgressPolicy{Default: "allow", Intercept: "credentialed"}})
	addr := replyWith(t, strings.Repeat("junk", 64<<10)+"\r\n\r\n")
	logs := captureLog(t, slog.LevelInfo)
	c := e.open("s")
	if resp, _ := c.roundTrip(t, "GET http://"+addr+"/ HTTP/1.1\r\n\r\n"); resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status %d, want 502", resp.StatusCode)
	}
	c.Close()
	<-c.served
	if n := len(logs.lines(`msg="egress upstream failed"`, "malformed HTTP response", " bytes)")); n != 1 || len(logs.String()) > 4<<10 {
		t.Fatalf("%d matching lines in a log of %d bytes", n, len(logs.String()))
	}
}

func TestUnsolicitedUpstreamBytesNotLogged(t *testing.T) {
	e := newEnv(t)
	e.set("s", api.EgressConfigRequest{Policy: api.EgressPolicy{Default: "allow", Intercept: "credentialed"}})
	addr := replyWith(t, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok"+strings.Repeat("junk", 512))
	logs := captureLog(t, slog.LevelDebug)
	written := &logBuffer{}
	log.SetOutput(io.MultiWriter(written, DropUnsolicited(log.Writer())))
	c := e.open("s")
	resp, body := c.roundTrip(t, "GET http://"+addr+"/ HTTP/1.1\r\n\r\n")
	if resp.StatusCode != http.StatusOK || body != "ok" {
		t.Fatalf("got %d %q", resp.StatusCode, body)
	}
	for deadline := time.Now().Add(5 * time.Second); len(written.lines("junkjunk")) == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("net/http logged no unsolicited response, so this test proves nothing")
		}
	}
	log.Print("another line")
	if len(logs.lines("junk")) != 0 || len(logs.lines("another line")) != 1 {
		t.Fatalf("log holds %q", logs.String())
	}
}
