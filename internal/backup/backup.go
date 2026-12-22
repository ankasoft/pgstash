// Package backup takes a physical backup and uploads it.
package backup

import (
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
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/ankasoft/pgstash/internal/config"
	"github.com/ankasoft/pgstash/internal/crypt"
	"github.com/ankasoft/pgstash/internal/fsutil"
	"github.com/ankasoft/pgstash/internal/pg"
	"github.com/ankasoft/pgstash/internal/repo"
)

// Names of the files in a physical backup. The names of the archives go on with
// the extension of their compression.
const (
	FileBase     = "base.tar"
	FileWAL      = "pg_wal.tar"
	FileManifest = "backup_manifest.zst"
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

// Run takes a backup of one server and publishes it.
func Run(ctx context.Context, c *config.Config, s *config.Server, r *repo.Repo, class, version string, log *slog.Logger) (*repo.Manifest, error) {
	to, err := crypt.ParseRecipients(c.Encryption.PublicKeys)
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(c.SpoolDir, s.Name)
	if err := os.MkdirAll(filepath.Join(dir, parentsDir), 0o700); err != nil {
		return nil, err
	}
	if dir, err = filepath.EvalSymlinks(dir); err != nil {
		return nil, err
	}
	c.SpoolDir = filepath.Dir(dir) // one spelling, so leftovers are always found
	lock, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	if err := fsutil.Lock(lock); errors.Is(err, fsutil.ErrLocked) {
		return nil, ErrRunning
	} else if err != nil {
		return nil, err
	}

	t, err := NewTarget(ctx, c, s)
	if err != nil {
		return nil, err
	}
	// We hold the lock, so anything still here belongs to a run that died.
	if err := t.Runner.Reap(ctx); err != nil {
		return nil, err
	}
	if err := removeLeftovers(dir, log); err != nil {
		return nil, err
	}

	info, err := pg.Probe(ctx, t.Runner, t.Conn)
	if err != nil {
		return nil, err
	}
	if err := info.Supported(); err != nil {
		return nil, err
	}

	// Find out about unreachable storage before putting load on the server.
	published, bad, err := r.List(ctx, s.Name)
	if err != nil {
		return nil, fmt.Errorf("storage: %w", err)
	}
	for _, b := range bad {
		log.Warn("a stored backup can't be used", "key", b.Key, "error", b.Err)
	}
	var parent *repo.Manifest
	if class != repo.ClassFull {
		if parent, err = chooseParent(dir, class, published, info, s.Name, time.Now()); err != nil {
			return nil, err
		}
	}

	if n := len(published); n > 0 && len(marked(info.Slots, s.Name)) > 0 && !marked(info.Slots, s.Name)[markOf(published[n-1].ID)] {
		log.Warn("the newest backup is not part of this server's history. Either the server was rolled back, or another one stores its backups under the same name", "id", published[n-1].ID)
	}

	started := time.Now().UTC().Truncate(time.Second)
	m := &repo.Manifest{
		ToolVersion: version, ID: repo.NewID(started), Server: s.Name, Class: class, StartedAt: started,
		Encryption: repo.Encryption{Scheme: "age", Recipients: c.Encryption.PublicKeys},
		Postgres: repo.Postgres{
			Version: info.Version, VersionNum: info.VersionNum, DataChecksums: info.DataChecksums,
			Superuser: info.Superuser, Arch: runtime.GOARCH,
		},
	}
	if t.Container != nil {
		m.Postgres.Image, m.Postgres.ImageDigest, m.Postgres.Arch = t.Container.ImageName, t.Container.ImageDigest, t.Container.Arch
	}
	job := filepath.Join(dir, m.ID)
	if err := os.Mkdir(job, 0o700); err != nil {
		return nil, err
	}
	defer os.RemoveAll(job)

	parentManifest := ""
	if parent != nil {
		m.Ancestors = append(slices.Clone(parent.Ancestors), parent.Ref())
		parentManifest = parentFile(dir, parent.ID)
	}
	log.Info("reading from PostgreSQL", "server", s.Name, "version", info.Version, "class", class, "id", m.ID)
	if err := baseBackup(ctx, t, job, parentManifest); err != nil {
		return nil, err
	}
	m.EndedAt = time.Now().UTC().Truncate(time.Second)
	base, wal := spoolNames(s.Compression)
	bm, err := checkSpool(job, base, wal)
	if err != nil {
		return nil, err
	}
	m.Postgres.SystemIdentifier, m.Postgres.Timeline = bm.SystemIdentifier, bm.Timeline
	m.Postgres.StartLSN, m.Postgres.EndLSN, m.Postgres.RestoredBytes = bm.StartLSN, bm.EndLSN, bm.TotalBytes
	if m.Postgres.ManifestSHA256, err = hashFile(filepath.Join(job, "backup_manifest")); err != nil {
		return nil, err
	}
	if parent != nil {
		if err := repo.Follows(parent, m); err != nil {
			return nil, err
		}
	}
	marks, markErr := writeMarker(ctx, t, info, m.ID, bm.EndLSN, published)
	if parent != nil && !marks[markOf(parent.ID)] {
		return nil, errors.Join(errors.New("the server no longer has its record of the parent backup. It may have been rolled back during this backup, so the result can't be trusted"), markErr)
	}
	if markErr != nil {
		log.Warn("incremental backups can't build on this one, because its marker could not be stored on the server", "error", markErr)
	}
	log.Info("read finished, uploading", "took", time.Since(started).Round(time.Second))

	w := r.NewWriter(m, to)
	for _, name := range []string{base, wal, "backup_manifest"} {
		// Unused WAL is mostly zeros, so this pays off even without compression
		// of the data.
		stored, compress := name, name != base && !strings.HasSuffix(name, ".gz")
		if compress {
			stored += ".zst"
		}
		if err := addFile(ctx, w, stored, filepath.Join(job, name), compress); err != nil {
			return nil, err
		}
	}
	// Before publishing, so that a published backup always has its local copy.
	if err := os.Rename(filepath.Join(job, "backup_manifest"), parentFile(dir, m.ID)); err != nil {
		return nil, err
	}
	if err := w.Publish(ctx); err != nil {
		return nil, fmt.Errorf("publish backup: %w", err)
	}
	if markErr == nil {
		marks[markOf(m.ID)] = true
	}
	if err := pruneParents(dir, newestOfEach(append(published, m), marks)); err != nil {
		log.Warn("could not remove old files", "error", err)
	}
	log.Info("backup published", "id", m.ID, "size", fsutil.Size(m.StoredBytes()), "took", time.Since(started).Round(time.Second))
	return m, nil
}

// removeLeftovers deletes job directories of runs that were killed. Only names
// that pgstash itself generates are touched.
func removeLeftovers(dir string, log *slog.Logger) error {
	es, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range es {
		if e.IsDir() && repo.ValidID(e.Name()) {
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
	if s.MaxRate != "" {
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
	var src io.Reader = f
	if compress {
		pr, pw := io.Pipe()
		defer pr.Close() // unblocks the goroutine if the upload fails
		go func() {
			enc, err := zstd.NewWriter(pw, zstd.WithEncoderLevel(zstd.SpeedFastest), zstd.WithEncoderConcurrency(1))
			if err == nil {
				_, err = io.Copy(enc, f)
				if cerr := enc.Close(); err == nil {
					err = cerr
				}
			}
			pw.CloseWithError(err)
		}()
		src = pr
	}
	return w.AddFile(ctx, name, src)
}
