// Package restore downloads a backup, verifies it and proves that it opens.
package restore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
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
	settingsDir = "config" + savedSuffix // configuration from outside the data directory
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

	mark string // stagingMark by default
}

// Result describes a finished restore.
type Result struct {
	Dir    string
	Files  []string // configuration from the backup that was set aside
	Report *Report  // nil if the server was not started
	// Commands start the server and connect to it.
	Commands []string
}

// Report counts what was read from the restored server.
type Report struct {
	Databases, Relations int
	Rows                 int64
	Warnings             []string
	// Said is what PostgreSQL wrote while it read the data. It may contain some of it.
	Said []string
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

// fetched is a data directory that was downloaded and verified.
type fetched struct {
	target string // where it should go
	data   string // where it is
	owner  pg.Owner
	files  []string     // configuration that nothing uses
	close  func() error // removes what is still in the working directory
}

func fetch(ctx context.Context, r *repo.Repo, chain []*repo.Manifest, o Options, log *slog.Logger) (_ *fetched, err error) {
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
	work := target + partial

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
	unlock, err := prepare(ctx, work, o.mark, o.Runner)
	if err != nil {
		return nil, err
	}
	clean := func() error {
		defer unlock()
		if o.mark == trialMark {
			// Without the directory, nobody would look for the container again.
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
			defer cancel()
			if err := o.Runner.Reap(ctx); err != nil {
				return errors.Join(fmt.Errorf("the container of the test could not be deleted: %w", err), empty(work, o.mark))
			}
		}
		if err := os.RemoveAll(work); err != nil {
			return fmt.Errorf("the restored data could not be deleted: %w", err)
		}
		return nil
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, clean())
		}
	}()

	data := filepath.Join(work, "data")
	var total int64
	for _, m := range chain {
		total += m.StoredBytes()
	}
	r, done := reportProgress(r, total, log)
	defer done()
	if err := fetchChain(ctx, r, chain, o, work, data, owner, log); err != nil {
		return nil, err
	}
	files, err := fetchSettings(ctx, r, m, o.Identities, data, owner, log)
	if err != nil {
		return nil, err
	}
	return &fetched{target: target, data: data, owner: owner, files: files, close: clean}, nil
}

func run(ctx context.Context, r *repo.Repo, chain []*repo.Manifest, o Options, log *slog.Logger) (*Result, error) {
	m := chain[len(chain)-1]
	f, err := fetch(ctx, r, chain, o, log)
	if err != nil {
		return nil, err
	}
	defer f.close() // the finished directory is moved out before
	target, data, owner, files := f.target, f.data, f.owner, f.files
	if o.NoStart {
		unix.Sync()
		if err := os.Rename(data, target); err != nil {
			return nil, err
		}
		return &Result{Dir: target, Files: files}, nil
	}

	saved, err := setAside(data)
	if err != nil {
		return nil, err
	}
	prepared, err := maxPrepared(ctx, o.Runner, data, owner)
	if err != nil {
		return nil, err
	}
	if err := writeConfig(data, data, owner, prepared); err != nil {
		return nil, err
	}
	log.Info("starting the restored server without network and reading all tables")
	rep, err := tryOut(ctx, o.Runner, data, m, owner, readTables)
	if err != nil && ctx.Err() == nil {
		// Someone may need this data badly, and the download may have taken hours.
		os.Remove(filepath.Join(data, "postmaster.pid")) // it was killed
		kept := target + ".untested"
		if _, serr := os.Lstat(kept); serr == nil {
			kept += "-" + repo.NewID(time.Now())
		}
		if kerr := errors.Join(writeConfig(data, kept, owner, prepared), os.Rename(data, kept)); kerr != nil {
			return nil, fmt.Errorf("the restored server failed the test: %w. Its files could not be kept: %w", err, kerr)
		}
		return nil, &UntestedError{Dir: kept, Commands: startCommands(o.Runner, kept, owner, m.Postgres.Superuser), Err: err}
	}
	if err != nil {
		return nil, err
	}
	// The generated files name the directory, which is about to change.
	if err := writeConfig(data, target, owner, prepared); err != nil {
		return nil, err
	}
	unix.Sync()
	if err := os.Rename(data, target); err != nil {
		return nil, err
	}
	return &Result{
		Dir: target, Files: append(saved, files...), Report: rep,
		Commands: startCommands(o.Runner, target, owner, m.Postgres.Superuser),
	}, nil
}

// startCommands returns the shell commands that start a restored server and connect
// to it. superuser is the name of its first superuser.
func startCommands(r pg.Runner, dir string, owner pg.Owner, superuser string) []string {
	quote := func(s string) string {
		if !strings.ContainsFunc(s, func(r rune) bool {
			return !strings.ContainsRune("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_./:=@+", r)
		}) {
			return s
		}
		return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
	}
	server := []string{"-D", dir, "-c", "config_file=" + filepath.Join(dir, confFile)}
	var start, connect []string
	switch r := r.(type) {
	case *pg.Docker:
		start = append([]string{"docker", "run", "-d", "--name", "pgstash-restored", "--network", "none", "--user", fmt.Sprintf("%d:%d", owner.UID, owner.GID),
			"-v", dir + ":" + dir, "--entrypoint", "postgres", r.Image}, server...)
		connect = []string{"docker", "exec", "-it", "pgstash-restored", "psql", "-h", "/tmp", "-U", superuser, "postgres"}
	default:
		var bin string
		if n, ok := r.(*pg.Native); ok {
			bin = n.BinDir
		}
		start = append([]string{filepath.Join(bin, "postgres")}, server...)
		connect = []string{filepath.Join(bin, "psql"), "-h", "/tmp", "-U", superuser, "postgres"}
		if os.Geteuid() != owner.UID { // only this account may use the socket
			as := []string{"runuser", "-u", "postgres", "--"}
			start, connect = append(slices.Clone(as), start...), append(as, connect...)
		}
	}
	var out []string
	for _, c := range [][]string{start, connect} {
		for i := range c {
			c[i] = quote(c[i])
		}
		out = append(out, strings.Join(c, " "))
	}
	return out
}

// UntestedError means that every file is intact, but the restored server did not
// start or some of its data could not be read. The files are kept.
type UntestedError struct {
	Dir      string
	Commands []string
	Err      error
}

func (e *UntestedError) Error() string {
	return fmt.Sprintf(`the restored server failed the test: %v

Every file is as it was when the backup was made, so the files were kept in
  %s
If the server only needs an extension at startup, install it, add it to
shared_preload_libraries in %s, and start the server with
  %s`, e.Err, e.Dir, filepath.Join(e.Dir, confFile), e.Commands[0])
}

func (e *UntestedError) Unwrap() error { return e.Err }

// fetchChain downloads every backup of the chain and combines them in data.
//
// Each part is verified on its own before that. pg_combinebackup copies damaged
// blocks without noticing and writes a new, matching manifest for the result.
func fetchChain(ctx context.Context, r *repo.Repo, chain []*repo.Manifest, o Options, work, data string, owner pg.Owner, log *slog.Logger) error {
	verify := func(dir string, extra ...string) error {
		return blameTool(o.Runner.Run(ctx, pg.Tool{Name: "pg_verifybackup", Args: append(extra, "--quiet", dir), Mounts: []pg.Mount{{Path: dir, ReadOnly: true}}, As: &owner}))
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
		return blameTool(err)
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

// Need estimates the disk space for restoring a chain from the size of the
// unpacked files. WAL is covered by the distance between the backup's start and
// end. All parts of a chain and the combined result, which is no larger than their
// sum, exist at the same time.
func Need(chain []*repo.Manifest) (int64, error) {
	m := chain[len(chain)-1]
	if m.Class == repo.ClassDump {
		return m.StoredBytes(), nil
	}
	start, err1 := repo.ParseLSN(m.Postgres.StartLSN)
	end, err2 := repo.ParseLSN(m.Postgres.EndLSN)
	if err := errors.Join(err1, err2); err != nil {
		return 0, err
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
	return need + need/20, nil
}

func checkSpace(dir string, chain []*repo.Manifest, minFree int64) error {
	need, err := Need(chain)
	if err != nil {
		return err
	}
	free, err := fsutil.Free(dir)
	if err != nil {
		return err
	}
	if free-need < minFree {
		return fmt.Errorf("restoring needs about %s plus a reserve of %s, but only %s is free in %s", fsutil.Size(need), fsutil.Size(minFree), fsutil.Size(free), dir)
	}
	return nil
}

const partial = ".pgstash-partial" // added to the name of the working directory

// RemoveAbandoned deletes what a killed Try with this target left behind.
func RemoveAbandoned(ctx context.Context, target string, r pg.Runner) error {
	work := target + partial
	if _, err := os.Lstat(work); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	unlock, err := prepare(ctx, work, trialMark, r)
	if err != nil {
		return err
	}
	defer unlock()
	return os.RemoveAll(work)
}

// empty deletes everything in a working directory but its mark.
func empty(work, mark string) error {
	es, err := os.ReadDir(work)
	for _, e := range es {
		if e.Name() != mark {
			err = errors.Join(err, os.RemoveAll(filepath.Join(work, e.Name())))
		}
	}
	return err
}

// stagingMark is a file in every working directory. A directory without it was
// not made by pgstash and is never removed.
const stagingMark = ".pgstash-restore"

// trialMark is the one of Try. A test must not delete what a real restore into the
// same place left behind, and the other way round.
const trialMark = ".pgstash-restore-test"

// prepare creates and locks the working directory. Leftovers of a killed
// restore are removed, but never those of one that is still running.
func prepare(ctx context.Context, work, mark string, r pg.Runner) (unlock func(), err error) {
	if mark == "" {
		mark = stagingMark
	}
	busy := errors.New("another restore into this directory is running")
	if d, err := os.Open(work); err == nil {
		// Keep the lock until the new directory exists, so that two restores
		// can't both find the old one abandoned.
		defer d.Close()
		err = fsutil.Lock(d)
		if errors.Is(err, fsutil.ErrLocked) {
			return nil, busy
		}
		if err != nil {
			return nil, err
		}
		mine, err1 := d.Stat()
		now, err2 := os.Lstat(work)
		if err := errors.Join(err1, err2); err != nil {
			return nil, err
		}
		if !os.SameFile(mine, now) {
			return nil, busy
		}
		if _, err := os.Lstat(filepath.Join(work, mark)); err != nil {
			if es, rerr := os.ReadDir(work); rerr != nil || len(es) > 0 {
				return nil, fmt.Errorf("%s is in the way. It doesn't come from an earlier run of the same kind, so please move it away yourself", work)
			}
		}
		if err := r.Reap(ctx); err != nil {
			if mark == trialMark { // nobody needs this data. The mark makes the next test look for the container
				err = errors.Join(err, empty(work, mark))
			}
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
	if err := os.WriteFile(filepath.Join(work, mark), nil, 0o600); err != nil {
		d.Close()
		return nil, err
	}
	return func() { d.Close() }, nil
}

var errNotOurs = errors.New("it is not the one that belongs to this backup")

// blame marks what is wrong with the content of a file. Errors of the operating system
// are about this machine. If the download itself failed, ReadFile reports that instead.
func blame(err error) error {
	var p *fs.PathError
	if err == nil || errors.As(err, &p) {
		return err
	}
	return &repo.DamagedError{Err: err}
}

// blameTool does the same for a program of PostgreSQL that found fault with the files.
func blameTool(err error) error {
	var e *exec.ExitError
	switch {
	case !errors.As(err, &e):
		return err
	case strings.Contains(err.Error(), "No space left"):
		return &ServerError{"the disk is full", err}
	case e.ExitCode() == 1: // docker itself uses other codes
		return &ServerError{"some files of the backup are damaged", &repo.DamagedError{Err: err}}
	}
	return &ServerError{"a program that checks or combines the files could not do its work. Is Docker running?", err}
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
					return errNotOurs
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
		if err := r.ReadFile(ctx, m, s.file, ids, func(r io.Reader) error { return blame(s.fn(r)) }); err != nil {
			return err
		}
	}
	if fi, err := x.root.Lstat("tablespace_map"); err == nil && fi.Size() > 0 {
		return errors.New("this backup has extra tablespaces, which are not supported")
	}
	return nil
}

// fetchSettings puts configuration files from outside the data directory next to the
// data, for people. Nothing uses them. Without them the data is still complete, so
// only an interruption is an error.
func fetchSettings(ctx context.Context, r *repo.Repo, m *repo.Manifest, ids []age.Identity, dir string, owner pg.Owner, log *slog.Logger) ([]string, error) {
	if m.File(backup.FileSettings) == nil {
		return nil, nil
	}
	var chown *pg.Owner
	if owner.UID != os.Geteuid() {
		chown = &owner
	}
	x, err := newExtractor(dir, chown)
	if err != nil {
		return nil, err
	}
	defer x.close()
	// The data directory may itself come from a restore and have one already.
	name := settingsDir
	for n := 2; ; n++ {
		if _, err := x.root.Lstat(name); errors.Is(err, fs.ErrNotExist) {
			break
		} else if err != nil {
			return nil, err
		}
		name = fmt.Sprintf("%s-%d", settingsDir, n)
	}
	if err := r.ReadFile(ctx, m, backup.FileSettings, ids, x.untar(name, path.Ext(backup.FileSettings))); err != nil {
		if ctx.Err() != nil {
			return nil, err
		}
		log.Warn("the configuration files from outside the data directory could not be restored. The data is not affected", "error", err)
		return nil, x.root.RemoveAll(name)
	}
	return []string{name + "/"}, nil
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

// maxPrepared returns max_prepared_transactions of the original server. With less, a
// server doesn't start if the backup contains prepared transactions.
func maxPrepared(ctx context.Context, r pg.Runner, dir string, owner pg.Owner) (int, error) {
	var out bytes.Buffer
	err := r.Run(ctx, pg.Tool{Name: "pg_controldata", Args: []string{"-D", dir}, Env: []string{"LC_ALL=C"}, Mounts: []pg.Mount{{Path: dir, ReadOnly: true}}, Stdout: &out, As: &owner})
	if err != nil {
		return 0, err
	}
	return parsePrepared(out.String())
}

func parsePrepared(controldata string) (int, error) {
	const name = "max_prepared_xacts setting:"
	for line := range strings.Lines(controldata) {
		if v, ok := strings.CutPrefix(line, name); ok {
			return strconv.Atoi(strings.TrimSpace(v))
		}
	}
	return 0, fmt.Errorf("pg_controldata doesn't show %q", name)
}

// writeConfig writes a minimal configuration. final is the directory's name at
// the time the configuration will be used. prepared comes from maxPrepared.
func writeConfig(dir, final string, owner pg.Owner, prepared int) error {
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
		fmt.Sprintf("max_prepared_transactions = %d", prepared), // as on the original server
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
		"event_triggers = off", // one for logins would run code from the backup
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
//
// A prepared transaction keeps its locks in the restored server. Reading a table that
// one has locked completely would wait forever.
const readTables = `set default_transaction_read_only = on;
do $$
declare t text;
begin
 for t in select relation::regclass from pg_locks join pg_class on oid = relation
  where locktype = 'relation' and mode = 'AccessExclusiveLock' and pid is null and relkind in ('r','m','t')
  and database = (select oid from pg_database where datname = current_database()) order by 1
 loop
  raise warning 'table % was not read, because a prepared transaction has locked it. See pg_prepared_xacts', t;
 end loop;
end $$;
set enable_indexscan = off; set enable_indexonlyscan = off; set enable_bitmapscan = off;
select format('select count(*) from only %s', oid::regclass) from pg_class
 where relkind in ('r','m','t') and relpersistence = 'p' and relispopulated
 and not exists (select from pg_locks where relation = pg_class.oid and mode = 'AccessExclusiveLock' and pid is null
  and database = (select oid from pg_database where datname = current_database()))
 order by oid
\gexec
`

// tryOut starts the server and runs script in every database, and then more in the
// same place.
func tryOut(ctx context.Context, r pg.Runner, dir string, m *repo.Manifest, owner pg.Owner, script string, more ...func(ctx context.Context, in pg.Instance, db string, rep *Report) error) (*Report, error) {
	in, err := r.Start(ctx, pg.ServerOptions{
		DataDir: dir, ConfigFile: filepath.Join(dir, confFile), HBAFile: filepath.Join(dir, hbaFile),
		IdentFile: filepath.Join(dir, identFile), Superuser: m.Postgres.Superuser, Owner: owner,
	})
	if err != nil {
		return nil, err
	}
	defer in.Kill()
	out, _, err := in.SQL(ctx, in.Database(), "show data_directory;")
	if err != nil {
		return nil, err
	}
	if got := strings.TrimSpace(out); got != dir {
		return nil, fmt.Errorf("the restored server opened %q instead of %q", got, dir)
	}
	out, _, err = in.SQL(ctx, in.Database(), "select system_identifier from pg_control_system();")
	if err != nil {
		return nil, err
	}
	if got := strings.TrimSpace(out); got != m.Postgres.SystemIdentifier {
		return nil, &repo.DamagedError{Err: fmt.Errorf("the restored server has system identifier %s, the backup says %s", got, m.Postgres.SystemIdentifier)}
	}
	rep := &Report{}
	out, _, err = in.SQL(ctx, in.Database(), "select to_json(datname::text) from pg_database where not datallowconn and datname <> 'template0' order by datname;")
	if err != nil {
		return nil, err
	}
	for db := range strings.Lines(out) {
		rep.Warnings = append(rep.Warnings, fmt.Sprintf("database %s was not read, because it doesn't allow connections", strings.TrimSpace(db)))
	}
	out, _, err = in.SQL(ctx, in.Database(), "select encode(textsend(datname::text), 'hex') from pg_database where datallowconn order by datname;")
	if err != nil {
		return nil, err
	}
	for db := range strings.Lines(out) {
		name, err := hex.DecodeString(strings.TrimSpace(db)) // it may contain anything, even a new line
		if err != nil {
			return nil, err
		}
		db = string(name)
		counts, warn, err := in.SQL(ctx, db, script)
		if err != nil {
			return nil, fmt.Errorf("read database %q: %w", db, err)
		}
		rep.Databases++
		if warn != "" {
			rep.Said = append(rep.Said, warn)
		}
		for c := range strings.Lines(counts) {
			n, err := strconv.ParseInt(strings.TrimPrefix(strings.TrimSpace(c), "COPY "), 10, 64)
			if err != nil {
				return nil, fmt.Errorf("read database %q: unexpected output %q", db, c)
			}
			rep.Relations++
			rep.Rows += n
		}
		for _, f := range more {
			if err := f(ctx, in, db, rep); err != nil {
				return nil, fmt.Errorf("check database %q: %w", db, err)
			}
		}
	}
	stopCtx, cancel := context.WithTimeout(ctx, time.Hour) // the final checkpoint can take long
	defer cancel()
	if err := in.Stop(stopCtx); err != nil {
		return nil, err
	}
	return rep, nil
}
