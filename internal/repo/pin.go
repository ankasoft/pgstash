package repo

import (
	"context"
	"io"
	"strings"
	"time"

	"github.com/ankasoft/pgstash/internal/store"
)

// A pin is a small object that says a backup is being restored. The restore may
// run on any machine, so storage is the only place where the machine that deletes
// old backups can learn about it.

// maxPin is how long a pin counts. The restore may have died without removing it.
const maxPin = 3 * 24 * time.Hour

func (r *Repo) pins(server string) string { return r.Prefix + "restoring/" + server + "/" }

const renewPin = 12 * time.Hour

// Pin protects a backup from being deleted until release is called.
func (r *Repo) Pin(ctx context.Context, m *Manifest) (release func(), err error) {
	key, err := r.pin(ctx, m)
	if err != nil {
		return nil, err
	}
	// It may have been deleted just before.
	if _, err := r.Store.Stat(ctx, r.dir(m.Class, m.Server, m.ID)+ManifestName); err != nil {
		r.unpin(ctx, key)
		return nil, err
	}
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		t := time.NewTicker(renewPin)
		defer t.Stop()
		for {
			select {
			case <-stop:
				r.unpin(ctx, key)
				return
			case <-t.C:
				if next, err := r.pin(ctx, m); err == nil {
					r.unpin(ctx, key)
					key = next
				}
			}
		}
	}()
	return func() { close(stop); <-stopped }, nil
}

func (r *Repo) pin(ctx context.Context, m *Manifest) (key string, err error) {
	key = r.pins(m.Server) + m.ID + "/" + NewID(time.Now())
	w, err := r.Store.Create(ctx, key)
	if err != nil {
		return "", err
	}
	if _, err := io.WriteString(w, "This backup is being restored.\n"); err != nil {
		w.Abort()
		return "", err
	}
	return key, w.Commit()
}

func (r *Repo) unpin(ctx context.Context, key string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	r.Store.Delete(ctx, key)
}

// Pinned returns the IDs of the backups that are being restored, and the pins
// that are too old to count. now is the storage service's time.
func (r *Repo) Pinned(ctx context.Context, server string, now time.Time) (ids map[string]bool, old []store.Object, err error) {
	objs, err := r.Store.List(ctx, r.pins(server))
	if err != nil {
		return nil, nil, err
	}
	ids = map[string]bool{}
	for _, o := range objs {
		id, _, _ := strings.Cut(strings.TrimPrefix(o.Key, r.pins(server)), "/")
		if now.Sub(o.Modified) > maxPin {
			old = append(old, o)
		} else {
			ids[id] = true
		}
	}
	return ids, old, nil
}
