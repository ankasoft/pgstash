package repo

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ankasoft/pgstash/internal/store"
)

// BadBackup is a published backup that can't be restored.
type BadBackup struct {
	Key string
	Err error
}

// UnreadError means that a manifest could not be downloaded, so nothing is known about
// that backup.
type UnreadError struct{ Err error }

func (e *UnreadError) Error() string { return e.Err.Error() }
func (e *UnreadError) Unwrap() error { return e.Err }

// Location returns the class and ID in the key of a bad backup.
func (b BadBackup) Location() (class, id string, ok bool) {
	p := strings.Split(b.Key, "/")
	if len(p) < 4 || !ValidID(p[len(p)-2]) {
		return "", "", false
	}
	return p[len(p)-4], p[len(p)-2], true
}

// Scan is everything storage holds for one server.
type Scan struct {
	Usable []*Manifest // oldest first
	// Broken backups have a valid manifest, but need one that is missing.
	Broken []*Manifest
	// Bad says why each broken backup and each unusable manifest is bad.
	Bad []BadBackup
	// Unread is true if the manifest of a physical backup could not be read or
	// understood. It may need other backups, so none can be deleted safely.
	Unread bool

	// Stored says when the newest object of each location was stored, and Clock
	// is the newest of these times. Both come from the storage service, so a
	// wrong clock on this machine can't make a backup look old.
	Stored map[Ref]time.Time
	Clock  time.Time

	objects map[Ref][]store.Object
	ended   map[Ref]time.Time // by the clock of the database server
}

// Servers returns the names of all servers that have something in storage.
func (r *Repo) Servers(ctx context.Context) ([]string, error) {
	var out []string
	for _, class := range append(slices.Clone(Classes), ClassDump) {
		names, err := r.Store.Folders(ctx, r.Prefix+class+"/")
		if err != nil {
			return nil, err
		}
		for _, n := range names {
			if ValidServerName(n) && !slices.Contains(out, n) {
				out = append(out, n)
			}
		}
	}
	slices.Sort(out)
	return out, nil
}

// List returns the published backups of a server that can be restored, oldest
// first. Backups with an unreadable manifest or an incomplete chain are reported
// separately so that one bad object can't hide the rest.
func (r *Repo) List(ctx context.Context, server string) ([]*Manifest, []BadBackup, error) {
	s, err := r.Scan(ctx, server)
	if err != nil {
		return nil, nil, err
	}
	return s.Usable, s.Bad, nil
}

// Scan reads all manifests of a server.
func (r *Repo) Scan(ctx context.Context, server string) (*Scan, error) {
	if !ValidServerName(server) {
		return nil, fmt.Errorf("invalid server name %q", server)
	}
	s := &Scan{objects: map[Ref][]store.Object{}, Stored: map[Ref]time.Time{}, ended: map[Ref]time.Time{}}
	type manifest struct {
		ref  Ref
		key  string
		size int64
	}
	var found []manifest
	for _, class := range append(slices.Clone(Classes), ClassDump) {
		root := r.root(class, server)
		objs, err := r.Store.List(ctx, root)
		if err != nil {
			return nil, fmt.Errorf("list backups: %w", err)
		}
		for _, o := range objs {
			id, name, ok := strings.Cut(strings.TrimPrefix(o.Key, root), "/")
			if !ok || !ValidID(id) {
				continue // not ours
			}
			ref := Ref{class, id}
			s.objects[ref] = append(s.objects[ref], o)
			if o.Modified.After(s.Stored[ref]) {
				s.Stored[ref] = o.Modified
			}
			if o.Modified.After(s.Clock) {
				s.Clock = o.Modified
			}
			if name == ManifestName {
				found = append(found, manifest{ref, o.Key, o.Size})
			}
		}
	}
	ms, errs := make([]*Manifest, len(found)), make([]error, len(found))
	var wg sync.WaitGroup
	slots := make(chan struct{}, 8)
	for i, f := range found {
		wg.Add(1)
		slots <- struct{}{}
		go func() {
			defer func() { <-slots; wg.Done() }()
			ms[i], errs[i] = r.load(ctx, f.ref, f.key, f.size)
		}()
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	byID, known := map[string]*Manifest{}, map[string]*Manifest{}
	unread := map[Ref]bool{}
	var good []*Manifest
	for i, m := range ms {
		if errs[i] == nil && known[m.ID] != nil {
			errs[i] = errors.New("another backup has the same ID")
		}
		if errs[i] != nil {
			s.Unread = s.Unread || found[i].ref.Class != ClassDump
			s.Bad = append(s.Bad, BadBackup{found[i].key, errs[i]})
			var u *UnreadError
			unread[found[i].ref] = errors.As(errs[i], &u)
			continue
		}
		known[m.ID] = m
		s.ended[m.Ref()] = m.EndedAt
		err := complete(m, s.objects[found[i].ref])
		if err != nil {
			// If it was published while we were listing, we may have seen its
			// manifest but not the objects before it.
			objs, lerr := r.Store.List(ctx, r.dir(m.Class, m.Server, m.ID))
			if lerr != nil {
				return nil, fmt.Errorf("list backups: %w", lerr)
			}
			err = complete(m, objs)
		}
		if err != nil {
			s.Broken = append(s.Broken, m)
			s.Bad = append(s.Bad, BadBackup{found[i].key, err})
			continue
		}
		byID[m.ID] = m
		good = append(good, m)
	}
	for _, m := range good {
		if err := checkChain(byID, m); err != nil {
			if slices.ContainsFunc(m.Ancestors, func(a Ref) bool { return unread[a] }) {
				err = &UnreadError{err}
			}
			s.Broken = append(s.Broken, m)
			s.Bad = append(s.Bad, BadBackup{r.dir(m.Class, m.Server, m.ID) + ManifestName, err})
			continue
		}
		s.Usable = append(s.Usable, m)
	}
	slices.SortFunc(s.Usable, func(a, b *Manifest) int { return s.Compare(a.Ref(), b.Ref()) })
	r.cleanCache(server, known)
	return s, nil
}

// Compare puts backups in the order of the data they contain, which is as new as the end
// of the backup. Small ones can begin after a full one and end before it.
func (s *Scan) Compare(a, b Ref) int {
	return cmp.Or(s.asOf(a).Compare(s.asOf(b)), strings.Compare(a.ID, b.ID))
}

// skew is how much the clocks of the database server and of storage may differ.
const skew = time.Minute

// asOf returns when a backup ended. If the clock was ahead then, it is when storage
// received the backup. If the end isn't known, it is the latest that is possible.
func (s *Scan) asOf(ref Ref) time.Time {
	t, stored := s.ended[ref], s.Stored[ref]
	if t.IsZero() {
		return stored.Add(skew)
	}
	if t.After(stored.Add(skew)) {
		return stored
	}
	return t
}

// complete checks that a backup has all its objects, from a list of them.
func complete(m *Manifest, objs []store.Object) error {
	size := map[string]int64{}
	for _, o := range objs {
		size[path.Base(o.Key)] = o.Size
	}
	for _, f := range m.Files {
		for _, o := range f.Objects {
			got, ok := size[o.Name]
			if !ok {
				return fmt.Errorf("%s is missing from storage", o.Name)
			}
			if got != o.Size {
				return fmt.Errorf("%s has %d bytes in storage, the manifest says %d", o.Name, got, o.Size)
			}
		}
	}
	return nil
}

func (r *Repo) cacheFile(server, id string) string {
	return filepath.Join(r.CacheDir, server, "cache", id+".json")
}

func (r *Repo) load(ctx context.Context, ref Ref, key string, size int64) (*Manifest, error) {
	server := strings.Split(strings.TrimPrefix(key, r.Prefix), "/")[1]
	parse := func(b []byte) (*Manifest, error) {
		m, err := ParseManifest(b)
		if err == nil && r.dir(m.Class, m.Server, m.ID)+ManifestName != key {
			err = errors.New("manifest does not belong to this location")
		}
		return m, err
	}
	if r.CacheDir != "" {
		if b, err := os.ReadFile(r.cacheFile(server, ref.ID)); err == nil && int64(len(b)) == size {
			if m, err := parse(b); err == nil {
				return m, nil
			}
		}
	}
	b, err := r.readSmall(ctx, key)
	if errors.Is(err, errTooLarge) {
		return nil, err
	}
	if err != nil {
		return nil, &UnreadError{err}
	}
	m, err := parse(b)
	if err == nil && r.CacheDir != "" {
		// Only a shortcut: a failure here costs nothing but a download.
		f := r.cacheFile(server, ref.ID)
		if os.MkdirAll(filepath.Dir(f), 0o700) == nil && os.WriteFile(f+".tmp", b, 0o600) == nil {
			os.Rename(f+".tmp", f)
		}
	}
	return m, err
}

func (r *Repo) cleanCache(server string, keep map[string]*Manifest) {
	if r.CacheDir == "" {
		return
	}
	dir := filepath.Dir(r.cacheFile(server, "x"))
	es, _ := os.ReadDir(dir)
	for _, e := range es {
		if id, _ := strings.CutSuffix(e.Name(), ".json"); ValidID(id) && keep[id] == nil {
			os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

// Unpublished returns the locations that hold objects but no manifest: uploads
// that failed or are still running, and deletions that were interrupted.
func (s *Scan) Unpublished() []Ref {
	var out []Ref
	for ref, objs := range s.objects {
		if !slices.ContainsFunc(objs, isManifest) {
			out = append(out, ref)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func isManifest(o store.Object) bool { return strings.HasSuffix(o.Key, "/"+ManifestName) }

// Delete removes everything found at a location. The manifest goes first:
// without it the backup no longer exists, and an interrupted deletion can't
// leave one that looks complete.
func (r *Repo) Delete(ctx context.Context, s *Scan, ref Ref) error {
	objs := slices.Clone(s.objects[ref])
	sort.SliceStable(objs, func(i, j int) bool { return isManifest(objs[i]) && !isManifest(objs[j]) })
	for _, o := range objs {
		if err := r.Store.Delete(ctx, o.Key); err != nil {
			return err
		}
	}
	return nil
}
