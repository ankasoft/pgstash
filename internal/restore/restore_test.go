package restore

import (
	"archive/tar"
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"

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
	err = x.untar("sub")(archive(t,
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
			if err := x.untar(".")(archive(t, hs...)); err == nil {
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
	if err := writeConfig(dir, "/it's/here", pg.Owner{UID: os.Geteuid()}); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(dir, confFile))
	if s := string(b); strings.Contains(s, "evil") || strings.Contains(s, "include") || !strings.Contains(s, "data_directory = '/it''s/here'") {
		t.Errorf("unexpected configuration:\n%s", b)
	}
}

func TestCheckSpace(t *testing.T) {
	m := &repo.Manifest{Postgres: repo.Postgres{StartLSN: "0/1000028", EndLSN: "1/0", RestoredBytes: 1 << 20}}
	if err := checkSpace(t.TempDir(), m, 0); err != nil {
		t.Error(err)
	}
	m.Postgres.RestoredBytes = 1 << 55
	if err := checkSpace(t.TempDir(), m, 0); err == nil {
		t.Error("a backup larger than the disk was accepted")
	}
	m.Postgres.EndLSN = "nonsense"
	if err := checkSpace(t.TempDir(), m, 0); err == nil {
		t.Error("an invalid position was accepted")
	}
}
