package restore

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os/exec"
	"strings"

	"github.com/ankasoft/pgstash/internal/backup"
	"github.com/ankasoft/pgstash/internal/fsutil"
	"github.com/ankasoft/pgstash/internal/pg"
	"github.com/ankasoft/pgstash/internal/repo"
)

// Try restores the last backup of a chain, tests it more thoroughly than Run, and
// deletes it again, whatever the result is. A repo.DamagedError means that the backup
// is bad. After any other error, nothing is known about it.
//
// It runs code from the backup as a superuser of the restored server, for example the
// functions of an index. o.Runner must therefore be a container.
func Try(ctx context.Context, r *repo.Repo, chain []*repo.Manifest, o Options, log *slog.Logger) (*Report, error) {
	watched, cancel := fsutil.WatchFree(ctx, existingParent(o.Target), o.MinFree)
	defer cancel()
	rep, err := try(watched, r, chain, o, log)
	if cause := context.Cause(watched); err != nil && ctx.Err() == nil && cause != nil {
		return nil, fmt.Errorf("the test was stopped: %w", cause)
	}
	return rep, err
}

func try(ctx context.Context, r *repo.Repo, chain []*repo.Manifest, o Options, log *slog.Logger) (_ *Report, err error) {
	m := chain[len(chain)-1]
	f, err := fetch(ctx, r, chain, o, log)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, f.close()) }()
	if _, err := setAside(f.data); err != nil {
		return nil, err
	}
	prepared, err := maxPrepared(ctx, o.Runner, f.data, f.owner)
	if err != nil {
		return nil, err
	}
	if err := writeConfig(f.data, f.data, f.owner, prepared); err != nil {
		return nil, err
	}
	log.Info("starting the restored server without network, reading everything and checking the indexes")
	rep, err := tryOut(ctx, o.Runner, f.data, m, f.owner, copyTables, checkRelations)
	if err != nil {
		return nil, blameServer(err, m)
	}
	if saved := m.File(backup.FileSettings); saved != nil && len(f.files) == 0 {
		rep.Warnings = append(rep.Warnings, "the configuration files from outside the data directory could not be read. The data is not affected")
	}
	return rep, nil
}

// SmallestFile is enough to find out whether a key opens a backup.
const SmallestFile = backup.FileManifest

// Discard reads a file only to check it.
func Discard(r io.Reader) error { _, err := io.Copy(io.Discard, r); return err }

// copyTables reads every value of every table. Unlike count(*), it also notices when
// a part of a long value is missing. Prepared transactions could hold a lock that makes
// this wait forever, and nobody needs them in a copy that is deleted afterwards.
const copyTables = `\set QUIET on
select format('rollback prepared %L', gid) from pg_prepared_xacts where database = current_database()
\gexec
\set QUIET off
select format('copy (select * from only %s) to ''/dev/null''', oid::regclass) from pg_class
 where relkind in ('r','m') and relpersistence = 'p' and relispopulated order by oid
\gexec
`

// checkOtherIndexes is for a server that sorts text differently. Then only indexes
// without text can be checked. Functions and conditions could compare text, too, so the
// order of such an index is checked, but not whether rows are missing.
const checkOtherIndexes = `select format('select bt_index_check(%L::regclass, %L)', i.indexrelid::regclass, i.indexprs is null and i.indpred is null)
 from pg_index i join pg_class c on c.oid = i.indexrelid join pg_am a on a.oid = c.relam
 where a.amname = 'btree' and c.relkind = 'i' and c.relpersistence = 'p' and i.indisvalid and i.indisready
 and not exists (select from unnest(i.indcollation::oid[]) o where o not in (0, 'pg_catalog."C"'::regcollation, 'pg_catalog."POSIX"'::regcollation))
\gexec
`

// sameOrder finds out whether text is sorted as on the original server. If not, a good
// index looks damaged. The query fails if this machine lacks a collation, which means no.
const sameOrder = `select not exists (select from pg_database where datname = current_database()
  and datcollversion is distinct from pg_database_collation_actual_version(oid))
 and not exists (select from pg_collation where oid in (select unnest(indcollation::oid[]) from pg_index)
  and collversion is distinct from pg_collation_actual_version(oid) and collprovider in ('c','i'));
`

func checkRelations(ctx context.Context, in pg.Instance, db string, rep *Report) error {
	out, _, err := in.SQL(ctx, db, sameOrder)
	if ctx.Err() != nil {
		return err
	}
	same := err == nil && strings.TrimSpace(out) == "t"
	indexes := "--heapallindexed" // finds rows that are missing in an index
	if !same {
		indexes = "--exclude-index=*"
	}
	out, err = in.Program(ctx, "pg_amcheck", db, "--install-missing", indexes)
	var e *exec.ExitError
	if errors.As(err, &e) && e.ExitCode() == 2 { // it found something
		return &repo.DamagedError{Err: errors.New(shorten(strings.TrimSpace(out), 1500))}
	}
	if err != nil || same {
		return err
	}
	rep.Warnings = append(rep.Warnings, fmt.Sprintf("the text indexes of database %q were not checked, because this Docker image sorts text differently from the original server. Set docker_image to the image of that server, or to one with the same system version", db))
	_, _, err = in.SQL(ctx, db, checkOtherIndexes)
	return err
}

func shorten(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "..."
	}
	return s
}

// blameServer decides whether the backup or the Docker image is the reason why the
// restored server didn't pass.
func blameServer(err error, m *repo.Manifest) error {
	text := err.Error()
	for _, s := range []string{
		"could not access file", "could not load library", "is incompatible with the operating system", "incompatible with operating system", "not recognized by setlocale",
		"must be loaded via \"shared_preload_libraries\"", "must be preloaded", "could not load locale", "could not create locale", "custom resource manager",
	} {
		if strings.Contains(text, s) {
			hint := "The Docker image lacks something that the original server has, such as an extension or a language. Set docker_image to an image that has it."
			if m.Postgres.Image != "" {
				hint += " The original server uses " + m.Postgres.Image
			}
			return fmt.Errorf("%w\n%s", errors.New(text), hint) // no longer the backup's fault
		}
	}
	var start *pg.StartError
	var e *exec.ExitError
	switch {
	case strings.Contains(text, "No space left"):
		return errors.New(text)
	case errors.As(err, &start), errors.As(err, &e) && e.ExitCode() == 3: // psql: an error in the script
		return &repo.DamagedError{Err: err}
	}
	return err
}
