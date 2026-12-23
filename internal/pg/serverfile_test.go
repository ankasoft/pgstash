package pg

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestEnviron(t *testing.T) {
	t.Setenv("PGSTASH_SECRET_ACCESS_KEY", "secret")
	t.Setenv("PGSTASH_TEST_OTHER", "x")
	t.Setenv("OTHER", "kept")
	if e := strings.Join(Environ(), "\n"); strings.Contains(e, "PGSTASH_") || !strings.Contains(e, "OTHER=kept") {
		t.Error(e)
	}
}

func TestReadServerFile(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads as postgres")
	}
	dir := t.TempDir()
	read := func(name string) (string, error) {
		b, err := ReadServerFile(t.Context(), "", filepath.Join(dir, name))
		return string(b), err
	}
	text := "a = 'b'\n\n"
	odd := "$(id) 'x'\n.conf"
	os.WriteFile(filepath.Join(dir, odd), []byte(text), 0o600)
	os.WriteFile(filepath.Join(dir, "big"), make([]byte, MaxServerFile+1), 0o600)
	syscall.Mkfifo(filepath.Join(dir, "pipe"), 0o600)
	if got, err := read(odd); got != text || err != nil {
		t.Errorf("%q %v", got, err)
	}
	for name, want := range map[string]string{"big": "larger", "pipe": "regular", "none": "not found", ".": "regular"} {
		if _, err := read(name); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
