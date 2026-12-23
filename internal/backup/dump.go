package backup

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/ankasoft/pgstash/internal/config"
	"github.com/ankasoft/pgstash/internal/pg"
	"github.com/ankasoft/pgstash/internal/repo"
)

// Names of the files in a dump. The databases are in files named after their
// position in the index, because the manifest is not encrypted and must not
// reveal what they are called.
const (
	FileGlobals = "globals.sql.zst"
	FileIndex   = "databases.json.zst"
)

// DumpedDatabase is an entry in the index of a dump.
type DumpedDatabase struct {
	File string `json:"file"`
	Name string `json:"name"`
}

const listDatabases = `select coalesce(json_agg(datname order by datname), '[]') from pg_database where datallowconn and not datistemplate;`

// dump streams pg_dump of every database to storage, without using local disk.
func (x *Session) dump(ctx context.Context) (*repo.Manifest, error) {
	j, err := x.begin(ctx, repo.ClassDump)
	if err != nil {
		return nil, err
	}
	if err := j.info.SupportedVersion(); err != nil {
		return nil, err
	}
	if err := x.repo.Reachable(ctx); err != nil {
		return nil, fmt.Errorf("storage: %w", err)
	}
	if err := x.reading(repo.ClassDump); err != nil {
		return nil, err
	}
	if err := j.dump(ctx, x.server, x.repo.NewWriter(j.m, x.to), x.log); err != nil {
		return nil, err
	}
	x.published(j.m)
	return j.m, nil
}

func (j *job) dump(ctx context.Context, s *config.Server, w *repo.Writer, log *slog.Logger) error {
	// A dump keeps VACUUM from cleaning up as long as it runs.
	limit := time.Duration(s.DumpMaxMinutes) * time.Minute
	ctx, cancel := context.WithTimeoutCause(ctx, limit, fmt.Errorf("the dump took longer than dump_max_minutes (%d)", s.DumpMaxMinutes))
	defer cancel()

	out, err := j.t.Conn.SQL(ctx, j.t.Runner, listDatabases)
	if err != nil {
		return err
	}
	var names []string
	if err := json.Unmarshal([]byte(out), &names); err != nil {
		return fmt.Errorf("unexpected answer from the server: %w", err)
	}
	for _, x := range s.DumpExclude {
		i := slices.Index(names, x)
		if i < 0 {
			return fmt.Errorf("dump_exclude names the database %q, which does not exist", x)
		}
		names = slices.Delete(names, i, i+1)
	}
	if len(names) == 0 {
		return fmt.Errorf("there is no database to dump")
	}

	log.Info("dumping", "version", j.info.Version, "databases", len(names), "id", j.m.ID)
	// Roles first: without them a restored database has no owners.
	if err := j.stream(ctx, w, FileGlobals, true, log, "pg_dumpall", "--globals-only", "--no-password", "-l", s.Database); err != nil {
		return err
	}
	var index []DumpedDatabase
	for i, name := range names {
		d := DumpedDatabase{File: fmt.Sprintf("db%04d.dump", i+1), Name: name}
		err := j.stream(ctx, w, d.File, false, log, "pg_dump", "--format=custom", "--compress="+s.Compression, "--no-password",
			"--lock-wait-timeout=60s", "--dbname="+conninfo(name))
		if err != nil {
			return fmt.Errorf("database %q: %w", name, err)
		}
		index = append(index, d)
	}
	j.m.EndedAt = time.Now().UTC().Truncate(time.Second)
	b, err := json.MarshalIndent(index, "", "  ")
	if err != nil {
		return err
	}
	if err := addCompressed(ctx, w, FileIndex, strings.NewReader(string(b)+"\n")); err != nil {
		return err
	}
	if err := w.Publish(ctx); err != nil {
		return fmt.Errorf("publish backup: %w", err)
	}
	return nil
}

// conninfo names a database safely, whatever characters it contains.
func conninfo(name string) string {
	return "dbname='" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(name) + "'"
}

// stream uploads the output of a program. The file counts only if the program
// succeeded: its output ends in the same way when it is killed.
func (j *job) stream(ctx context.Context, w *repo.Writer, file string, compress bool, log *slog.Logger, name string, args ...string) error {
	ctx, cancel := context.WithCancel(ctx)
	pr, pw := io.Pipe()
	done := make(chan error, 1)
	go func() {
		err := j.t.Runner.Run(ctx, pg.Tool{
			Name: name, Args: args, Env: j.t.Conn.Env(), Mounts: j.t.Conn.Mounts(), Stdout: pw,
			Warn: func(s string) { log.Warn(name+" warned", "message", s) },
		})
		pw.CloseWithError(err) // EOF if err is nil
		done <- err
	}()
	add := func(r io.Reader) error { return w.AddFile(ctx, file, r) }
	if compress {
		add = func(r io.Reader) error { return addCompressed(ctx, w, file, r) }
	}
	err := add(pr)
	pr.CloseWithError(io.ErrClosedPipe)
	cancel() // stops the program if the upload failed
	if toolErr := <-done; err == nil {
		err = toolErr
	}
	return err
}

func addCompressed(ctx context.Context, w *repo.Writer, name string, src io.Reader) error {
	return compressed(src, func(r io.Reader) error { return w.AddFile(ctx, name, r) })
}

// compressed passes the compressed form of src to add.
func compressed(src io.Reader, add func(io.Reader) error) error {
	pr, pw := io.Pipe()
	defer pr.Close() // unblocks the goroutine if the upload fails
	go func() {
		enc, err := zstd.NewWriter(pw, zstd.WithEncoderLevel(zstd.SpeedFastest), zstd.WithEncoderConcurrency(1))
		if err == nil {
			_, err = io.Copy(enc, src)
			if cerr := enc.Close(); err == nil {
				err = cerr
			}
		}
		pw.CloseWithError(err)
	}()
	return add(pr)
}
