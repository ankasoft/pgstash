package backup

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ankasoft/pgstash/internal/pg"
	"github.com/ankasoft/pgstash/internal/repo"
)

type history struct {
	t    *testing.T
	dir  string
	now  time.Time
	ms   []*repo.Manifest
	info *pg.Info
	keys []string
}

func newHistory(t *testing.T) *history {
	h := &history{t: t, dir: t.TempDir(), keys: []string{"age1a", "age1b"}, now: time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)}
	os.Mkdir(filepath.Join(h.dir, parentsDir), 0o700)
	h.info = &pg.Info{VersionNum: 180001, SystemIdentifier: "1", Timeline: 1, SummarizeWAL: true, SummariesFrom: "0/1000028", CurrentLSN: "1/0"}
	return h
}

// add records a backup that is a valid parent.
func (h *history) add(class string, age time.Duration, lsn string, ancestors ...*repo.Manifest) *repo.Manifest {
	start := h.now.Add(-age)
	m := &repo.Manifest{ID: repo.NewID(start), Class: class, StartedAt: start, Postgres: repo.Postgres{VersionNum: 180001, SystemIdentifier: "1", Timeline: 1, StartLSN: lsn, EndLSN: lsn}}
	m.Encryption.Recipients = slices.Clone(h.keys)
	for _, a := range ancestors {
		m.Ancestors = append(m.Ancestors, a.Ref())
	}
	os.WriteFile(parentFile(h.dir, m.ID), []byte(m.ID), 0o600)
	m.Postgres.ManifestSHA256, _ = hashFile(parentFile(h.dir, m.ID))
	h.ms = append(h.ms, m)
	h.info.Slots = append(h.info.Slots, markerPrefix("prod")+markOf(m.ID))
	return m
}

func (h *history) choose(class string) (*repo.Manifest, error) {
	return chooseParent(h.dir, class, h.ms, h.info, "prod", h.keys, h.now)
}

func TestChooseParent(t *testing.T) {
	h := newHistory(t)
	h.info.Slots = []string{"standby1", "pgstash_other", "pgstash_"}
	var np *NoParentError
	if _, err := h.choose(repo.ClassDaily); !errors.As(err, &np) {
		t.Errorf("without any backup: %v", err)
	}
	h.add(repo.ClassFull, 100*time.Hour, "0/2000028")
	f := h.add(repo.ClassFull, 60*time.Hour, "0/3000028")
	h.add(repo.ClassDaily, 40*time.Hour, "0/4000028", f)
	d := h.add(repo.ClassDaily, 20*time.Hour, "0/5000028", f)
	h4 := h.add(repo.ClassHourly4, 4*time.Hour, "0/6000028", f, d)
	q := h.add(repo.ClassFrequent, time.Hour, "0/7000028", f, d, h4)
	for class, want := range map[string]*repo.Manifest{repo.ClassDaily: f, repo.ClassHourly4: d, repo.ClassFrequent: q} {
		if got, err := h.choose(class); err != nil || got != want {
			t.Errorf("%s: got %+v, %v", class, got, err)
		}
	}
	// A full backup whose upload ended just now, although it began first.
	during := *h
	b := during.add(repo.ClassFull, 30*time.Hour, "0/4800028")
	for _, class := range []string{repo.ClassDaily, repo.ClassHourly4, repo.ClassFrequent} {
		if got, err := during.choose(class); err != nil || got != b {
			t.Errorf("%s after a long upload: got %+v, %v", class, got, err)
		}
	}
	os.Remove(parentFile(h.dir, b.ID)) // falls back to the old chain
	if got, err := during.choose(repo.ClassFrequent); err != nil || got != q {
		t.Errorf("without the new full backup's file: got %+v, %v", got, err)
	}
	h.info.Slots = h.info.Slots[:len(h.info.Slots)-1]
	if got := newestOfEach(h.ms, marked(h.info.Slots, "prod")); len(got) != 4 || got[0] != f || got[1] != d || got[2] != h4 || got[3] != q {
		t.Errorf("newest of each class: %v", got)
	}
	if name := markerPrefix("prod") + strings.Repeat("_12345678", 5)[1:]; len(name) > 63 {
		t.Errorf("the marker %q is too long for PostgreSQL", name)
	}
	// The marker of another configured server doesn't count.
	if len(marked(h.info.Slots, "staging")) != 0 {
		t.Error("used the marker of another server")
	}
	if err := pruneParents(h.dir, []*repo.Manifest{f, q}); err != nil {
		t.Fatal(err)
	}
	if es, _ := os.ReadDir(filepath.Join(h.dir, parentsDir)); len(es) != 2 {
		t.Errorf("kept %d files", len(es))
	}
	if got, err := h.choose(repo.ClassHourly4); err != nil || got != f {
		t.Errorf("without the daily's local file: %v, %v", got, err)
	}
}

func TestUnsafeParentsAreRefused(t *testing.T) {
	for name, c := range map[string]struct {
		want   string
		change func(h *history, m *repo.Manifest)
	}{
		"restored server":   {"no record", func(h *history, m *repo.Manifest) { h.info.Slots = nil }},
		"rolled back":       {"rolled back", func(h *history, m *repo.Manifest) { h.info.CurrentLSN = "0/2000027" }},
		"another cluster":   {"another database", func(h *history, m *repo.Manifest) { h.info.SystemIdentifier = "2" }},
		"after failover":    {"timeline", func(h *history, m *repo.Manifest) { h.info.Timeline = 2 }},
		"after an upgrade":  {"version", func(h *history, m *repo.Manifest) { h.info.VersionNum = 190000 }},
		"checksums enabled": {"checksums", func(h *history, m *repo.Manifest) { h.info.DataChecksums = true }},
		"too old":           {"10 days", func(h *history, m *repo.Manifest) { h.now = h.now.Add(240 * time.Hour) }},
		"summary gap":       {"summaries", func(h *history, m *repo.Manifest) { h.info.SummariesFrom = "0/2000029" }},
		"summaries off":     {"summarize_wal", func(h *history, m *repo.Manifest) { h.info.SummarizeWAL = false }},
		"spool lost":        {"not on this machine", func(h *history, m *repo.Manifest) { os.Remove(parentFile(h.dir, m.ID)) }},
		"local file damaged": {"damaged", func(h *history, m *repo.Manifest) {
			os.WriteFile(parentFile(h.dir, m.ID), []byte("x"), 0o600)
		}},
		"chain too long": {"maximum length", func(h *history, m *repo.Manifest) { m.Ancestors = make([]repo.Ref, repo.MaxChain-1) }},
	} {
		h := newHistory(t)
		m := h.add(repo.ClassFull, time.Hour, "0/2000028")
		if _, err := h.choose(repo.ClassFrequent); err != nil {
			t.Fatal(err)
		}
		c.change(h, m)
		if _, err := h.choose(repo.ClassFrequent); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: got %v", name, err)
		}
	}
}

// A new key can be added at any time, but after a replacement one private key would
// not open the whole chain.
func TestReplacedKeys(t *testing.T) {
	h := newHistory(t)
	f := h.add(repo.ClassFull, 60*time.Hour, "0/3000028")
	h.keys = []string{"age1b", "age1c"}
	d := h.add(repo.ClassDaily, 20*time.Hour, "0/5000028", f)
	if m, err := h.choose(repo.ClassFrequent); m != d {
		t.Errorf("one key stayed: %v, %v", m, err)
	}
	h.keys = []string{" age1b "}
	if m, err := h.choose(repo.ClassFrequent); m != d {
		t.Errorf("spaces are no new key: %v, %v", m, err)
	}
	h.keys = []string{"age1c"} // opens the daily one, but not what it builds on
	var np *NoParentError
	if _, err := h.choose(repo.ClassFrequent); !errors.As(err, &np) || !strings.Contains(err.Error(), "public keys were replaced") {
		t.Errorf("got %v", err)
	}
}

// A full backup can end after a small one that contains newer data.
func TestOverlappingEnds(t *testing.T) {
	h := newHistory(t)
	at := func(lsn string, began, ended time.Duration) *repo.Manifest {
		m := &repo.Manifest{StartedAt: h.now.Add(began), EndedAt: h.now.Add(ended)}
		m.Postgres.EndLSN = lsn
		return m
	}
	small := at("0/5000000", time.Hour, 61*time.Minute)
	small.ID = repo.NewID(small.StartedAt)
	marks := map[string]bool{markOf(small.ID): true}
	for name, c := range map[string]struct {
		m    *repo.Manifest
		want int
	}{
		"newer data, no overlap":         {at("0/6000000", 0, 59*time.Minute), -1},
		"older data, ended later":        {at("0/4000000", 0, 62*time.Minute), -1},
		"older data, at once":            {at("0/4000000", 0, 61*time.Minute), -1},
		"newer data, at once":            {at("0/6000000", 0, 61*time.Minute), 1},
		"newer data, ended before":       {at("0/6000000", 0, 60*time.Minute), 1},
		"newer data, ended later":        {at("0/6000000", 0, 62*time.Minute), 1},
		"began later, after a roll back": {at("0/4000000", 2*time.Hour, 3*time.Hour), 1},
	} {
		settleEnd(c.m, []*repo.Manifest{small}, marks)
		if got := c.m.EndedAt.Compare(small.EndedAt); got != c.want {
			t.Errorf("%s: got %d, want %d", name, got, c.want)
		}
	}
	// The server was rolled back and doesn't know the other one any more.
	m := at("0/4000000", 0, 62*time.Minute)
	if settleEnd(m, []*repo.Manifest{small}, nil); !m.EndedAt.After(small.EndedAt) {
		t.Error("a lost backup counts as newer")
	}
}
