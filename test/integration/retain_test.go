//go:build integration

package integration

import (
	"log/slog"
	"strings"
	"testing"
	"time"

	"filippo.io/age"

	"github.com/ankasoft/pgstash/internal/repo"
	"github.com/ankasoft/pgstash/internal/retain"
	"github.com/ankasoft/pgstash/internal/store"
)

// Deleting old backups relies on the times that storage reports, and on what is
// gone after a deletion.
func TestDeleteBackups(t *testing.T) {
	t.Parallel()
	deleteBackups(t, testStore(), "retain/")
}

func TestExternalDeleteBackups(t *testing.T) {
	t.Parallel()
	st := store.NewS3(external(t))
	prefix := "retain-" + repo.NewID(time.Now()) + "/"
	t.Cleanup(func() { emptyPrefix(t, st, prefix) })
	deleteBackups(t, st, prefix)
}

func deleteBackups(t *testing.T, st store.Store, prefix string) {
	ctx := t.Context()
	r := &repo.Repo{Store: st, Prefix: prefix, CacheDir: t.TempDir()}
	key, _ := age.GenerateX25519Identity()
	publish := func(parent *repo.Manifest, class string) *repo.Manifest {
		t.Helper()
		// This machine's clock is wrong by years. Only storage's may count.
		at := time.Now().AddDate(-3, 0, 0).UTC().Truncate(time.Second)
		m := &repo.Manifest{ID: repo.NewID(at), Server: "prod", Class: class, StartedAt: at, EndedAt: at}
		m.Encryption.Scheme = "age"
		m.Postgres = repo.Postgres{VersionNum: 180001, SystemIdentifier: "1", Timeline: 1, StartLSN: "0/1", EndLSN: "0/1"}
		if parent != nil {
			m.Ancestors = []repo.Ref{parent.Ref()}
		}
		w := r.NewWriter(m, []age.Recipient{key.Recipient()})
		if err := w.AddFile(ctx, "base.tar", strings.NewReader("x")); err != nil {
			t.Fatal(err)
		}
		if err := w.Publish(ctx); err != nil {
			t.Fatal(err)
		}
		return m
	}
	scan := func(usable, broken int) *repo.Scan {
		t.Helper()
		s, err := r.Scan(ctx, "prod")
		if err != nil {
			t.Fatal(err)
		}
		if len(s.Usable) != usable || len(s.Broken) != broken || s.Unread {
			t.Errorf("%d usable, want %d; bad: %v", len(s.Usable), usable, s.Bad)
		}
		return s
	}
	full := publish(nil, repo.ClassFull)
	daily := publish(full, repo.ClassDaily)
	s := scan(2, 0)
	for what, at := range map[string]time.Time{"the newest object": s.Clock, "the full backup": s.Stored[full.Ref()], "the daily backup": s.Stored[daily.Ref()]} {
		if d := time.Since(at).Abs(); d > 2*time.Minute {
			t.Errorf("%s was stored at %s, that is %s off", what, at, d)
		}
	}
	log := slog.New(slog.DiscardHandler)
	policy := retain.Policy{repo.ClassFull: time.Nanosecond, repo.ClassDaily: time.Nanosecond}
	if res, err := retain.Apply(ctx, r, "prod", policy, nil, false, log); err != nil || res != (retain.Result{}) {
		t.Errorf("deleted something new: %+v, %v", res, err)
	}

	release, err := r.Pin(ctx, daily)
	if err != nil {
		t.Fatal(err)
	}
	if ids, old, err := r.Pinned(ctx, "prod", s.Clock); err != nil || !ids[daily.ID] || len(old) != 0 {
		t.Errorf("pinned %v, old %v, %v", ids, old, err)
	}
	release()
	if ids, _, err := r.Pinned(ctx, "prod", s.Clock); err != nil || len(ids) != 0 {
		t.Errorf("still pinned: %v, %v", ids, err)
	}
	if err := r.Delete(ctx, s, full.Ref()); err != nil {
		t.Fatal(err)
	}
	scan(0, 1)
	if err := r.Delete(ctx, s, daily.Ref()); err != nil {
		t.Fatal(err)
	}
	scan(0, 0)
	if left, err := st.List(ctx, prefix); err != nil || len(left) != 0 {
		t.Errorf("left in storage: %v, %v", left, err)
	}
}
