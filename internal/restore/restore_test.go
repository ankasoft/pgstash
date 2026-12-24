package restore

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klauspost/compress/gzip"
	"github.com/klauspost/compress/zstd"
	"github.com/pierrec/lz4/v4"

	"github.com/ankasoft/pgstash/internal/pg"
	"github.com/ankasoft/pgstash/internal/repo"
)

func archive(t *testing.T, hs ...tar.Header) io.Reader {
	t.Helper()
	var b bytes.Buffer
	z, _ := zstd.NewWriter(&b)
	w := tar.NewWriter(z)
	for _, h := range hs {
		if h.Typeflag == tar.TypeReg {
			h.Size = 4
		}
		if err := w.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			w.Write([]byte("data"))
		}
	}
	w.Close()
	z.Close()
	return &b
}

func TestUntar(t *testing.T) {
	dir := t.TempDir()
	x, err := newExtractor(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer x.close()
	err = x.untar("sub", ".zst")(archive(t,
		tar.Header{Name: "base/", Typeflag: tar.TypeDir, Mode: 0o700},
		tar.Header{Name: "./base/1", Typeflag: tar.TypeReg, Mode: 0o4777},
		tar.Header{Name: "deep/er/2", Typeflag: tar.TypeReg, Mode: 0o600}))
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"sub/base/1", "sub/deep/er/2"} {
		fi, err := os.Stat(filepath.Join(dir, n))
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode()&0o027 != 0 || fi.Mode()&os.ModeSetuid != 0 {
			t.Errorf("%s has mode %v", n, fi.Mode())
		}
	}
}

func TestUntarRefusesUnsafeArchives(t *testing.T) {
	file := func(n string) tar.Header { return tar.Header{Name: n, Typeflag: tar.TypeReg, Mode: 0o600} }
	for name, hs := range map[string][]tar.Header{
		"parent path":   {file("../evil")},
		"inner parent":  {file("a/../../evil")},
		"absolute path": {file("/evil")},
		"symlink":       {{Name: "link", Linkname: "/etc", Typeflag: tar.TypeSymlink}, file("link/evil")},
		"hard link":     {file("a"), {Name: "b", Linkname: "a", Typeflag: tar.TypeLink}},
		"same file":     {file("a"), file("a")},
		"empty":         {},
	} {
		t.Run(name, func(t *testing.T) {
			parent := t.TempDir()
			dir := filepath.Join(parent, "target")
			os.Mkdir(dir, 0o700)
			x, err := newExtractor(dir, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer x.close()
			if err := x.untar(".", ".zst")(archive(t, hs...)); err == nil {
				t.Error("accepted")
			} else {
				t.Log(err)
			}
			if es, _ := os.ReadDir(parent); len(es) != 1 {
				t.Error("wrote outside the target")
			}
		})
	}
}

func TestSettingsFromTheBackupAreNotUsed(t *testing.T) {
	dir := t.TempDir()
	for _, n := range []string{"postgresql.conf", "postgresql.auto.conf", "standby.signal"} {
		os.WriteFile(filepath.Join(dir, n), []byte("restore_command = 'evil'\n"), 0o600)
	}
	saved, err := setAside(dir)
	if err != nil || strings.Join(saved, " ") != "postgresql.auto.conf.from-backup standby.signal.from-backup" {
		t.Fatalf("%v %v", saved, err)
	}
	if err := writeConfig(dir, "/it's/here", pg.Owner{UID: os.Geteuid()}, 7); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(dir, confFile))
	if s := string(b); strings.Contains(s, "evil") || strings.Contains(s, "include") || !strings.Contains(s, "data_directory = '/it''s/here'") || !strings.Contains(s, "\nmax_prepared_transactions = 7\n") {
		t.Errorf("unexpected configuration:\n%s", b)
	}
}

func TestParsePrepared(t *testing.T) {
	if n, err := parsePrepared("max_wal_senders setting:              10\nmax_prepared_xacts setting:           25\n"); n != 25 || err != nil {
		t.Error(n, err)
	}
	if _, err := parsePrepared("something else\n"); err == nil {
		t.Error("accepted")
	}
}

func TestCheckSpace(t *testing.T) {
	m := &repo.Manifest{Postgres: repo.Postgres{StartLSN: "0/1000028", EndLSN: "1/0", RestoredBytes: 1 << 20}}
	if err := checkSpace(t.TempDir(), []*repo.Manifest{m}, 0); err != nil {
		t.Error(err)
	}
	m.Postgres.RestoredBytes = 1 << 55
	if err := checkSpace(t.TempDir(), []*repo.Manifest{m}, 0); err == nil {
		t.Error("a backup larger than the disk was accepted")
	}
	m.Postgres.EndLSN = "nonsense"
	if err := checkSpace(t.TempDir(), []*repo.Manifest{m}, 0); err == nil {
		t.Error("an invalid position was accepted")
	}
}

func TestUnpack(t *testing.T) {
	want := strings.Repeat("some data ", 100_000)
	for ext, wrap := range map[string]func(io.Writer) io.WriteCloser{
		".gz":  func(w io.Writer) io.WriteCloser { return gzip.NewWriter(w) },
		".lz4": func(w io.Writer) io.WriteCloser { return lz4.NewWriter(w) },
		".zst": func(w io.Writer) io.WriteCloser { z, _ := zstd.NewWriter(w); return z },
	} {
		var b bytes.Buffer
		w := wrap(&b)
		io.WriteString(w, want)
		w.Close()
		read := func(r io.Reader) (got string, err error) {
			err = unpack(r, ext, func(r io.Reader) error { b, err := io.ReadAll(r); got = string(b); return err })
			return got, err
		}
		whole := b.Bytes()
		if got, err := read(bytes.NewReader(whole)); err != nil || got != want {
			t.Errorf("%s: got %d bytes, %v", ext, len(got), err)
		}
		if _, err := read(bytes.NewReader(whole[:len(whole)/2])); err == nil {
			t.Errorf("%s: half an archive was accepted", ext)
		}
	}
	if err := unpack(strings.NewReader(""), ".xz", nil); err == nil {
		t.Error("an unknown format was accepted")
	}
}

type idle struct{ pg.Runner }

func (idle) Reap(context.Context) error { return nil }

func TestWorkingDirectory(t *testing.T) {
	work := filepath.Join(t.TempDir(), "data.pgstash-partial")
	os.Mkdir(work, 0o700)
	os.WriteFile(filepath.Join(work, "precious"), nil, 0o600)
	if _, err := prepare(t.Context(), work, "", idle{}); err == nil {
		t.Fatal("someone else's directory was taken")
	}
	if _, err := os.Stat(filepath.Join(work, "precious")); err != nil {
		t.Fatal(err)
	}
	os.Remove(filepath.Join(work, "precious"))
	unlock, err := prepare(t.Context(), work, "", idle{}) // empty
	if err != nil {
		t.Fatal(err)
	}
	if _, err := prepare(t.Context(), work, "", idle{}); err == nil {
		t.Error("two restores into the same directory")
	}
	unlock() // as if it was killed
	os.WriteFile(filepath.Join(work, "leftover"), nil, 0o600)
	unlock, err = prepare(t.Context(), work, "", idle{})
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if _, err := os.Stat(filepath.Join(work, "leftover")); err == nil {
		t.Error("the leftovers are still there")
	}
}

// A restore and a restore test never delete what the other one left behind.
func TestWorkingDirectoryOfAnotherKind(t *testing.T) {
	target := filepath.Join(t.TempDir(), "copy")
	left := func(mark string) string {
		f := filepath.Join(target+partial, "data")
		os.MkdirAll(f, 0o700)
		os.WriteFile(filepath.Join(target+partial, mark), nil, 0o600)
		return f
	}
	data := left(stagingMark)
	if err := RemoveAbandoned(t.Context(), target, idle{}); err == nil {
		t.Error("a test removed a restore")
	}
	if _, err := os.Stat(data); err != nil {
		t.Error(err)
	}
	os.RemoveAll(target + partial)
	left(trialMark)
	if _, err := prepare(t.Context(), target+partial, "", idle{}); err == nil {
		t.Error("a restore removed a test")
	}
	if err := empty(target+partial, trialMark); err != nil {
		t.Error(err)
	}
	if es, _ := os.ReadDir(target + partial); len(es) != 1 || es[0].Name() != trialMark {
		t.Error(es)
	}
	if err := RemoveAbandoned(t.Context(), target, idle{}); err != nil {
		t.Error(err)
	}
	if _, err := os.Stat(target + partial); err == nil {
		t.Error("the leftovers are still there")
	}
}

// The texts are from pg_amcheck 17 and 18.
func TestSortOut(t *testing.T) {
	const (
		function = "btree index \"app.public.fi\":\n    ERROR:  42P01: relation \"public.lookup\" does not exist\n    LINE 1: SELECT 1 from public.lookup\nquery was: SELECT 1\nFROM x\n"
		page     = "btree index \"app.public.bi\":\n    ERROR:  XX001: invalid page in block 2 of relation base/16384/16398\n    LOCATION:  WaitReadBuffers, bufmgr.c:1558\nquery was: SELECT 1\n"
		row      = "heap table \"app.public.c\", block 1, offset 3:\n    data begins at offset 205 beyond the tuple length 79\n"
		memory   = "btree index \"app.public.bi\":\n    ERROR:  53200: out of memory\n    DETAIL:  Failed on request of size 8.\nquery was: SELECT 1\n"
		lost     = "heap table \"app.public.c\":\n    server closed the connection unexpectedly\n    \tThis probably means the server terminated abnormally\n"
	)
	for name, c := range map[string]struct {
		out       string
		bad, fail bool
		warnings  int
	}{
		"function":   {function, false, false, 1},
		"page":       {function + page, true, true, 0},
		"row":        {row + memory, true, true, 0},
		"memory":     {function + memory, false, true, 0},
		"no answer":  {"", false, true, 0},
		"lost":       {lost, false, true, 0},
		"page, lost": {page + lost, true, true, 0},
	} {
		rep := &Report{}
		err := sortOut(c.out, "app", rep)
		var d *repo.DamagedError
		if errors.As(err, &d) != c.bad || (err != nil) != c.fail || len(rep.Warnings) != c.warnings || len(rep.Said) != c.warnings {
			t.Errorf("%s: %v %+v", name, err, rep)
		}
	}
}

func TestWhoIsToBlame(t *testing.T) {
	m := &repo.Manifest{Postgres: repo.Postgres{Image: "postgis/postgis:18"}}
	bad := func(err error) bool { var d *repo.DamagedError; return errors.As(err, &d) }
	exit := func(code string) error { return exec.Command("sh", "-c", "exit "+code).Run() }
	for name, c := range map[string]struct {
		err  error
		want bool
	}{
		"damaged page":      {fmt.Errorf("psql failed: %w\nERROR:  invalid page in block 3", exit("3")), true},
		"does not start":    {&pg.StartError{Log: "PANIC: could not locate a valid checkpoint record", Code: 1}, true},
		"Docker is gone":    {&pg.StartError{Log: "LOG: redo starts", Code: -1}, false},
		"start was killed":  {&pg.StartError{Log: "LOG: redo starts", Code: 137}, false},
		"out of memory, 2":  {&pg.StartError{Log: "LOG: startup process (PID 27) was terminated by signal 9: Killed", Code: 1}, false},
		"crash":             {&pg.StartError{Log: "LOG: startup process (PID 27) was terminated by signal 11: Segmentation fault", Code: 1}, true},
		"was stopped":       {&pg.StartError{Log: "LOG: received fast shutdown request", Code: 1}, false},
		"other encoding":    {fmt.Errorf("psql failed: %w\nERROR:  22P05: character has no equivalent", exit("3")), false},
		"damage, then full": {errors.Join(&repo.DamagedError{Err: errors.New("btree index")}, errors.New("No space left on device")), true},
		"amcheck":           {&repo.DamagedError{Err: errors.New("btree index")}, true},
		"out of memory":     {fmt.Errorf("psql failed: %w\nERROR:  53200: out of memory", exit("3")), false},
		"damage with code":  {fmt.Errorf("psql failed: %w\npsql:x:3: ERROR:  XX001: invalid page in block 3", exit("3")), true},
		"impossible value":  {fmt.Errorf("psql failed: %w\nERROR:  22008: timestamp out of range", exit("3")), true},
		"missing extension": {fmt.Errorf("psql failed: %w\nERROR:  could not access file \"$libdir/postgis-3\"", exit("3")), false},
		"missing locale":    {&pg.StartError{Log: `FATAL: database locale is incompatible with operating system`, Code: 1}, false},
		"container killed":  {fmt.Errorf("psql failed: %w", exit("137")), false},
		"disk full":         {fmt.Errorf("psql failed: %w\nNo space left on device", exit("3")), false},
	} {
		got := blameServer(c.err, m)
		if bad(got) != c.want {
			t.Errorf("%s: %v", name, got)
		}
		if strings.Contains(got.Public, "ERROR") || strings.Contains(got.Public, "PANIC") || strings.Contains(got.Public, "exit status") {
			t.Errorf("%s: public: %s", name, got.Public)
		}
		if strings.HasPrefix(name, "missing") && !strings.Contains(got.Error(), "postgis/postgis:18") {
			t.Errorf("%s: no hint: %v", name, got)
		}
	}
	if !bad(blameTool(exit("1"))) || bad(blameTool(exit("125"))) || blameTool(nil) != nil {
		t.Error("blameTool")
	}
	if _, err := os.Open("/does/not/exist"); bad(blame(err)) || !bad(blame(io.ErrUnexpectedEOF)) {
		t.Error("blame")
	}
}
