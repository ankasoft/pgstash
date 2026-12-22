// Package restore downloads a backup, verifies it and proves that it opens.
package restore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"filippo.io/age"
	"golang.org/x/sys/unix"

	"github.com/ankasoft/pgstash/internal/backup"
	"github.com/ankasoft/pgstash/internal/fsutil"
	"github.com/ankasoft/pgstash/internal/pg"
	"github.com/ankasoft/pgstash/internal/repo"
)

// Names of the files pgstash adds to a restored data directory.
const (
	confFile    = "pgstash.conf"
	hbaFile     = "pgstash_hba.conf"
	identFile   = "pgstash_ident.conf"
	savedSuffix = ".from-backup"
)

// Options controls a restore.
type Options struct {
	Target     string // must not exist, or be an empty directory
	Identities []age.Identity
	Runner     pg.Runner
	MinFree    int64
	// NoStart stops after pg_verifybackup and leaves the files as they were on
	// the original server.
	NoStart bool
}

// Result describes a finished restore.
type Result struct {
	Dir      string
	Files    []string // configuration from the backup that was set aside
	Report   *Report  // nil if the server was not started
	StartCmd string
}

// Report counts what was read from the restored server.
type Report struct {
	Databases, Relations int
	Rows                 int64
	Warnings             []string
}

// Run restores the last backup of a chain, which starts with a full backup. The
// target directory appears only after every check has passed.
func Run(ctx context.Context, r *repo.Repo, chain []*repo.Manifest, o Options, log *slog.Logger) (*Result, error) {
	watched, cancel := fsutil.WatchFree(ctx, existingParent(o.Target), o.MinFree)
	defer cancel()
	res, err := run(watched, r, chain, o, log)
	if cause := context.Cause(watched); err != nil && ctx.Err() == nil && cause != nil {
		return nil, fmt.Errorf("restore stopped: %w", cause)
	}
	return res, err
}

func existingParent(p string) string {
	if a, err := filepath.Abs(p); err == nil {
		p = a
	}
	return filepath.Dir(p)
}

func run(ctx context.Context, r *repo.Repo, chain []*repo.Manifest, o Options, log *slog.Logger) (*Result, error) {
	m := chain[len(chain)-1]
	target, err := filepath.Abs(o.Target)
	if err != nil {
		return nil, err
	}
	if err := checkTarget(target); err != nil {
		return nil, err
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(target))
	if err != nil {
		return nil, err
	}
	target = filepath.Join(parent, filepath.Base(target))
	work := target + ".pgstash-partial"

	if err := checkSpace(parent, chain, o.MinFree); err != nil {
		return nil, err
	}
	for _, m := range chain {
		if err := r.CheckObjects(ctx, m); err != nil {
			return nil, fmt.Errorf("backup %s is incomplete: %w", m.ID, err)
		}
	}
	owner, err := o.Runner.DefaultOwner(ctx)
	if err != nil {
		return nil, err
	}
	unlock, err := prepare(ctx, work, o.Runner)
	if err != nil {
		return nil, err
	}
	defer unlock()
	defer os.RemoveAll(work) // the finished directory is moved out of it

	data := filepath.Join(work, "data")
	if err := fetchChain(ctx, r, chain, o, work, data, owner, log); err != nil {
		return nil, err
	}
	if o.NoStart {
		unix.Sync()
		if err := os.Rename(data, target); err != nil {
			return nil, err
		}
		return &Result{Dir: target}, nil
	}

	saved, err := setAside(data)
	if err != nil {
		return nil, err
	}
	if err := writeConfig(data, data, owner); err != nil {
		return nil, err
	}
	log.Info("starting the restored server without network and reading all tables")
	rep, err := tryOut(ctx, o.Runner, data, m, owner)
	if err != nil {
		return nil, fmt.Errorf("every file of the backup is intact, but the restored server failed the test. If it needs an extension at startup, restore with --no-start and start it yourself: %w", err)
	}
	// The generated files name the directory, which is about to change.
	if err := writeConfig(data, target, owner); err != nil {
		return nil, err
	}
	unix.Sync()
	if err := os.Rename(data, target); err != nil {
		return nil, err
	}
	return &Result{
		Dir: target, Files: saved, Report: rep,
		StartCmd: fmt.Sprintf("postgres -D '%s' -c config_file='%s'", target, filepath.Join(target, confFile)),
	}, nil
}

// fetchChain downloads every backup of the chain and combines them in data.
//
// Each part is verified on its own before that. pg_combinebackup copies damaged
// blocks without noticing and writes a new, matching manifest for the result.
func fetchChain(ctx context.Context, r *repo.Repo, chain []*repo.Manifest, o Options, work, data string, owner pg.Owner, log *slog.Logger) error {
	verify := func(dir string, extra ...string) error {
		return o.Runner.Run(ctx, pg.Tool{Name: "pg_verifybackup", Args: append(extra, "--quiet", dir), Mounts: []pg.Mount{{Path: dir, ReadOnly: true}}, As: &owner})
	}
	// The programs run as this account and must be able to enter and write here.
	if os.Geteuid() != owner.UID {
		if err := os.Lchown(work, owner.UID, owner.GID); err != nil {
			return err
		}
	}
	var parts []string
	for i, m := range chain {
		last := i == len(chain)-1
		dir := data
		if len(chain) > 1 {
			dir = filepath.Join(work, fmt.Sprintf("part%02d", i+1))
		}
		log.Info("downloading", "id", m.ID, "class", m.Class, "part", fmt.Sprintf("%d of %d", i+1, len(chain)), "size", fsutil.Size(m.StoredBytes()))
		if err := download(ctx, r, m, o.Identities, dir, owner, last); err != nil {
			return fmt.Errorf("backup %s: %w", m.ID, err)
		}
		log.Info("verifying every file", "id", m.ID)
		var extra []string
		if !last {
			extra = []string{"--no-parse-wal"} // the final part has all WAL we need
		}
		if err := verify(dir, extra...); err != nil {
			return fmt.Errorf("backup %s: %w", m.ID, err)
		}
		parts = append(parts, dir)
	}
	if len(parts) == 1 {
		return nil
	}
	log.Info("combining", "parts", len(parts))
	if err := o.Runner.Run(ctx, pg.Tool{Name: "pg_combinebackup", Args: append([]string{"--no-sync", "--output", data}, parts...), Mounts: []pg.Mount{{Path: work}}, As: &owner}); err != nil {
		return err
	}
	if os.Geteuid() != owner.UID {
		err := filepath.WalkDir(data, func(p string, _ fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			return os.Lchown(p, owner.UID, owner.GID)
		})
		if err != nil {
			return err
		}
	}
	for _, p := range parts {
		if err := os.RemoveAll(p); err != nil {
			return err
		}
	}
	log.Info("verifying the combined files")
	return verify(data)
}

func checkTarget(target string) error {
	es, err := os.ReadDir(target)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if len(es) > 0 {
		return fmt.Errorf("%s is not empty; restore into a new directory", target)
	}
	return nil
}

// checkSpace estimates the need from the size of the unpacked files. WAL is
// covered by the distance between the backup's start and end. All parts of a
// chain and the combined result, which is no larger than their sum, exist at
// the same time.
func checkSpace(dir string, chain []*repo.Manifest, minFree int64) error {
	m := chain[len(chain)-1]
	free, err := fsutil.Free(dir)
	if err != nil {
		return err
	}
	start, err1 := repo.ParseLSN(m.Postgres.StartLSN)
	end, err2 := repo.ParseLSN(m.Postgres.EndLSN)
	if err := errors.Join(err1, err2); err != nil {
		return err
	}
	const segments = 3 * 16 << 20 // partly used WAL files
	var need int64
	for _, m := range chain {
		need += m.Postgres.RestoredBytes
	}
	if len(chain) > 1 {
		need = 2*need + int64(end-start) + segments
	}
	need += int64(end-start) + segments
	need += need / 20
	if free-need < minFree {
		return fmt.Errorf("restoring needs about %s plus a reserve of %s, but only %s is free in %s", fsutil.Size(need), fsutil.Size(minFree), fsutil.Size(free), dir)
	}
	return nil
}

// prepare creates and locks the working directory. Leftovers of a killed
// restore are removed, but never those of one that is still running.
func prepare(ctx context.Context, work string, r pg.Runner) (unlock func(), err error) {
	if d, err := os.Open(work); err == nil {
		err = fsutil.Lock(d)
		d.Close()
		if errors.Is(err, fsutil.ErrLocked) {
			return nil, errors.New("another restore into this directory is running")
		}
		if err != nil {
			return nil, err
		}
		if err := r.Reap(ctx); err != nil {
			return nil, err
		}
		if err := os.RemoveAll(work); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if err := os.Mkdir(work, 0o700); err != nil {
		return nil, err
	}
	d, err := os.Open(work)
	if err != nil {
		return nil, err
	}
	if err := fsutil.Lock(d); err != nil {
		d.Close()
		return nil, err
	}
	return func() { d.Close() }, nil
}

func download(ctx context.Context, r *repo.Repo, m *repo.Manifest, ids []age.Identity, dir string, owner pg.Owner, wal bool) error {
	if err := os.Mkdir(dir, 0o700); err != nil {
		return err
	}
	var chown *pg.Owner
	if owner.UID != os.Geteuid() {
		chown = &owner
	}
	x, err := newExtractor(dir, chown)
	if err != nil {
		return err
	}
	defer x.close()
	if err := x.own("."); err != nil {
		return err
	}
	// find returns the full name of an archive, which depends on its compression.
	find := func(name string) string {
		for _, f := range m.Files {
			if f.Name == name || strings.HasPrefix(f.Name, name+".") {
				return f.Name
			}
		}
		return name
	}
	base, walFile := find(backup.FileBase), find(backup.FileWAL)
	type step struct {
		file string
		fn   func(io.Reader) error
	}
	steps := []step{
		{backup.FileManifest, func(r io.Reader) error { // smallest first: a wrong key fails at once
			return unpack(r, ".zst", func(r io.Reader) error {
				h := sha256.New()
				if err := x.file("backup_manifest", 0o600, io.TeeReader(r, h)); err != nil {
					return err
				}
				if got := hex.EncodeToString(h.Sum(nil)); got != m.Postgres.ManifestSHA256 {
					return errors.New("it is not the one that belongs to this backup")
				}
				return nil
			})
		}},
		{base, x.untar(".", path.Ext(base))},
	}
	if wal {
		steps = append(steps, step{walFile, x.untar("pg_wal", path.Ext(walFile))})
	}
	for _, s := range steps {
		if err := r.ReadFile(ctx, m, s.file, ids, s.fn); err != nil {
			return err
		}
	}
	if fi, err := x.root.Lstat("tablespace_map"); err == nil && fi.Size() > 0 {
		return errors.New("this backup has extra tablespaces, which are not supported")
	}
	return nil
}

// setAside renames settings that could connect the copy to production or run
// commands from the backup.
func setAside(dir string) ([]string, error) {
	var saved []string
	for _, n := range []string{"postgresql.auto.conf", "standby.signal", "recovery.signal"} {
		err := os.Rename(filepath.Join(dir, n), filepath.Join(dir, n+savedSuffix))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		saved = append(saved, n+savedSuffix)
	}
	return saved, nil
}

// writeConfig writes a minimal configuration. final is the directory's name at
// the time the configuration will be used.
func writeConfig(dir, final string, owner pg.Owner) error {
	q := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }
	conf := strings.Join([]string{
		"# Written by pgstash. The configuration in this backup came from the original",
		"# server and may point to its data directory, archive or primary. Review it",
		"# before you use it. This file is only for looking at the restored data: it",
		"# turns autovacuum off and uses little memory. Don't run production with it.",
		"data_directory = " + q(final),
		"hba_file = " + q(filepath.Join(final, hbaFile)),
		"ident_file = " + q(filepath.Join(final, identFile)),
		"external_pid_file = ''",
		"listen_addresses = ''",
		"unix_socket_directories = '/tmp'",
		"unix_socket_permissions = 0700",
		"shared_buffers = 64MB",
		"max_connections = 20",
		"max_parallel_workers_per_gather = 0",
		"huge_pages = off",
		"shared_preload_libraries = ''",
		"archive_mode = off",
		"restore_command = ''",
		"archive_cleanup_command = ''",
		"recovery_end_command = ''",
		"primary_conninfo = ''",
		"max_logical_replication_workers = 0",
		"autovacuum = off",
		"ssl = off",
		"logging_collector = off",
		"log_destination = 'stderr'",
		"",
	}, "\n")
	for name, content := range map[string]string{
		confFile:  conf,
		hbaFile:   "# Written by pgstash: only this machine, through a private socket.\nlocal all all trust\n",
		identFile: "# Written by pgstash.\n",
	} {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			return err
		}
		if owner.UID != os.Geteuid() {
			if err := os.Lchown(p, owner.UID, owner.GID); err != nil {
				return err
			}
		}
	}
	return nil
}

// readTables reads every row of every table, so PostgreSQL checks each page.
// Scanning an index instead would skip the pages we want to test.
const readTables = `set default_transaction_read_only = on;
set enable_indexscan = off; set enable_indexonlyscan = off; set enable_bitmapscan = off;
select format('select count(*) from %s', oid::regclass) from pg_class
 where relkind in ('r','m','t') and relpersistence = 'p' and relispopulated order by oid
\gexec
`

func tryOut(ctx context.Context, r pg.Runner, dir string, m *repo.Manifest, owner pg.Owner) (*Report, error) {
	in, err := r.Start(ctx, pg.ServerOptions{
		DataDir: dir, ConfigFile: filepath.Join(dir, confFile), HBAFile: filepath.Join(dir, hbaFile),
		IdentFile: filepath.Join(dir, identFile), Superuser: m.Postgres.Superuser, Owner: owner,
	})
	if err != nil {
		return nil, err
	}
	defer in.Kill()
	out, _, err := in.SQL(ctx, "postgres", "show data_directory;")
	if err != nil {
		return nil, err
	}
	if got := strings.TrimSpace(out); got != dir {
		return nil, fmt.Errorf("the restored server opened %q instead of %q", got, dir)
	}
	out, _, err = in.SQL(ctx, "postgres", "select system_identifier from pg_control_system();")
	if err != nil {
		return nil, err
	}
	if got := strings.TrimSpace(out); got != m.Postgres.SystemIdentifier {
		return nil, fmt.Errorf("the restored server has system identifier %s, the backup says %s", got, m.Postgres.SystemIdentifier)
	}
	out, _, err = in.SQL(ctx, "postgres", "select datname from pg_database where datallowconn order by datname;")
	if err != nil {
		return nil, err
	}
	rep := &Report{}
	for db := range strings.Lines(out) {
		db = strings.TrimSuffix(db, "\n")
		counts, warn, err := in.SQL(ctx, db, readTables)
		if err != nil {
			return nil, fmt.Errorf("read database %q: %w", db, err)
		}
		rep.Databases++
		if warn != "" {
			rep.Warnings = append(rep.Warnings, warn)
		}
		for c := range strings.FieldsSeq(counts) {
			n, err := strconv.ParseInt(c, 10, 64)
			if err != nil {
				return nil, fmt.Errorf("read database %q: unexpected output %q", db, c)
			}
			rep.Relations++
			rep.Rows += n
		}
	}
	stopCtx, cancel := context.WithTimeout(ctx, time.Hour) // the final checkpoint can take long
	defer cancel()
	if err := in.Stop(stopCtx); err != nil {
		return nil, err
	}
	return rep, nil
}
