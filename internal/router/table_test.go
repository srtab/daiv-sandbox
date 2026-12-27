package router

import (
	"maps"
	"math/rand/v2"
	"net/http/httputil"
	"net/url"
	"slices"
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
	announceNode(t, tb, api.NodeAnnouncement{Name: name, Sessions: sessions, Draining: draining})
}

func announceNode(t *testing.T, tb *table, a api.NodeAnnouncement) {
	t.Helper()
	u, err := url.Parse("http://" + a.Name + ":8000")
	if err != nil {
		t.Fatal(err)
	}
	a.URL = u.String()
	tb.announce(a, u)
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

// Every batch of concurrent placements ends as placing one by one on the least loaded live node that can take them would.
func TestPlacementModel(t *testing.T) {
	type model struct {
		sessions int
		draining bool
		docker   bool
		seen     time.Time
	}
	for seed := range uint64(300) {
		rng := rand.New(rand.NewPCG(seed, 0))
		clock := &fakeClock{t: t0}
		tb := newTestTable(clock)
		nodes := map[string]*model{}
		for step := range 30 {
			for range rng.IntN(3) {
				name := string(rune('a' + rng.IntN(4)))
				m := &model{rng.IntN(6), rng.IntN(5) == 0, rng.IntN(2) == 0, clock.Now()}
				nodes[name] = m
				announceNode(t, tb, api.NodeAnnouncement{Name: name, Sessions: m.sessions, Draining: m.draining, Docker: m.docker})
			}
			clock.Advance(time.Duration(rng.IntN(8)) * time.Second)
			batch, docker := rng.IntN(12), rng.IntN(2) == 0
			want := map[string]int{}
			for range batch {
				best := ""
				for _, name := range slices.Sorted(maps.Keys(nodes)) {
					n := nodes[name]
					live := !n.draining && (n.docker || !docker) && clock.Now().Sub(n.seen) <= liveIntervals*testInterval
					if live && (best == "" || n.sessions < nodes[best].sessions) {
						best = name
					}
				}
				want[best]++
				if best != "" {
					nodes[best].sessions++
				}
			}
			placed := make([]*httputil.ReverseProxy, batch)
			var wg sync.WaitGroup
			for i := range placed {
				wg.Go(func() { placed[i] = tb.pick(true, docker) })
			}
			wg.Wait()
			names := map[*httputil.ReverseProxy]string{nil: ""}
			for name, n := range tb.nodes {
				names[n.proxy] = name
			}
			got := map[string]int{}
			for _, p := range placed {
				got[names[p]]++
			}
			if !maps.Equal(got, want) {
				t.Fatalf("seed %d, step %d: placed %v, want %v", seed, step, got, want)
			}
		}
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
