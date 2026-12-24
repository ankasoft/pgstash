// Package backup takes a physical backup and uploads it.
package backup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"filippo.io/age"

	"github.com/ankasoft/pgstash/internal/config"
	"github.com/ankasoft/pgstash/internal/crypt"
	"github.com/ankasoft/pgstash/internal/fsutil"
	"github.com/ankasoft/pgstash/internal/pg"
	"github.com/ankasoft/pgstash/internal/repo"
	"github.com/ankasoft/pgstash/internal/retain"
	"github.com/ankasoft/pgstash/internal/state"
)

// Names of the files in a physical backup. The names of the archives go on with
// the extension of their compression.
const (
	FileBase     = "base.tar"
	FileWAL      = "pg_wal.tar"
	FileManifest = manifestFile + ".zst"

	// FileSettings holds configuration files from outside the data directory. Most
	// backups have none.
	FileSettings = "config.tar.zst"

	manifestFile = "backup_manifest"
)

// ErrRunning means another backup of the same server is in progress.
var ErrRunning = errors.New("another backup of this server is already running")

// Target is a configured server together with the way to reach it.
type Target struct {
	Server    *config.Server
	Runner    pg.Runner
	Conn      pg.Conn
	Container *pg.Container // nil for a native install
}

// NewTarget prepares access to a configured server.
func NewTarget(ctx context.Context, c *config.Config, s *config.Server) (*Target, error) {
	t := &Target{Server: s, Conn: pg.Conn{Host: s.Host, Port: s.Port, User: s.User, Database: s.Database, PasswordFile: s.PasswordFile}}
	if s.DockerContainer == "" {
		t.Runner = &pg.Native{BinDir: s.BinDir, WorkDir: filepath.Join(c.SpoolDir, s.Name)}
		return t, nil
	}
	ct, err := pg.InspectContainer(ctx, s.DockerContainer)
	if err != nil {
		return nil, err
	}
	t.Container = ct
	t.Runner = &pg.Docker{
		Image: ct.ImageID, Network: "container:" + ct.ID, CPUs: s.CPUs, Memory: s.Memory,
		Scope: "backup:" + filepath.Join(c.SpoolDir, s.Name),
	}
	return t, nil
}

// extensions that pg_basebackup gives to compressed archives.
var extensions = map[string]string{"zstd": ".zst", "gzip": ".gz", "lz4": ".lz4", "none": ""}

// spoolNames returns the archives that pg_basebackup writes.
func spoolNames(compression string) (base, wal string) {
	method, _, _ := strings.Cut(compression, ":")
	base, wal = FileBase+extensions[method], FileWAL
	if method == "gzip" { // the only method it uses for WAL as well
		wal += extensions[method]
	}
	return base, wal
}

// Session holds a server's lock while backups of it are taken. Small ones may be read
// and uploaded while a full one is, but only one at a time.
type Session struct {
	State *state.State

	cfg     *config.Config
	server  *config.Server
	repo    *repo.Repo
	to      []age.Recipient
	version string
	log     *slog.Logger
	dir     string // the server's own directory below spool_dir
	lock    *os.File

	// book is held while a backup looks at the others and at the marker, and until it
	// has acted on that.
	book  sync.Mutex
	reads int // how many programs may be reading from the server. book protects it
	// servers says when the server that a backup is from was started, by backup ID. It has
	// only backups for which we know that this server was not rolled back until their end.
	// book protects it.
	servers map[string]string

	mu     sync.Mutex
	active []*repo.Manifest // read, but not published yet
	recent []*repo.Manifest // published in this session
}

// Dir is where everything about a server is kept on this machine.
func Dir(c *config.Config, s *config.Server) string { return filepath.Join(c.SpoolDir, s.Name) }

// Open locks a server. It returns ErrRunning if another process has the lock.
func Open(c *config.Config, s *config.Server, version string, log *slog.Logger) (_ *Session, err error) {
	to, err := crypt.ParseRecipients(c.Encryption.PublicKeys)
	if err != nil {
		return nil, err
	}
	r, err := c.Repo()
	if err != nil {
		return nil, err
	}
	dir := Dir(c, s)
	if err := os.MkdirAll(filepath.Join(dir, parentsDir), 0o700); err != nil {
		return nil, err
	}
	if dir, err = filepath.EvalSymlinks(dir); err != nil {
		return nil, err
	}
	c.SpoolDir = filepath.Dir(dir) // one spelling, so leftovers are always found
	r.CacheDir = c.SpoolDir
	lock, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := fsutil.Lock(lock); err != nil {
		lock.Close()
		if errors.Is(err, fsutil.ErrLocked) {
			err = ErrRunning
		}
		return nil, err
	}
	return &Session{State: state.Load(dir), cfg: c, server: s, repo: r, to: to, version: version, log: log, dir: dir, lock: lock, servers: map[string]string{}}, nil
}

// Close releases the lock. No upload may be running.
func (x *Session) Close() { x.lock.Close() }

// Learn fills in the state from storage if this machine has none.
func (x *Session) Learn(ctx context.Context) error {
	if x.State.Known {
		return nil
	}
	ms, _, err := x.repo.List(ctx, x.server.Name)
	if err != nil {
		return fmt.Errorf("storage: %w", err)
	}
	return x.State.Rebuild(ms)
}

func (x *Session) uploading() []*repo.Manifest {
	x.mu.Lock()
	defer x.mu.Unlock()
	return slices.Clone(x.active)
}

// since returns what is being uploaded now, and all published backups, if published
// was right some time ago. Nobody else publishes any, because we have the lock.
func (x *Session) since(published []*repo.Manifest) (uploading, all []*repo.Manifest) {
	x.mu.Lock()
	defer x.mu.Unlock()
	return slices.Clone(x.active), append(slices.Clone(published), x.recent...)
}

// newFull reports whether this session published a full backup that is not in the list.
func (x *Session) newFull(published []*repo.Manifest) bool {
	x.mu.Lock()
	defer x.mu.Unlock()
	return slices.ContainsFunc(x.recent, func(m *repo.Manifest) bool {
		return m.Class == repo.ClassFull && !slices.ContainsFunc(published, func(p *repo.Manifest) bool { return p.ID == m.ID })
	})
}

// Prune deletes backups that are no longer needed.
func (x *Session) Prune(ctx context.Context, dryRun bool) (retain.Result, error) {
	var ids []string
	for _, m := range x.uploading() {
		ids = append(ids, m.ID)
	}
	res, err := retain.Apply(ctx, x.repo, x.server.Name, x.server.Retention(), ids, dryRun, x.log)
	if err == nil && !dryRun {
		err = x.State.Change(func() { x.State.Pruned = time.Now() })
	}
	return res, err
}

// job is what every kind of backup starts with.
type job struct {
	t    *Target
	info *pg.Info
	m    *repo.Manifest
}

// begin cleans up after a run that died, and asks the server about itself. The caller
// holds book, and calls end when nothing reads from the server any more.
func (x *Session) begin(ctx context.Context, class string) (*job, error) {
	t, err := NewTarget(ctx, x.cfg, x.server)
	if err != nil {
		return nil, err
	}
	if class == repo.ClassDump {
		t.Conn.User = x.server.DumpUser
	}
	if x.reads == 0 {
		// We hold the lock and nothing else is reading, so any program still running
		// and any directory without an upload belongs to a run that died.
		if err := t.Runner.Reap(ctx); err != nil {
			return nil, err
		}
		if err := removeLeftovers(x.dir, x.uploading(), x.log); err != nil {
			return nil, err
		}
	}
	info, err := pg.Probe(ctx, t.Runner, t.Conn)
	if err != nil {
		return nil, err
	}
	if x.reads > 0 {
		if err := info.Beside(); err != nil {
			return nil, err
		}
	}
	x.reads++
	started := time.Now().UTC().Truncate(time.Second)
	m := &repo.Manifest{
		ToolVersion: x.version, ID: repo.NewID(started), Server: x.server.Name, Class: class, StartedAt: started,
		Encryption: repo.Encryption{Scheme: "age", Recipients: x.cfg.Encryption.PublicKeys},
		Postgres: repo.Postgres{
			Version: info.Version, VersionNum: info.VersionNum, SystemIdentifier: info.SystemIdentifier,
			DataChecksums: info.DataChecksums, Superuser: info.Superuser, Arch: runtime.GOARCH,
		},
	}
	if t.Container != nil {
		m.Postgres.Image, m.Postgres.ImageDigest, m.Postgres.Arch = t.Container.ImageName, t.Container.ImageDigest, t.Container.Arch
	}
	return &job{t: t, info: info, m: m}, nil
}

// end says that nothing of a job reads from the server any more. The caller holds book.
func (x *Session) end() { x.reads-- }

// reading notes that the server is about to do real work.
func (x *Session) reading(class string) error {
	return x.State.Started(class, time.Now())
}

func (x *Session) published(m *repo.Manifest) {
	x.mu.Lock()
	x.recent = append(x.recent, m)
	x.mu.Unlock()
	if err := x.State.Add(m); err != nil {
		x.log.Warn("could not save the state", "error", err)
	}
	x.log.Info("backup published", "class", m.Class, "id", m.ID, "size", fsutil.Size(m.StoredBytes()), "took", time.Since(m.StartedAt).Round(time.Second))
}

// Take takes a backup and publishes it.
func (x *Session) Take(ctx context.Context, class string) (*repo.Manifest, error) {
	if class == repo.ClassDump {
		return x.dump(ctx)
	}
	u, err := x.Read(ctx, class)
	if err != nil {
		return nil, err
	}
	return u.m, u.Publish(ctx)
}

// Upload is a physical backup that was read into the spool directory.
type Upload struct {
	x    *Session
	m    *repo.Manifest
	work string
	conf []byte // a tar archive, or nil
}

// Manifest describes the backup.
func (u *Upload) Manifest() *repo.Manifest { return u.m }

// plan is what a backup needs to know before it reads anything.
type plan struct {
	*job
	parent    *repo.Manifest // nil for a full backup
	published []*repo.Manifest
}

// plan decides what a backup builds on. The caller holds book, and calls end later.
func (x *Session) plan(ctx context.Context, class string) (_ *plan, err error) {
	j, err := x.begin(ctx, class)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			x.end()
		}
	}()
	s, info, m := x.server, j.info, j.m
	if err := info.Supported(); err != nil {
		return nil, err
	}
	// Before the listing: an upload that ends in between is then in one of them.
	uploading := x.uploading()
	// Find out about unreachable storage before putting load on the server.
	all, bad, err := x.repo.List(ctx, s.Name)
	if err != nil {
		return nil, fmt.Errorf("storage: %w", err)
	}
	for _, b := range bad {
		x.log.Warn("a stored backup can't be used", "key", b.Key, "error", b.Err)
	}
	published := repo.Physical(all)
	marks := marked(info.Slots, s.Name)
	if err := pruneParents(x.dir, append(newestOfEach(published, marks), uploading...)); err != nil {
		x.log.Warn("could not remove old files", "error", err)
	}
	var parent *repo.Manifest
	if class != repo.ClassFull {
		if parent, err = chooseParent(x.dir, class, published, info, s.Name, m.Encryption.Recipients, time.Now()); err != nil {
			var np *NoParentError
			if errors.As(err, &np) {
				x.State.Change(func() {
					// A full one that was published after the listing solves it.
					if !x.newFull(published) {
						x.State.NeedsFull = np.Reason
					}
				})
			}
			return nil, err
		}
	}
	if n := len(published); n > 0 && len(marks) > 0 && !marks[markOf(published[n-1].ID)] {
		x.log.Warn("the newest backup is not part of this server's history. Either the server was rolled back, or another one stores its backups under the same name", "id", published[n-1].ID)
	}
	return &plan{j, parent, published}, nil
}

// Read reads a physical backup from the server. The caller must publish it.
func (x *Session) Read(ctx context.Context, class string) (_ *Upload, err error) {
	x.book.Lock()
	j, err := x.plan(ctx, class)
	x.book.Unlock()
	if err != nil {
		return nil, err
	}
	read := false
	defer func() {
		if !read {
			x.book.Lock()
			defer x.book.Unlock()
			x.end()
		}
	}()
	s, info, m, parent := x.server, j.info, j.m, j.parent

	u := &Upload{x: x, m: m, work: filepath.Join(x.dir, m.ID)}
	if err := os.Mkdir(u.work, 0o700); err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			os.RemoveAll(u.work)
		}
	}()

	parentManifest := ""
	if parent != nil {
		m.Ancestors = append(slices.Clone(parent.Ancestors), parent.Ref())
		parentManifest = parentFile(x.dir, parent.ID)
	}
	if err := x.reading(class); err != nil {
		return nil, err
	}
	x.log.Info("reading from PostgreSQL", "version", info.Version, "class", class, "id", m.ID)
	if err := baseBackup(ctx, j.t, u.work, parentManifest); err != nil {
		return nil, err
	}
	m.EndedAt = time.Now().UTC().Truncate(time.Millisecond)
	base, wal := spoolNames(s.Compression)
	bm, err := checkSpool(u.work, base, wal)
	if err != nil {
		return nil, err
	}
	m.Postgres.SystemIdentifier, m.Postgres.Timeline = bm.SystemIdentifier, bm.Timeline
	m.Postgres.StartLSN, m.Postgres.EndLSN, m.Postgres.RestoredBytes = bm.StartLSN, bm.EndLSN, bm.TotalBytes
	if m.Postgres.ManifestSHA256, err = hashFile(filepath.Join(u.work, manifestFile)); err != nil {
		return nil, err
	}
	if parent != nil {
		if err := repo.Follows(parent, m); err != nil {
			return nil, err
		}
	}
	conf := ReadSettings(ctx, j.t, info, bm)
	u.conf = conf.Tar
	// Other backups may have been taken since this one began, maybe for hours.
	x.book.Lock()
	defer x.book.Unlock()
	x.end()
	read = true
	uploading, published := x.since(j.published)
	x.note(notes(info, bm, conf))
	before, markErr := writeMarker(ctx, j.t, info, m, uploading, published)
	if parent != nil && !before[markOf(parent.ID)] {
		return nil, errors.Join(errors.New("the server no longer has its record of the parent backup. It may have been rolled back during this backup, so the result can't be trusted"), markErr)
	}
	if markErr == nil {
		var same []*repo.Manifest
		for _, o := range append(slices.Clone(uploading), published...) {
			if x.servers[o.ID] == info.StartTime {
				same = append(same, o)
			}
		}
		settleEnd(m, same)
		x.servers[m.ID] = info.StartTime
	} else {
		x.log.Warn("incremental backups can't build on this one, because its marker could not be stored on the server", "error", markErr)
	}
	x.log.Info("read finished, uploading", "class", class, "took", time.Since(m.StartedAt).Round(time.Second))
	x.mu.Lock()
	x.active = append(x.active, m)
	x.mu.Unlock()
	return u, nil
}

// settleEnd makes sure that a backup with newer data than another also has the later end.
// Both can end at almost the same time, and pg_basebackup may need a while to receive the
// last WAL. The others must be from the same server process: after a rollback, the WAL
// position is lower although the data is newer.
func settleEnd(m *repo.Manifest, others []*repo.Manifest) {
	end, err := repo.ParseLSN(m.Postgres.EndLSN)
	ended := m.EndedAt
	for _, o := range others {
		other, err2 := repo.ParseLSN(o.Postgres.EndLSN)
		if err != nil || err2 != nil || o.EndedAt.Before(m.StartedAt) || o.StartedAt.After(ended) {
			continue
		}
		if end < other && !m.EndedAt.Before(o.EndedAt) {
			m.EndedAt = o.EndedAt.Add(-time.Millisecond)
		}
		if end > other && !m.EndedAt.After(o.EndedAt) {
			m.EndedAt = o.EndedAt.Add(time.Millisecond)
		}
	}
}

// note saves what people should know about the newest backup, and logs what is new.
func (x *Session) note(notes []string) {
	old := x.State.Notes
	for _, n := range notes {
		if !slices.Contains(old, n) {
			x.log.Warn(n)
		}
	}
	if !slices.Equal(old, notes) {
		x.State.Change(func() { x.State.Notes = notes })
	}
}

// Publish uploads the backup. Its files are removed in any case.
func (u *Upload) Publish(ctx context.Context) error {
	x, m := u.x, u.m
	defer func() {
		os.RemoveAll(u.work)
		x.mu.Lock()
		x.active = slices.DeleteFunc(x.active, func(a *repo.Manifest) bool { return a == m })
		x.mu.Unlock()
	}()
	w := x.repo.NewWriter(m, x.to)
	base, wal := spoolNames(x.server.Compression)
	for _, name := range []string{base, wal, manifestFile} {
		// Unused WAL is mostly zeros, so this pays off even without compression
		// of the data.
		stored, compress := name, name != base && !strings.HasSuffix(name, ".gz")
		if compress {
			stored += ".zst"
		}
		if err := addFile(ctx, w, stored, filepath.Join(u.work, name), compress); err != nil {
			return err
		}
	}
	if u.conf != nil {
		if err := compressed(bytes.NewReader(u.conf), func(r io.Reader) error { return w.AddExtra(ctx, FileSettings, r) }); err != nil {
			if ctx.Err() != nil {
				return err
			}
			x.log.Warn("the configuration files from outside the data directory could not be stored; the backup goes on without them", "error", err)
		}
	}
	// Before publishing, so that a published backup always has its local copy.
	if err := os.Rename(filepath.Join(u.work, manifestFile), parentFile(x.dir, m.ID)); err != nil {
		return err
	}
	if err := w.Publish(ctx); err != nil {
		return fmt.Errorf("publish backup: %w", err)
	}
	x.published(m)
	return nil
}

// removeLeftovers deletes job directories of runs that were killed. Only names
// that pgstash itself generates are touched.
func removeLeftovers(dir string, active []*repo.Manifest, log *slog.Logger) error {
	es, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range es {
		uploading := slices.ContainsFunc(active, func(m *repo.Manifest) bool { return m.ID == e.Name() })
		if e.IsDir() && repo.ValidID(e.Name()) && !uploading {
			log.Warn("removing files left by an interrupted backup", "id", e.Name())
			if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

func baseBackup(ctx context.Context, t *Target, job, parentManifest string) error {
	s := t.Server
	floor := int64(s.MinFreeGB * (1 << 30))
	if err := fsutil.CheckFree(job, floor); err != nil {
		return err
	}
	ctx, cancel := fsutil.WatchFree(ctx, job, floor)
	defer cancel()
	args := []string{
		"-D", job, "-Ft", "-X", "stream", "-Z", compressArg(s.Compression), "-c", s.Checkpoint,
		"--no-password", "--label", "pgstash",
		// The files are temporary, so forcing them to disk would only add load.
		"--no-sync",
	}
	if s.MaxRate != config.NoLimit {
		args = append(args, "--max-rate", s.MaxRate)
	}
	mounts := append(t.Conn.Mounts(), pg.Mount{Path: job})
	if parentManifest != "" {
		args = append(args, "--incremental", parentManifest)
		mounts = append(mounts, pg.Mount{Path: parentManifest, ReadOnly: true})
	}
	return t.Runner.Run(ctx, pg.Tool{Name: "pg_basebackup", Args: args, Env: t.Conn.Env(), Mounts: mounts})
}

// compressArg makes the limited client compress, not the database server.
func compressArg(compression string) string {
	if compression == "none" {
		return "none"
	}
	return "client-" + compression
}

// checkSpool makes sure the backup has exactly the files we know how to
// restore. An extra tar means a tablespace was created after the first check.
func checkSpool(job, base, wal string) (*pg.BackupManifest, error) {
	es, err := os.ReadDir(job)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range es {
		names = append(names, e.Name())
	}
	if want := []string{"backup_manifest", base, wal}; !slices.Equal(names, want) {
		return nil, fmt.Errorf("pg_basebackup wrote %s, expected %s; a tablespace may have been added during the backup", strings.Join(names, ", "), strings.Join(want, ", "))
	}
	f, err := os.Open(filepath.Join(job, "backup_manifest"))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return pg.ReadBackupManifest(f)
}

func addFile(ctx context.Context, w *repo.Writer, name, path string, compress bool) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	if compress {
		return addCompressed(ctx, w, name, f)
	}
	return w.AddFile(ctx, name, f)
}
