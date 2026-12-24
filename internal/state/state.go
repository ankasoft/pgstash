// Package state remembers what happened to a server's backups, so that most runs
// can tell without the network that there is nothing to do.
package state

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/ankasoft/pgstash/internal/repo"
	"github.com/ankasoft/pgstash/internal/schedule"
)

const fileName = "state.json"

// Backup is the last published backup of a class.
type Backup struct {
	ID          string    `json:"id"`
	StartedAt   time.Time `json:"started_at"`
	EndedAt     time.Time `json:"ended_at"`
	PublishedAt time.Time `json:"published_at"`
	Bytes       int64     `json:"bytes"`
}

// Problem is something that keeps failing.
type Problem struct {
	Since   time.Time `json:"since"`
	Last    time.Time `json:"last"`
	Count   int       `json:"count"`
	Message string    `json:"message"`
	Alerted time.Time `json:"alerted"`          // zero if nobody was told yet
	Untold  string    `json:"untold,omitempty"` // a message that could not be sent
}

// Drill is about the restore tests of a server's backups.
type Drill struct {
	Started  time.Time `json:"started"`            // the last attempt
	Finished time.Time `json:"finished,omitzero"`  // the last test with a result
	Good     bool      `json:"good"`               // that result
	Backup   string    `json:"backup,omitempty"`   // the backup it was about
	Text     string    `json:"text,omitempty"`     // the result in words
	LastGood time.Time `json:"last_good,omitzero"` // the last test that passed

	// What could not be delivered yet about a test that passed.
	Message string `json:"message,omitempty"`
	Ping    bool   `json:"ping,omitempty"`
}

// State is safe for concurrent use through its methods.
type State struct {
	Published map[string]Backup    `json:"published"`
	Read      map[string]time.Time `json:"read"`
	Running   map[string]time.Time `json:"running,omitempty"`    // backups without a result yet
	NeedsFull string               `json:"needs_full,omitempty"` // the reason
	Problems  map[string]*Problem  `json:"problems,omitempty"`
	Pruned    time.Time            `json:"pruned"`
	Notes     []string             `json:"notes,omitempty"` // about the newest physical backup; not problems
	Drill     *Drill               `json:"drill,omitempty"` // on a machine that tests backups

	// Known is false if there was no usable file. It can be rebuilt from
	// storage.
	Known bool `json:"-"`

	mu   sync.Mutex
	path string
}

// Load reads the state from a server's spool directory.
func Load(dir string) *State {
	s := &State{path: filepath.Join(dir, fileName)}
	b, err := os.ReadFile(s.path)
	if err == nil && json.Unmarshal(b, s) == nil {
		s.Known = true
	} else {
		s = &State{path: s.path}
	}
	if s.Published == nil {
		s.Published = map[string]Backup{}
	}
	if s.Read == nil {
		s.Read = map[string]time.Time{}
	}
	if s.Running == nil {
		s.Running = map[string]time.Time{}
	}
	if s.Problems == nil {
		s.Problems = map[string]*Problem{}
	}
	return s
}

// Change applies f and saves the result.
func (s *State) Change(f func()) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	f()
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(s.path+".tmp", append(b, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(s.path+".tmp", s.path)
}

// Add records a published backup. An older one than the known is ignored, unless
// the known one is from the future because the clock was wrong.
func (s *State) Add(m *repo.Manifest) error {
	return s.Change(func() { s.add(m) })
}

func (s *State) add(m *repo.Manifest) {
	if known := s.Published[m.Class].StartedAt; m.StartedAt.Before(known) && !known.After(time.Now()) {
		return
	}
	s.Published[m.Class] = Backup{ID: m.ID, StartedAt: m.StartedAt, EndedAt: m.EndedAt, PublishedAt: m.UploadedAt, Bytes: m.StoredBytes()}
	if m.Class == repo.ClassFull {
		s.NeedsFull = ""
	}
}

// Rebuild fills an unknown state from the backups in storage.
func (s *State) Rebuild(ms []*repo.Manifest) error {
	return s.Change(func() {
		for _, m := range ms {
			s.add(m)
		}
		s.Known = true
	})
}

// History returns what the schedule needs to know.
func (s *State) History() schedule.History {
	s.mu.Lock()
	defer s.mu.Unlock()
	h := schedule.History{Published: map[string]time.Time{}, Read: map[string]time.Time{}, NeedsFull: s.NeedsFull != ""}
	for c, b := range s.Published {
		h.Published[c] = b.StartedAt
	}
	for c, t := range s.Read {
		h.Read[c] = t
	}
	return h
}

// LastPrune returns when old backups were last deleted.
func (s *State) LastPrune() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Pruned
}

// repeatAlert is how often an unsolved problem is reported again.
const repeatAlert = 23 * time.Hour // some things are tried once a day

// Failed records a failure of some kind. It returns true if it is time to tell
// someone, which is when it happened at least threshold times in a row. Call
// Alerted once they know.
func (s *State) Failed(kind string, now time.Time, err error, threshold int) (alert bool) {
	s.Change(func() {
		p := s.Problems[kind]
		if p == nil {
			p = &Problem{Since: now}
			s.Problems[kind] = p
		}
		p.Last, p.Message = now, err.Error()
		p.Count++
		if p.Count >= threshold && now.Sub(p.Alerted) >= repeatAlert {
			alert = true
		}
	})
	return alert
}

// Started notes that a backup starts to put load on the server.
func (s *State) Started(class string, now time.Time) error {
	return s.Change(func() { s.Read[class], s.Running[class] = now, now })
}

// Ended notes that a backup has a result, good or bad.
func (s *State) Ended(class string) {
	s.Change(func() { delete(s.Running, class) })
}

// Interrupted returns the classes of backups that never got a result. The caller
// holds the lock, so they are not running.
func (s *State) Interrupted() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Sorted(maps.Keys(s.Running))
}

// TryAgain lets a backup that was interrupted be taken again before its next
// regular time. It returns false if it already failed before.
func (s *State) TryAgain(class, kind string) (ok bool) {
	s.Change(func() {
		if ok = s.Problems[kind] == nil; ok {
			delete(s.Read, class)
		}
	})
	return ok
}

// Untold saves a message that could not be sent.
func (s *State) Untold(kind, text string) {
	s.Change(func() {
		if p := s.Problems[kind]; p != nil {
			p.Untold = text
		}
	})
}

// AllUntold returns the messages that still have to be sent, by kind.
func (s *State) AllUntold() map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]string{}
	for k, p := range s.Problems {
		if p.Untold != "" {
			out[k] = p.Untold
		}
	}
	return out
}

// Alerted notes that someone was told about a problem.
func (s *State) Alerted(kind string, now time.Time) {
	s.Change(func() {
		if p := s.Problems[kind]; p != nil {
			p.Alerted, p.Untold = now, ""
		}
	})
}

// Worked clears a problem. It returns the problem if someone was told about it.
func (s *State) Worked(kind string) (solved *Problem) {
	s.mu.Lock()
	p := s.Problems[kind]
	s.mu.Unlock()
	if p == nil {
		return nil
	}
	s.Change(func() { delete(s.Problems, kind) })
	if p.Alerted.IsZero() {
		return nil
	}
	return p
}
