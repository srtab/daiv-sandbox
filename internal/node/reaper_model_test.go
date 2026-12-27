package node

import (
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/srtab/daiv-sandbox/internal/api"
	"github.com/srtab/daiv-sandbox/internal/driver"
	"github.com/srtab/daiv-sandbox/internal/sessionid"
)

// reapModel runs random operations on one node and checks each removal of a sweep against the documented rules.
type reapModel struct {
	*reapRig
	rng *rand.Rand
	log []string

	sweeping bool
	seen     map[string]time.Time // session id -> the last request the model made to it
	tunnels  map[string]uint64
	closing  map[string]uint64 // tunnels a stop closed, whose handlers have yet to end
	deleted  []string
	ended    map[string]time.Time // container id -> its latest finish time in or before this sweep
}

func (r *reapModel) say(format string, args ...any) {
	r.log = append(r.log, fmt.Sprintf(format, args...))
}

func (r *reapModel) failf(format string, args ...any) {
	r.t.Helper()
	now, state := r.clock.Now(), ""
	for _, id := range r.ids() {
		c := r.f.container(r.cid(id))
		state += fmt.Sprintf("\n  %s running=%v created=%v ago finished=%v ago", id[:14], c.running, now.Sub(c.created), now.Sub(c.finishedAt))
	}
	r.t.Fatalf("%s\nafter:\n  %s\nwith:%s", fmt.Sprintf(format, args...), strings.Join(r.log, "\n  "), state)
}

func (r *reapModel) ids() (ids []string) {
	r.f.mu.Lock()
	defer r.f.mu.Unlock()
	for _, cid := range r.f.created {
		if r.f.containers[cid] != nil {
			ids = append(ids, sessionid.Format("node-a", cid))
		}
	}
	return ids
}

func (r *reapModel) tunneled() []string {
	return slices.DeleteFunc(r.ids(), func(id string) bool { return r.tunnels[id] == 0 })
}

// neverStarted counts the sandboxes with no finish time that are old enough for the cap: it ranks them newest.
func (r *reapModel) neverStarted() (n int) {
	for _, id := range r.ids() {
		c := r.f.container(r.cid(id))
		if !c.running && c.finishedAt.IsZero() && r.clock.Now().Sub(c.created) >= r.m.cfg.SessionGrace {
			n++
		}
	}
	return n
}

func (r *reapModel) pick(ids []string) (string, bool) {
	if len(ids) == 0 {
		return "", false
	}
	return ids[r.rng.IntN(len(ids))], true
}

func (r *reapModel) cid(id string) string {
	_, cid, err := sessionid.Parse(id)
	if err != nil {
		r.t.Fatal(err)
	}
	return cid
}

func (r *reapModel) use(id string) {
	if err := r.m.Ensure(r.ctx, id); err != nil {
		r.failf("Ensure(%s): %v", id, err)
	}
	r.seen[id] = r.clock.Now()
}

func (r *reapModel) stop(id string) {
	if err := r.m.Stop(r.ctx, id); err != nil {
		r.failf("Stop(%s): %v", id, err)
	}
	r.ended[r.cid(id)] = r.f.container(r.cid(id)).finishedAt
}

func (r *reapModel) endClosedTunnels() {
	for id, key := range r.closing {
		r.m.untrackTunnel(id, key)
		r.seen[id] = r.clock.Now()
	}
	clear(r.closing)
}

func (r *reapModel) checkActivity() {
	live := r.ids()
	r.m.mu.Lock()
	defer r.m.mu.Unlock()
	for id := range r.m.activity {
		if !slices.Contains(live, id) {
			r.failf("activity is kept for %s, which is gone", id[:14])
		}
	}
}

func (r *reapModel) create() {
	id, err := r.m.Create(r.ctx, api.StartSessionRequest{BaseImage: "alpine:latest"})
	if err != nil {
		r.failf("Create: %v", err)
	}
	r.seen[id] = r.clock.Now()
	r.say("create %s", id[:14])
}

// disturb is what another request can do between two steps of a sweep to a session the reaper has not locked.
func (r *reapModel) disturb() {
	id, ok := r.pick(r.ids())
	if !ok {
		return
	}
	release, err := r.m.locks.Acquire(r.ctx, id, 0)
	if err != nil {
		return
	}
	defer release()
	r.clock.Advance(time.Second)
	switch r.rng.IntN(3) {
	case 0:
		r.say("  mid-sweep: use %s", id[:14])
		r.use(id)
	case 1:
		r.say("  mid-sweep: use and stop %s", id[:14])
		r.use(id)
		r.stop(id)
	}
}

func (r *reapModel) step() {
	id, ok := r.pick(r.ids())
	switch n := r.rng.IntN(12); {
	case n < 3 || !ok:
		r.create()
	case n == 3:
		cid, err := r.f.Create(r.ctx, driver.SandboxSpec{Node: "node-a"})
		if err != nil {
			r.failf("Create: %v", err)
		}
		r.say("creating %s, not started yet", cid[:7])
	case n < 6:
		r.say("use %s", id[:14])
		r.use(id)
	case n < 8:
		r.say("stop %s", id[:14])
		r.stop(id)
	case n == 8:
		r.say("delete %s", id[:14])
		if err := r.m.Remove(r.ctx, id); err != nil {
			r.failf("Remove(%s): %v", id, err)
		}
		r.deleted = append(r.deleted, id)
	case n == 9 && r.tunnels[id] == 0:
		r.say("open a tunnel to %s", id[:14])
		r.use(id)
		r.tunnels[id] = r.m.trackTunnel(id, func() {
			r.closing[id] = r.tunnels[id]
			delete(r.tunnels, id)
		})
	case n == 10:
		if id, ok := r.pick(r.tunneled()); ok {
			r.say("close the tunnel to %s", id[:14])
			r.m.untrackTunnel(id, r.tunnels[id])
			delete(r.tunnels, id)
			r.seen[id] = r.clock.Now()
		}
	default:
		if id, ok := r.pick(r.deleted); ok {
			r.say("request to deleted %s", id[:14])
			r.m.touch(id)
		}
	}
	r.endClosedTunnels()
	r.checkActivity()
	r.clock.Advance(time.Duration(r.rng.IntN(150)) * time.Minute)
}

func (r *reapModel) checkRemoval(cid string) {
	id, c, now := sessionid.Format("node-a", cid), r.f.container(cid), r.clock.Now()
	if c == nil || !r.sweeping {
		return
	}
	cfg := r.m.cfg
	switch {
	case c.running:
		if idle := now.Sub(r.seen[id]); idle < cfg.RunningMaxIdle || r.tunnels[id] != 0 {
			r.failf("removed running %s, idle for %v, tunnel %v", id[:14], idle, r.tunnels[id] != 0)
		}
	case c.finishedAt.IsZero():
		if age := now.Sub(c.created); age < cfg.SessionGrace {
			r.failf("removed %s while it was being created, %v old", id[:14], age)
		}
	case now.Sub(c.finishedAt) < cfg.SessionGrace:
		newer := r.neverStarted()
		for other, end := range r.ended {
			if other != cid && end.After(c.finishedAt) {
				newer++
			}
		}
		if newer < cfg.MaxStopped {
			r.failf("removed %s, stopped %v ago with %d newer ones, cap %d", id[:14], now.Sub(c.finishedAt), newer, cfg.MaxStopped)
		}
	}
}

func (r *reapModel) sweep() {
	r.say("sweep")
	maps.DeleteFunc(r.ended, func(cid string, _ time.Time) bool { c := r.f.container(cid); return c == nil || c.running })
	r.sweeping = true
	r.m.Reap(r.ctx)
	r.sweeping = false

	r.endClosedTunnels()
	r.checkActivity()
	live, want := r.ids(), 0
	for _, id := range live {
		if r.f.container(r.cid(id)).running {
			want++
		}
	}
	if got, err := r.m.Count(r.ctx); err != nil || got != want {
		r.failf("Count = %d, %v; %d sandboxes run", got, err, want)
	}
	maps.DeleteFunc(r.tunnels, func(id string, _ uint64) bool { return !slices.Contains(live, id) })
}

func TestReaperModel(t *testing.T) {
	for seed := range uint64(60) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			r := &reapModel{
				reapRig: newReapRig(t), rng: rand.New(rand.NewPCG(seed, 0)),
				seen: map[string]time.Time{}, tunnels: map[string]uint64{}, closing: map[string]uint64{}, ended: map[string]time.Time{},
			}
			r.m.cfg.MaxStopped = r.rng.IntN(3)
			r.f.now = r.clock.Now
			r.f.beforeRemove = r.checkRemoval
			busy := false
			r.f.afterInspect = func() {
				if r.sweeping && !busy {
					busy = true
					r.disturb()
					busy = false
				}
			}
			for range 40 {
				r.step()
				if r.rng.IntN(4) == 0 {
					r.f.set(func(f *fakeDriver) { f.afterList = func() { r.create(); r.disturb() } })
					r.sweep()
				}
			}
		})
	}
}
