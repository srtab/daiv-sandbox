package router

import (
	"net/http/httputil"
	"net/url"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/srtab/daiv-sandbox/internal/api"
)

const (
	testInterval = 5 * time.Second
	testForget   = time.Hour
)

var t0 = time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

func newTestTable(clock *fakeClock) *table {
	return newTable(clock.Now, testInterval, testForget, func(*url.URL) *httputil.ReverseProxy {
		return &httputil.ReverseProxy{}
	})
}

func announceTo(t *testing.T, tb *table, name string, sessions int, draining bool) {
	t.Helper()
	u, err := url.Parse("http://" + name + ":8000")
	if err != nil {
		t.Fatal(err)
	}
	tb.announce(api.NodeAnnouncement{Name: name, URL: u.String(), Sessions: sessions, Draining: draining}, u)
}

func stateOf(tb *table, name string) string {
	for _, n := range tb.list() {
		if n.Name == name {
			return n.State
		}
	}
	return "absent"
}

func TestTableStateBoundaries(t *testing.T) {
	clock := &fakeClock{t: t0}
	tb := newTestTable(clock)
	announceTo(t, tb, "live", 0, false)
	announceTo(t, tb, "drain", 0, true)
	for _, tc := range []struct {
		after       time.Duration
		live, drain string
	}{
		{0, stateLive, stateDraining},
		{3 * testInterval, stateLive, stateDraining},
		{3*testInterval + time.Nanosecond, stateStale, stateStale},
	} {
		clock.t = t0.Add(tc.after)
		if got := stateOf(tb, "live"); got != tc.live {
			t.Errorf("+%v: live node is %s, want %s", tc.after, got, tc.live)
		}
		if got := stateOf(tb, "drain"); got != tc.drain {
			t.Errorf("+%v: draining node is %s, want %s", tc.after, got, tc.drain)
		}
	}
}

func TestTableWarmupStartsAtTheFirstAnnouncement(t *testing.T) {
	clock := &fakeClock{t: t0}
	tb := newTestTable(clock)
	clock.Advance(time.Hour)
	if !tb.warmingUp() {
		t.Fatal("warm-up ended with no announcement")
	}
	announceTo(t, tb, "a", 0, false)
	clock.Advance(3*testInterval - time.Nanosecond)
	if !tb.warmingUp() {
		t.Fatal("warm-up ended early")
	}
	clock.Advance(time.Nanosecond)
	announceTo(t, tb, "a", 0, false)
	if tb.warmingUp() {
		t.Fatal("still warming up 3 intervals after the first announcement")
	}
}

func TestTableAnnounceClosesNextAnnounce(t *testing.T) {
	tb := newTestTable(&fakeClock{t: t0})
	next := tb.nextAnnounce()
	select {
	case <-next:
		t.Fatal("closed before any announcement")
	default:
	}
	announceTo(t, tb, "a", 0, false)
	select {
	case <-next:
	default:
		t.Fatal("not closed by the announcement")
	}
	select {
	case <-tb.nextAnnounce():
		t.Fatal("the next channel is already closed")
	default:
	}
}

func TestTableForgetsAtExactlyForgetAfter(t *testing.T) {
	clock := &fakeClock{t: t0}
	tb := newTestTable(clock)
	announceTo(t, tb, "a", 0, false)
	clock.t = t0.Add(testForget - time.Nanosecond)
	if tb.proxyFor("a") == nil {
		t.Fatal("dropped one nanosecond early")
	}
	clock.t = t0.Add(testForget)
	if tb.proxyFor("a") != nil || len(tb.list()) != 0 {
		t.Fatal("kept at exactly forget")
	}
}

func TestTableAnnounceClearsReservations(t *testing.T) {
	clock := &fakeClock{t: t0}
	tb := newTestTable(clock)
	announceTo(t, tb, "a", 0, false)
	announceTo(t, tb, "b", 0, false)
	tb.pick(true, false)
	tb.pick(true, false)
	tb.pick(true, false)
	announceTo(t, tb, "a", 0, false)
	announceTo(t, tb, "b", 1, false)
	if p, want := tb.pick(true, false), tb.nodes["a"].proxy; p != want {
		t.Fatal("after the announce a (0) should beat b (1): reservations were not cleared")
	}
}

func TestTableTiesBreakByNameAndReserveSpreads(t *testing.T) {
	clock := &fakeClock{t: t0}
	tb := newTestTable(clock)
	for _, name := range []string{"c", "a", "b"} {
		announceTo(t, tb, name, 2, false)
	}
	for _, want := range []string{"a", "b", "c", "a"} {
		if p := tb.pick(true, false); p != tb.nodes[want].proxy {
			t.Fatalf("want %s", want)
		}
	}
	if p := tb.pick(false, false); p != tb.nodes["b"].proxy {
		t.Fatal("pick without reserve must not change counts: want b (b and c tie at 3, a has 4)")
	}
}

func TestTableConcurrentAnnouncePickList(t *testing.T) {
	clock := &fakeClock{t: t0}
	tb := newTestTable(clock)
	var wg sync.WaitGroup
	for g := range 4 {
		wg.Add(3)
		go func() {
			defer wg.Done()
			for i := range 200 {
				announceTo(t, tb, "n"+strconv.Itoa(g), i%5, i%7 == 0)
			}
		}()
		go func() {
			defer wg.Done()
			for range 200 {
				tb.pick(true, false)
				tb.proxyFor("n0")
				tb.warmingUp()
				tb.nextAnnounce()
			}
		}()
		go func() {
			defer wg.Done()
			for range 200 {
				tb.list()
				clock.Advance(time.Second)
			}
		}()
	}
	wg.Wait()
}
