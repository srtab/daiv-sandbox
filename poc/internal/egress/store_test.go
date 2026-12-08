package egress

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"

	"github.com/srtab/daiv-sandbox/poc/internal/api"
	"github.com/srtab/daiv-sandbox/poc/internal/policy"
)

func ptr[T any](v T) *T { return &v }

func injectConfig(host, token string) api.EgressConfigRequest {
	return api.EgressConfigRequest{
		Policy:  api.EgressPolicy{Default: "deny", Rules: []api.EgressRule{{Host: host, Inject: ptr("tok")}}},
		Secrets: map[string]api.EgressSecret{"tok": {Header: "Authorization", Value: "Bearer " + token}},
	}
}

type probe struct {
	host, method string
	path         *string
}

var probes = []probe{
	{"gitlab.com", "GET", ptr("/g/app.git/info/refs")},
	{"gitlab.com", "POST", nil},
	{"api.github.com", "GET", nil},
	{"api.github.com", "DELETE", nil},
	{"evil.example", "CONNECT", nil},
}

func decisions(ev *policy.Evaluator) []policy.Decision {
	out := make([]policy.Decision, len(probes))
	for i, p := range probes {
		out[i] = ev.Evaluate(p.host, p.method, p.path)
	}
	return out
}

func mustGet(t *testing.T, s *Store, id string) *policy.Evaluator {
	t.Helper()
	ev, ok := s.Get(id)
	if !ok {
		t.Fatalf("session %q missing", id)
	}
	return ev
}

func TestStorePersistence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "egress.json")
	s, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	a := injectConfig("gitlab.com", "A")
	b := api.EgressConfigRequest{Policy: api.EgressPolicy{
		Default: "deny", Intercept: "credentialed",
		Rules: []api.EgressRule{{Host: "api.github.com", Methods: []string{"get"}}},
	}}
	for id, c := range map[string]api.EgressConfigRequest{"a": a, "b": b} {
		if err := s.Set(id, c); err != nil {
			t.Fatal(err)
		}
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("store file mode = %o, want 600", perm)
	}

	s2, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"a", "b"} {
		if got, want := decisions(mustGet(t, s2, id)), decisions(mustGet(t, s, id)); !reflect.DeepEqual(got, want) {
			t.Fatalf("session %q after reopen:\n got %+v\nwant %+v", id, got, want)
		}
	}
	if d := mustGet(t, s2, "a").Evaluate("gitlab.com", "GET", nil); d.Inject == nil || d.Inject.Value != "Bearer A" {
		t.Fatalf("reopened session a lost its secret: %+v", d)
	}

	if err := s2.Delete("a"); err != nil {
		t.Fatal(err)
	}
	if _, ok := s2.Get("a"); ok {
		t.Fatal("deleted session still present")
	}
	s3, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := s3.Get("a"); ok {
		t.Fatal("deleted session reloaded from file")
	}
	mustGet(t, s3, "b")
	if err := s3.Delete("never-set"); err != nil {
		t.Fatalf("deleting an unknown session: %v", err)
	}
}

func TestStoreRejectsInvalidConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "egress.json")
	s, _ := OpenStore(path)
	err := s.Set("a", api.EgressConfigRequest{Policy: api.EgressPolicy{Default: "deny"}})
	if !errors.Is(err, api.ErrPermitsNothing) {
		t.Fatalf("err = %v, want ErrPermitsNothing", err)
	}
	if _, ok := s.Get("a"); ok {
		t.Fatal("rejected config stored")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("rejected config persisted: %v", err)
	}
}

func TestStoreDoesNotAliasCaller(t *testing.T) {
	s, _ := OpenStore(filepath.Join(t.TempDir(), "egress.json"))
	c := injectConfig("gitlab.com", "A")
	if err := s.Set("a", c); err != nil {
		t.Fatal(err)
	}
	c.Policy.Rules[0].Host = "evil.example"
	*c.Policy.Rules[0].Inject = "other"
	if c.Policy.Rules[0].Methods != nil {
		t.Fatal("Set mutated the caller's rules")
	}
	if d := mustGet(t, s, "a").Evaluate("gitlab.com", "GET", nil); d.Inject == nil || d.Inject.Value != "Bearer A" {
		t.Fatalf("stored evaluator follows caller mutation: %+v", d)
	}
}

func TestStoreCorruptEntryFailsClosed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "egress.json")
	good := `{"policy":{"default":"deny","rules":[{"host":"gitlab.com"}]}}`
	data := fmt.Sprintf(`{"good":%s,"empty":{"policy":{"default":"deny","rules":[]}},"junk":"not a config",`+
		`"badsecret":{"policy":{"rules":[{"host":"x","inject":"nope"}]}}}`, good)
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if !mustGet(t, s, "good").Evaluate("gitlab.com", "GET", nil).Allow {
		t.Fatal("valid entry not loaded")
	}
	for _, id := range []string{"empty", "junk", "badsecret"} {
		if d := mustGet(t, s, id).Evaluate("x", "GET", nil); d.Allow {
			t.Fatalf("corrupt entry %q allows: %+v", id, d)
		}
	}
	if err := s.Set("new", injectConfig("a.example", "N")); err != nil {
		t.Fatal(err)
	}
	s2, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if d := mustGet(t, s2, "junk").Evaluate("x", "GET", nil); d.Allow {
		t.Fatal("corrupt entry allows after rewrite")
	}
	mustGet(t, s2, "new")
}

func TestStoreUnreadableFileFails(t *testing.T) {
	path := filepath.Join(t.TempDir(), "egress.json")
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenStore(path); err == nil {
		t.Fatal("OpenStore accepted a corrupt file")
	}
}

func TestStorePersistFailureKeepsMemory(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	dir := t.TempDir()
	s, _ := OpenStore(filepath.Join(dir, "egress.json"))
	if err := s.Set("a", injectConfig("gitlab.com", "A")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o700) })
	if err := s.Set("b", injectConfig("gitlab.com", "B")); err == nil {
		t.Fatal("Set succeeded without persisting")
	}
	if _, ok := s.Get("b"); ok {
		t.Fatal("unpersisted config swapped into memory")
	}
	if err := s.Delete("a"); err == nil {
		t.Fatal("Delete succeeded without persisting")
	}
	mustGet(t, s, "a")
}

func TestStoreConcurrent(t *testing.T) {
	s, _ := OpenStore(filepath.Join(t.TempDir(), "egress.json"))
	var wg sync.WaitGroup
	for i := range 8 {
		id := fmt.Sprintf("s%d", i)
		wg.Go(func() {
			for j := range 20 {
				if err := s.Set(id, injectConfig("gitlab.com", fmt.Sprint(j))); err != nil {
					t.Error(err)
					return
				}
				if ev, ok := s.Get(id); !ok || !ev.Evaluate("gitlab.com", "GET", nil).Allow {
					t.Errorf("%s: lost its own config", id)
				}
				if j%5 == 3 {
					if err := s.Delete(id); err != nil {
						t.Error(err)
					}
				}
			}
		})
	}
	wg.Wait()
	s2, err := OpenStore(s.path)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(*s2.m.Load()); n != 8 {
		t.Fatalf("reloaded %d sessions, want 8", n)
	}
	for i := range 8 {
		d := mustGet(t, s2, fmt.Sprintf("s%d", i)).Evaluate("gitlab.com", "GET", nil)
		if d.Inject == nil || d.Inject.Value != "Bearer 19" {
			t.Fatalf("s%d reloaded with %+v, want its last Set", i, d.Inject)
		}
	}
}

func TestStoreIDs(t *testing.T) {
	s, err := OpenStore(filepath.Join(t.TempDir(), "egress.json"))
	if err != nil {
		t.Fatal(err)
	}
	if ids := s.IDs(); len(ids) != 0 {
		t.Fatalf("empty store IDs = %v", ids)
	}
	for _, id := range []string{"b", "c", "a"} {
		if err := s.Set(id, injectConfig("gitlab.com", id)); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Delete("c"); err != nil {
		t.Fatal(err)
	}
	if got := s.IDs(); !reflect.DeepEqual(got, []string{"a", "b"}) {
		t.Fatalf("IDs = %v, want [a b]", got)
	}
}
