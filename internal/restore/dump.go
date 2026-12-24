package restore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/ankasoft/pgstash/internal/backup"
	"github.com/ankasoft/pgstash/internal/fsutil"
	"github.com/ankasoft/pgstash/internal/pg"
	"github.com/ankasoft/pgstash/internal/repo"
)

const globalsFile = "globals.sql"

var dumpFileRE = regexp.MustCompile(`^db\d{4,}\.dump$`)

// DumpResult describes the files of a downloaded dump.
type DumpResult struct {
	Dir       string
	Databases []backup.DumpedDatabase
}

// FetchDump downloads a dump into a new directory and reads every file to the
// end. It doesn't touch any server.
func FetchDump(ctx context.Context, r *repo.Repo, m *repo.Manifest, o Options, log *slog.Logger) (*DumpResult, error) {
	ctx, cancel := fsutil.WatchFree(ctx, existingParent(o.Target), o.MinFree)
	defer cancel()
	res, err := fetchDump(ctx, r, m, o, log)
	if err != nil && context.Cause(ctx) != nil {
		return nil, fmt.Errorf("restore stopped: %w", context.Cause(ctx))
	}
	return res, err
}

func fetchDump(ctx context.Context, r *repo.Repo, m *repo.Manifest, o Options, log *slog.Logger) (*DumpResult, error) {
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
	free, err := fsutil.Free(parent)
	if err != nil {
		return nil, err
	}
	if need := m.StoredBytes(); free-need < o.MinFree {
		return nil, fmt.Errorf("the dump needs about %s plus a reserve of %s, but only %s is free in %s", fsutil.Size(need), fsutil.Size(o.MinFree), fsutil.Size(free), parent)
	}
	if err := r.CheckObjects(ctx, m); err != nil {
		return nil, fmt.Errorf("backup %s is incomplete: %w", m.ID, err)
	}
	work := target + ".pgstash-partial"
	unlock, err := prepare(ctx, work, o.mark, o.Runner)
	if err != nil {
		return nil, err
	}
	defer unlock()
	defer os.RemoveAll(work)
	data := filepath.Join(work, "data")
	if err := os.Mkdir(data, 0o700); err != nil {
		return nil, err
	}

	r, done := reportProgress(r, m.StoredBytes(), log)
	defer done()
	res := &DumpResult{Dir: target}
	err = r.ReadFile(ctx, m, backup.FileIndex, o.Identities, func(rd io.Reader) error {
		return unpack(rd, ".zst", func(rd io.Reader) error { return json.NewDecoder(rd).Decode(&res.Databases) })
	})
	if err != nil {
		return nil, err
	}
	if len(res.Databases) == 0 {
		return nil, errors.New("the dump contains no database")
	}
	x, err := newExtractor(data, nil)
	if err != nil {
		return nil, err
	}
	defer x.close()
	log.Info("downloading", "id", m.ID, "databases", len(res.Databases), "size", fsutil.Size(m.StoredBytes()))
	err = r.ReadFile(ctx, m, backup.FileGlobals, o.Identities, func(rd io.Reader) error {
		return unpack(rd, ".zst", func(rd io.Reader) error { return x.file(globalsFile, 0o600, rd) })
	})
	if err != nil {
		return nil, err
	}
	for _, d := range res.Databases {
		if !dumpFileRE.MatchString(d.File) {
			return nil, fmt.Errorf("the dump has an invalid file name %q", d.File)
		}
		if err := r.ReadFile(ctx, m, d.File, o.Identities, func(rd io.Reader) error { return x.file(d.File, 0o600, rd) }); err != nil {
			return nil, err
		}
		// Listing the content would only read the beginning.
		log.Info("reading the whole dump", "database", d.Name)
		p := filepath.Join(data, d.File)
		if err := o.Runner.Run(ctx, pg.Tool{Name: "pg_restore", Args: []string{"--file=/dev/null", p}, Mounts: []pg.Mount{{Path: p, ReadOnly: true}}}); err != nil {
			return nil, fmt.Errorf("database %q: %w", d.Name, err)
		}
	}
	return res, os.Rename(data, target)
}

// NewServer stands for the options that select the server to load a dump into.
// They are spelled out, because without them the programs would use whatever the
// shell is set up for, and that may be the live server.
const NewServer = "-h NEW_HOST -p NEW_PORT -U NEW_SUPERUSER"

// Commands returns the shell commands that load the dump into a new server.
// NewServer has to be replaced in them.
func (r *DumpResult) Commands() []string {
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
	out := []string{"psql " + NewServer + " -X -d postgres -f " + quote(filepath.Join(r.Dir, globalsFile))}
	for _, d := range r.Databases {
		cmd := "pg_restore " + NewServer + " --create"
		if d.Name == "postgres" { // every new server has it already
			cmd += " --clean --if-exists"
		}
		out = append(out, cmd+" -d template1 "+quote(filepath.Join(r.Dir, d.File)))
	}
	return out
}
