//go:build integration

package integration

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"testing"
)

// Backups must outlive pgstash: the steps in docs/format.md are run as written,
// with only age, zstd, tar and PostgreSQL's own programs.
func TestDocumentedManualRestore(t *testing.T) {
	t.Parallel()
	doc, err := os.ReadFile("../../docs/format.md")
	if err != nil {
		t.Fatal(err)
	}
	_, steps, ok := strings.Cut(string(doc), "## Restoring without pgstash")
	if ok {
		_, steps, ok = strings.Cut(steps, "```sh\n")
	}
	steps, _, ok2 := strings.Cut(steps, "```")
	if !ok || !ok2 || !strings.Contains(steps, "pg_verifybackup") {
		t.Fatal("can't find the steps in docs/format.md")
	}

	s := newServer(t, "postgres:18", 2)
	id := s.backup()
	files := filepath.Join(s.dir, "files")
	os.Mkdir(files, 0o755)
	st, ctx := testStore(), context.Background()
	objs, err := st.List(ctx, "it/full/"+s.name+"/"+id+"/")
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range objs {
		rc, err := st.Open(ctx, o.Key, 0)
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(rc)
		rc.Close()
		if err != nil {
			t.Fatal(err)
		}
		os.WriteFile(filepath.Join(files, path.Base(o.Key)), b, 0o644)
	}

	// The real age program, built for the container.
	gopath := filepath.Join(s.dir, "gopath")
	mod, err := exec.Command("go", "env", "GOMODCACHE").Output()
	if err != nil {
		t.Fatal(err)
	}
	arch := mustDocker(t, "version", "--format", "{{.Server.Arch}}")
	cmd := exec.Command("go", "install", "filippo.io/age/cmd/age@v1.4.0")
	cmd.Env = append(os.Environ(), "GOPATH="+gopath, "GOBIN=", "GOMODCACHE="+strings.TrimSpace(string(mod)), "GOOS=linux", "GOARCH="+arch, "CGO_ENABLED=0")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build age: %v\n%s", err, b)
	}
	bins, _ := filepath.Glob(filepath.Join(gopath, "bin", "*"))
	if len(bins) == 1 && filepath.Base(bins[0]) != "age" {
		bins[0] = filepath.Join(bins[0], "age")
	}

	m := s.newMachine("postgres")
	mustDocker(t, "exec", "--user", "0", m.name, "rm", "/usr/local/bin/pgstash")
	mustDocker(t, "cp", bins[0], m.name+":/usr/local/bin/age")
	mustDocker(t, "cp", files, m.name+":/restore/files")
	mustDocker(t, "cp", s.keys[1], m.name+":/restore/files/key.txt")
	mustDocker(t, "exec", "--user", "0", m.name, "chown", "-R", "postgres", "/restore")
	if out, err := m.sh("set -eo pipefail; cd /restore/files\n" + steps); err != nil {
		t.Fatal(err)
	} else if !strings.Contains(out, "successfully verified") {
		t.Fatalf("unexpected output: %s", out)
	}
}
