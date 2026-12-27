package web

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

// Store keeps finished and running runs as JSON files (one per run) so the history
// survives restarts.
type Store struct {
	dir  string
	keep int
	mu   sync.Mutex
}

// OpenStore uses dir/runs, keeping the newest keep runs.
func OpenStore(dir string, keep int) (*Store, error) {
	d := filepath.Join(dir, "runs")
	if err := os.MkdirAll(d, 0o700); err != nil {
		return nil, err
	}
	return &Store{dir: d, keep: keep}, nil
}

func validID(id string) bool {
	if id == "" || len(id) > 64 {
		return false
	}
	for _, c := range id {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c == '-') {
			return false
		}
	}
	return true
}

// Save writes a snapshot of the run.
func (s *Store) Save(r *Run) error {
	if !validID(r.ID) {
		return fmt.Errorf("bad run id %q", r.ID)
	}
	b, err := json.MarshalIndent(r.snapshot(), "", " ")
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tmp := filepath.Join(s.dir, "."+r.ID+".tmp")
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(s.dir, r.ID+".json"))
}

// Load reads every saved run, newest first. Runs that were still going when the
// server stopped are marked cancelled.
func (s *Store) Load() ([]*Run, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	names, err := filepath.Glob(filepath.Join(s.dir, "*.json"))
	if err != nil {
		return nil, err
	}
	sort.Sort(sort.Reverse(sort.StringSlice(names))) // IDs start with the time
	var out []*Run
	for i, n := range names {
		if i >= s.keep {
			_ = os.Remove(n)
			continue
		}
		b, err := os.ReadFile(n)
		if err != nil {
			slog.Warn("can't read saved run", "file", n, "err", err)
			continue
		}
		var r Run
		if err := json.Unmarshal(b, &r); err != nil || !validID(r.ID) ||
			r.ID != strings.TrimSuffix(filepath.Base(n), ".json") {
			slog.Warn("ignoring bad saved run", "file", n, "err", err)
			continue
		}
		if !r.Phase.Final() {
			r.Phase, r.Note, r.Question = Cancelled, "the server stopped during this run", ""
			if r.Finished.IsZero() {
				r.Finished = r.Started
			}
		}
		r.subs, r.done = map[chan struct{}]struct{}{}, make(chan struct{})
		close(r.done)
		out = append(out, &r)
	}
	return out, nil
}
