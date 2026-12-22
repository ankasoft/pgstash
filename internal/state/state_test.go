package state

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ankasoft/pgstash/internal/repo"
)

func TestStateSurvivesAndRebuilds(t *testing.T) {
	dir := t.TempDir()
	at := time.Date(2026, 1, 4, 3, 0, 0, 0, time.UTC)
	full := &repo.Manifest{ID: repo.NewID(at), Class: repo.ClassFull, StartedAt: at}
	s := Load(dir)
	if s.Known {
		t.Error("an empty directory has a state")
	}
	s.Change(func() { s.NeedsFull = "why" })
	if err := s.Rebuild([]*repo.Manifest{full}); err != nil {
		t.Fatal(err)
	}
	s = Load(dir)
	if h := s.History(); !s.Known || !h.Published[repo.ClassFull].Equal(at) || h.NeedsFull {
		t.Errorf("got %+v", h)
	}
	// A slow upload that ends late must not replace a newer backup.
	s.Add(&repo.Manifest{ID: "old", Class: repo.ClassFull, StartedAt: at.Add(-time.Hour)})
	if s.Published[repo.ClassFull].ID != full.ID {
		t.Error("an older backup replaced a newer one")
	}
	// Unless the clock was wrong then.
	s.Add(&repo.Manifest{ID: "future", Class: repo.ClassFull, StartedAt: time.Now().Add(time.Hour)})
	s.Add(full)
	if s.Published[repo.ClassFull].ID != full.ID {
		t.Error("a backup from the future hides all others")
	}
	os.WriteFile(filepath.Join(dir, fileName), []byte(`{"published": {"full"`), 0o600)
	if s := Load(dir); s.Known || len(s.Published) != 0 {
		t.Error("used a damaged file")
	}
}

func TestAlerts(t *testing.T) {
	s := Load(t.TempDir())
	now, bad := time.Now(), errors.New("bad")
	if s.Failed("incremental", now, bad, 2) {
		t.Error("alerted at the first failure")
	}
	if s.Worked("incremental") != nil {
		t.Error("reported the end of a problem nobody heard of")
	}
	s.Failed("incremental", now, bad, 2)
	if !s.Failed("incremental", now, bad, 2) {
		t.Error("want an alert at the second failure")
	}
	if !s.Failed("incremental", now, bad, 2) {
		t.Error("want another try if nobody could be told")
	}
	s.Alerted("incremental", now)
	if s.Failed("incremental", now.Add(time.Hour), bad, 2) {
		t.Error("alerted twice")
	}
	if !s.Failed("incremental", now.Add(25*time.Hour), bad, 2) {
		t.Error("want a reminder after a day")
	}
	if p := s.Worked("incremental"); p == nil || p.Count != 5 || !p.Since.Equal(now) {
		t.Errorf("got %+v", p)
	}
}
