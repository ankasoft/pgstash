package repo

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"filippo.io/age"

	"github.com/ankasoft/pgstash/internal/crypt"
	"github.com/ankasoft/pgstash/internal/store"
)

// DefaultObjectSize is the largest object pgstash writes. It stays below
// 5 GB, the limit for copying an S3 object in one request.
const DefaultObjectSize = 4 << 30

const maxManifestSize = 16 << 20

// Repo reads and writes backups in a Store.
type Repo struct {
	Store      store.Store
	Prefix     string // empty, or ends with "/"
	ObjectSize int64  // 0 means DefaultObjectSize

	retryDelay time.Duration // for tests
}

func (r *Repo) dir(class, server, id string) string {
	return r.Prefix + class + "/" + server + "/" + id + "/"
}

// Reachable checks that storage answers and accepts our credentials.
func (r *Repo) Reachable(ctx context.Context) error {
	_, err := r.Store.Stat(ctx, r.Prefix+"check/"+NewID(time.Now()))
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	return err
}

// Writer uploads the files of one backup. Nothing is visible to readers until
// Publish succeeds.
type Writer struct {
	r  *Repo
	m  *Manifest
	to []age.Recipient
}

// NewWriter starts a new backup. Files are added to m as they are uploaded.
func (r *Repo) NewWriter(m *Manifest, to []age.Recipient) *Writer {
	return &Writer{r: r, m: m, to: to}
}

// AddFile encrypts src and stores it under the given name.
func (w *Writer) AddFile(ctx context.Context, name string, src io.Reader) (err error) {
	size := w.r.ObjectSize
	if size == 0 {
		size = DefaultObjectSize
	}
	s := &splitter{ctx: ctx, st: w.r.Store, dir: w.r.dir(w.m.Class, w.m.Server, w.m.ID), file: name, max: size}
	defer func() {
		if err != nil {
			s.abort()
		}
	}()
	enc, err := crypt.Encrypt(s, w.to)
	if err != nil {
		return err
	}
	if _, err := io.Copy(enc, src); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	if err := enc.Close(); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	if err := s.finish(); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	w.m.Files = append(w.m.Files, File{Name: name, Objects: s.objects})
	return nil
}

// Publish writes the manifest, which makes the backup exist.
func (w *Writer) Publish(ctx context.Context) error {
	w.m.Format = FormatVersion
	w.m.UploadedAt = time.Now().UTC().Truncate(time.Second)
	if err := w.m.validate(); err != nil {
		return fmt.Errorf("internal error: %w", err)
	}
	b, err := json.MarshalIndent(w.m, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	if err := ctx.Err(); err != nil {
		return err
	}
	key := w.r.dir(w.m.Class, w.m.Server, w.m.ID) + ManifestName
	o, err := w.r.Store.Create(ctx, key)
	if err != nil {
		return err
	}
	if _, err := o.Write(b); err != nil {
		o.Abort()
		return err
	}
	if err := o.Commit(); err != nil {
		return err
	}
	got, err := w.r.readSmall(ctx, key)
	if err != nil {
		return fmt.Errorf("read back manifest: %w", err)
	}
	if !bytes.Equal(got, b) {
		return errors.New("manifest read back from storage differs from what was written")
	}
	return nil
}

// splitter cuts a stream into numbered objects of at most max bytes.
type splitter struct {
	ctx     context.Context
	st      store.Store
	dir     string
	file    string
	max     int64
	cur     store.Writer
	h       hash.Hash
	n       int64
	objects []Object
}

func (s *splitter) Write(p []byte) (int, error) {
	total := len(p)
	for len(p) > 0 {
		if err := s.ctx.Err(); err != nil {
			return total - len(p), err
		}
		if s.cur != nil && s.n == s.max {
			if err := s.finish(); err != nil {
				return total - len(p), err
			}
		}
		if s.cur == nil {
			c, err := s.st.Create(s.ctx, s.dir+objectName(s.file, len(s.objects)))
			if err != nil {
				return total - len(p), err
			}
			s.cur, s.h, s.n = c, sha256.New(), 0
		}
		k := int(min(int64(len(p)), s.max-s.n))
		if _, err := s.cur.Write(p[:k]); err != nil {
			return total - len(p), err
		}
		s.h.Write(p[:k])
		s.n += int64(k)
		p = p[k:]
	}
	return total, nil
}

func (s *splitter) finish() error {
	if s.cur == nil {
		return nil
	}
	if err := s.cur.Commit(); err != nil {
		return err
	}
	s.objects = append(s.objects, Object{Name: objectName(s.file, len(s.objects)), Size: s.n, SHA256: hex.EncodeToString(s.h.Sum(nil))})
	s.cur = nil
	return nil
}

func (s *splitter) abort() {
	if s.cur != nil {
		s.cur.Abort()
	}
}

func (r *Repo) readSmall(ctx context.Context, key string) ([]byte, error) {
	rc, err := r.Store.Open(ctx, key, 0)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	b, err := io.ReadAll(io.LimitReader(rc, maxManifestSize+1))
	if err == nil && len(b) > maxManifestSize {
		err = errors.New("manifest is too large")
	}
	return b, err
}

// BadBackup is a manifest that could not be used.
type BadBackup struct {
	Key string
	Err error
}

// List returns the published backups of a server that can be restored, oldest
// first. Backups with an unreadable manifest or an incomplete chain are reported
// separately so that one bad object can't hide the rest.
func (r *Repo) List(ctx context.Context, server string) ([]*Manifest, []BadBackup, error) {
	if !ValidServerName(server) {
		return nil, nil, fmt.Errorf("invalid server name %q", server)
	}
	var keys []string
	for _, class := range append(slices.Clone(Classes), ClassDump) {
		objs, err := r.Store.List(ctx, r.Prefix+class+"/"+server+"/")
		if err != nil {
			return nil, nil, fmt.Errorf("list backups: %w", err)
		}
		for _, o := range objs {
			if strings.HasSuffix(o.Key, "/"+ManifestName) {
				keys = append(keys, o.Key)
			}
		}
	}
	ms, errs := make([]*Manifest, len(keys)), make([]error, len(keys))
	var wg sync.WaitGroup
	slots := make(chan struct{}, 8)
	for i, key := range keys {
		wg.Add(1)
		slots <- struct{}{}
		go func() {
			defer func() { <-slots; wg.Done() }()
			ms[i], errs[i] = r.load(ctx, key)
		}()
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	var out []*Manifest
	var bad []BadBackup
	byID := map[string]*Manifest{}
	for i, m := range ms {
		if errs[i] == nil && byID[m.ID] != nil {
			errs[i] = errors.New("another backup has the same ID")
		}
		if errs[i] != nil {
			bad = append(bad, BadBackup{keys[i], errs[i]})
			continue
		}
		byID[m.ID] = m
		out = append(out, m)
	}
	usable := out[:0:0]
	for _, m := range out {
		if err := checkChain(byID, m); err != nil {
			bad = append(bad, BadBackup{r.dir(m.Class, m.Server, m.ID) + ManifestName, err})
			continue
		}
		usable = append(usable, m)
	}
	sort.Slice(usable, func(i, j int) bool { return usable[i].ID < usable[j].ID })
	return usable, bad, nil
}

func (r *Repo) load(ctx context.Context, key string) (*Manifest, error) {
	b, err := r.readSmall(ctx, key)
	if err != nil {
		return nil, err
	}
	m, err := ParseManifest(b)
	if err == nil && r.dir(m.Class, m.Server, m.ID)+ManifestName != key {
		err = errors.New("manifest does not belong to this location")
	}
	return m, err
}

// checkChain makes sure that every backup m depends on is there and fits.
func checkChain(byID map[string]*Manifest, m *Manifest) error {
	for i, ref := range m.Ancestors {
		a := byID[ref.ID]
		if a == nil || a.Class != ref.Class {
			return fmt.Errorf("it needs the %s backup %s, which is missing or damaged", ref.Class, ref.ID)
		}
		next := m
		if i+1 < len(m.Ancestors) {
			if next = byID[m.Ancestors[i+1].ID]; next == nil {
				continue // reported in the next round
			}
		}
		if err := Follows(a, next); err != nil {
			return err
		}
	}
	return nil
}

// Follows checks that child can be an incremental backup on top of parent.
func Follows(parent, child *Manifest) error {
	p, c := parent.Postgres, child.Postgres
	ps, err1 := ParseLSN(p.StartLSN)
	cs, err2 := ParseLSN(c.StartLSN)
	if err := errors.Join(err1, err2); err != nil {
		return err
	}
	if !slices.Equal(child.Ancestors, append(slices.Clone(parent.Ancestors), parent.Ref())) ||
		parent.Server != child.Server || p.SystemIdentifier != c.SystemIdentifier || p.Timeline != c.Timeline ||
		p.Major() != c.Major() || p.DataChecksums != c.DataChecksums || cs < ps {
		return fmt.Errorf("backup %s does not follow %s", child.ID, parent.ID)
	}
	return nil
}

// Physical leaves out dumps.
func Physical(ms []*Manifest) []*Manifest {
	return slices.DeleteFunc(slices.Clone(ms), func(m *Manifest) bool { return m.Class == ClassDump })
}

// Chain returns the backups needed to restore m, full backup first and m last.
func Chain(ms []*Manifest, m *Manifest) ([]*Manifest, error) {
	byID := map[string]*Manifest{}
	for _, x := range ms {
		byID[x.ID] = x
	}
	if err := checkChain(byID, m); err != nil {
		return nil, err
	}
	var out []*Manifest
	for _, a := range m.Ancestors {
		out = append(out, byID[a.ID])
	}
	return append(out, m), nil
}

// CheckObjects verifies that every object of a backup exists with the right
// size, without downloading it.
func (r *Repo) CheckObjects(ctx context.Context, m *Manifest) error {
	for _, f := range m.Files {
		for _, o := range f.Objects {
			got, err := r.Store.Stat(ctx, r.dir(m.Class, m.Server, m.ID)+o.Name)
			if err != nil {
				return fmt.Errorf("%s: %w", o.Name, err)
			}
			if got.Size != o.Size {
				return fmt.Errorf("%s has %d bytes in storage, the manifest says %d", o.Name, got.Size, o.Size)
			}
		}
	}
	return nil
}

// ReadFile decrypts one file of a backup into fn. It returns an error if any
// byte was missing or changed, even if fn stopped reading early. Whatever fn
// produced must be thrown away unless ReadFile returns nil.
func (r *Repo) ReadFile(ctx context.Context, m *Manifest, name string, ids []age.Identity, fn func(io.Reader) error) error {
	f := m.File(name)
	if f == nil {
		return fmt.Errorf("backup has no file %s", name)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	src := &joinReader{ctx: ctx, r: r, dir: r.dir(m.Class, m.Server, m.ID), objects: f.Objects}
	defer src.close()
	plain, err := crypt.Decrypt(src, ids)
	if err != nil {
		// Damage in the first object can look like a wrong key. If storage
		// reported a problem, that is the real cause.
		if src.err != nil && src.err != io.EOF {
			err = src.err
		} else if herr := src.verifyCurrent(); herr != nil {
			err = herr
		}
		return fmt.Errorf("%s: %w", name, err)
	}
	if err := fn(plain); err != nil {
		if src.err != nil && src.err != io.EOF {
			err = src.err
		}
		return fmt.Errorf("%s: %w", name, err)
	}
	// Read to the end: age checks its final chunk there, and the last object's
	// hash is only complete at that point.
	if _, err := io.Copy(io.Discard, plain); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}

const (
	maxResumes  = 8
	stallLimit  = 2 * time.Minute
	resumeDelay = 2 * time.Second
)

// joinReader reads the objects of a file one after another, checks each hash,
// and resumes a broken download where it stopped.
type joinReader struct {
	ctx     context.Context
	r       *Repo
	dir     string
	objects []Object
	i       int
	off     int64
	h       hash.Hash
	rc      io.ReadCloser
	stop    context.CancelFunc
	resumes int
	err     error
}

func (j *joinReader) Read(p []byte) (int, error) {
	if j.err != nil {
		return 0, j.err
	}
	n, err := j.read(p)
	j.err = err
	return n, err
}

func (j *joinReader) read(p []byte) (int, error) {
	for {
		if j.i == len(j.objects) {
			return 0, io.EOF
		}
		o := j.objects[j.i]
		if j.h == nil {
			j.h, j.off, j.resumes = sha256.New(), 0, 0
		}
		if j.off == o.Size {
			j.close()
			if got := hex.EncodeToString(j.h.Sum(nil)); got != o.SHA256 {
				return 0, fmt.Errorf("%s is damaged: its SHA-256 does not match the manifest", o.Name)
			}
			j.h = nil
			j.i++
			continue
		}
		if j.rc == nil {
			ctx, cancel := context.WithCancel(j.ctx)
			rc, err := j.r.Store.Open(ctx, j.dir+o.Name, j.off)
			if err != nil {
				cancel()
				if errors.Is(err, store.ErrNotFound) {
					return 0, fmt.Errorf("%s is missing from storage", o.Name)
				}
				if err := j.retry(o, err); err != nil {
					return 0, err
				}
				continue
			}
			j.rc, j.stop = rc, cancel
		}
		if int64(len(p)) > o.Size-j.off {
			p = p[:o.Size-j.off]
		}
		stop := j.stop
		t := time.AfterFunc(stallLimit, func() { stop() })
		n, err := j.rc.Read(p)
		t.Stop()
		if n > 0 {
			j.h.Write(p[:n])
			j.off += int64(n)
			j.resumes = 0
			return n, nil // a read error will show up again on the next call
		}
		if err != nil {
			j.close()
			if err == io.EOF {
				err = fmt.Errorf("storage returned only %d of %d bytes", j.off, o.Size)
			}
			if err := j.retry(o, err); err != nil {
				return 0, err
			}
		}
	}
}

func (j *joinReader) retry(o Object, cause error) error {
	if err := j.ctx.Err(); err != nil {
		return err
	}
	j.resumes++
	if j.resumes > maxResumes {
		return fmt.Errorf("download %s: %w", o.Name, cause)
	}
	d := j.r.retryDelay
	if d == 0 {
		d = resumeDelay
	}
	select {
	case <-j.ctx.Done():
		return j.ctx.Err()
	case <-time.After(d * time.Duration(j.resumes)):
		return nil
	}
}

// verifyCurrent reads the rest of the current object to check its hash.
func (j *joinReader) verifyCurrent() error {
	i := j.i
	buf := make([]byte, 64<<10)
	for j.i == i {
		if _, err := j.Read(buf); err == io.EOF {
			return nil
		} else if err != nil {
			return err
		}
	}
	return nil
}

func (j *joinReader) close() {
	if j.rc != nil {
		j.rc.Close()
		j.stop()
		j.rc = nil
	}
}
