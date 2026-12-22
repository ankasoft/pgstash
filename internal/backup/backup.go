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

// Names of the files in a physical backup.
const (
	FileBase     = "base.tar.zst"
	FileWAL      = "pg_wal.tar.zst"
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

// Run takes a full backup of one server and publishes it.
func Run(ctx context.Context, c *config.Config, s *config.Server, r *repo.Repo, version string, log *slog.Logger) (*repo.Manifest, error) {
	to, err := crypt.ParseRecipients(c.Encryption.PublicKeys)
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(c.SpoolDir, s.Name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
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

	started := time.Now().UTC().Truncate(time.Second)
	m := &repo.Manifest{
		ToolVersion: version, ID: repo.NewID(started), Server: s.Name, Class: repo.ClassFull, StartedAt: started,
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

	log.Info("reading from PostgreSQL", "server", s.Name, "version", info.Version, "id", m.ID)
	if err := baseBackup(ctx, t, job); err != nil {
		return nil, err
	}
	m.EndedAt = time.Now().UTC().Truncate(time.Second)
	bm, err := checkSpool(job)
	if err != nil {
		return nil, err
	}
	m.Postgres.SystemIdentifier, m.Postgres.Timeline = bm.SystemIdentifier, bm.Timeline
	m.Postgres.StartLSN, m.Postgres.EndLSN, m.Postgres.RestoredBytes = bm.StartLSN, bm.EndLSN, bm.TotalBytes
	log.Info("read finished, uploading", "took", time.Since(started).Round(time.Second))

	w := r.NewWriter(m, to)
	for _, f := range []struct {
		name, path string
		compress   bool
	}{
		{FileBase, "base.tar.zst", false},
		{FileWAL, "pg_wal.tar", true}, // pg_basebackup doesn't compress it
		{FileManifest, "backup_manifest", true},
	} {
		if err := addFile(ctx, w, f.name, filepath.Join(job, f.path), f.compress); err != nil {
			return nil, err
		}
	}
	if err := w.Publish(ctx); err != nil {
		return nil, fmt.Errorf("publish backup: %w", err)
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

func baseBackup(ctx context.Context, t *Target, job string) error {
	s := t.Server
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	floor := int64(s.MinFreeGB * (1 << 30))
	if err := checkFree(job, floor); err != nil {
		return err
	}
	go func() {
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				if err := checkFree(job, floor); err != nil {
					cancel(err)
				}
			}
		}
	}()
	args := []string{
		"-D", job, "-Ft", "-X", "stream", "-Z", "client-" + s.Compression, "-c", s.Checkpoint,
		"--no-password", "--label", "pgstash",
		// The files are temporary, so forcing them to disk would only add load.
		"--no-sync",
	}
	if s.MaxRate != "" {
		args = append(args, "--max-rate", s.MaxRate)
	}
	return t.Runner.Run(ctx, pg.Tool{Name: "pg_basebackup", Args: args, Env: t.Conn.Env(), Mounts: append(t.Conn.Mounts(), pg.Mount{Path: job})})
}

func checkFree(path string, floor int64) error {
	free, err := fsutil.Free(path)
	if err != nil {
		return err
	}
	if free < floor {
		return fmt.Errorf("only %s free on the disk of %s, and min_free_gb keeps %s", fsutil.Size(free), path, fsutil.Size(floor))
	}
	return nil
}

// checkSpool makes sure the backup has exactly the files we know how to
// restore. An extra tar means a tablespace was created after the first check.
func checkSpool(job string) (*pg.BackupManifest, error) {
	es, err := os.ReadDir(job)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range es {
		names = append(names, e.Name())
	}
	if want := []string{"backup_manifest", "base.tar.zst", "pg_wal.tar"}; !slices.Equal(names, want) {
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
