package check

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/ankasoft/pgstash/internal/repo"
	"github.com/ankasoft/pgstash/internal/store"
)

type offline struct{ store.Store }

func (offline) Delete(context.Context, string) error { return errors.New("connection reset") }

func TestLocks(t *testing.T) {
	r := &repo.Repo{Store: store.NewMemory()}
	locked, open, err := Locks(t.Context(), r, "prod")
	if err != nil || len(locked) > 0 || !slices.Equal(open, []string{"full", "daily", "hourly4", "frequent", "dump"}) {
		t.Errorf("got %v, %v, %v", locked, open, err)
	}
	if n := LockNote(locked, open); !strings.HasPrefix(n, "none") {
		t.Error(n)
	}
	r.Store = offline{r.Store}
	if locked, _, err := Locks(t.Context(), r, "prod"); err == nil {
		t.Errorf("a broken connection counts as protection: %v", locked)
	}
}

func TestStorage(t *testing.T) {
	m := store.NewMemory()
	if note, err := Storage(t.Context(), &repo.Repo{Store: m, Prefix: "x/"}); note != "" || err != nil {
		t.Error(note, err)
	}
	if left, _ := m.List(t.Context(), ""); len(left) > 0 {
		t.Errorf("left behind: %v", left)
	}
}
