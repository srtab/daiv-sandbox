package egress

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/srtab/daiv-sandbox/poc/internal/api"
	"github.com/srtab/daiv-sandbox/poc/internal/obs"
	"github.com/srtab/daiv-sandbox/poc/internal/policy"
)

type storeEntry struct {
	raw json.RawMessage
	ev  *policy.Evaluator
}

// Secrets are persisted in plaintext (POC call, spec §5.5): never log a raw entry.
type Store struct {
	path string
	mu   sync.Mutex
	m    atomic.Pointer[map[string]storeEntry]
}

func OpenStore(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("egress store: %w", err)
	}
	m := map[string]storeEntry{}
	data, err := os.ReadFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return nil, fmt.Errorf("egress store: %w", err)
	case len(bytes.TrimSpace(data)) > 0:
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(data, &raw); err != nil {
			return nil, fmt.Errorf("egress store %s: %w", path, err)
		}
		for id, r := range raw {
			ev, err := compile(r)
			if err != nil {
				slog.Error("stored egress policy unusable, failing closed", obs.SessionKey, id, "error", err)
				ev = policy.DenyAll
			}
			m[id] = storeEntry{raw: r, ev: ev}
		}
	}
	s := &Store{path: path}
	s.m.Store(&m)
	return s, nil
}

func compile(raw json.RawMessage) (*policy.Evaluator, error) {
	var cfg api.EgressConfigRequest
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, err
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return policy.FromConfig(cfg)
}

// Set compiles a private copy of cfg, so the caller's slices are neither mutated nor aliased.
func (s *Store) Set(sessionID string, cfg api.EgressConfigRequest) error {
	raw, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	ev, err := compile(raw)
	if err != nil {
		return err
	}
	return s.update(func(m map[string]storeEntry) bool {
		m[sessionID] = storeEntry{raw: raw, ev: ev}
		return true
	})
}

func (s *Store) Get(sessionID string) (*policy.Evaluator, bool) {
	e, ok := (*s.m.Load())[sessionID]
	return e.ev, ok
}

func (s *Store) IDs() []string {
	return slices.Sorted(maps.Keys(*s.m.Load()))
}

func (s *Store) Delete(sessionID string) error {
	return s.update(func(m map[string]storeEntry) bool {
		_, ok := m[sessionID]
		delete(m, sessionID)
		return ok
	})
}

func (s *Store) update(change func(map[string]storeEntry) bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := maps.Clone(*s.m.Load())
	if !change(next) {
		return nil
	}
	if err := s.persist(next); err != nil {
		return fmt.Errorf("egress store: %w", err)
	}
	s.m.Store(&next)
	return nil
}

func (s *Store) persist(m map[string]storeEntry) error {
	raw := make(map[string]json.RawMessage, len(m))
	for id, e := range m {
		raw[id] = e.raw
	}
	data, err := json.Marshal(raw)
	if err != nil {
		return err
	}
	dir := filepath.Dir(s.path)
	f, err := os.CreateTemp(dir, ".egress-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(f.Name(), s.path)
	}
	if err != nil {
		return err
	}
	if d, err := os.Open(dir); err == nil {
		if err := d.Sync(); err != nil {
			slog.Error("egress store fsync failed", "dir", dir, "error", err)
		}
		d.Close()
	}
	return nil
}
