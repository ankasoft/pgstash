//go:build integration

package integration

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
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
	_, section, _ := strings.Cut(string(doc), "## Restoring without pgstash")
	var steps []string
	for _, b := range strings.Split(section, "```sh\n")[1:] {
		code, _, _ := strings.Cut(b, "```")
		steps = append(steps, code)
	}
	if len(steps) != 2 || !strings.Contains(steps[0], "pg_verifybackup") || !strings.Contains(steps[1], "pg_combinebackup") {
		t.Fatal("can't find the steps in docs/format.md")
	}

	s := newServer(t, "postgres:18", 2)
	files := filepath.Join(s.dir, "files")
	os.Mkdir(files, 0o755)
	st, ctx := testStore(), context.Background()
	for i, class := range []string{"full", "daily"} {
		dir := filepath.Join(files, strconv.Itoa(i+1))
		os.Mkdir(dir, 0o755)
		key, _ := os.ReadFile(s.keys[1])
		os.WriteFile(filepath.Join(dir, "key.txt"), key, 0o644)
		objs, err := st.List(ctx, "it/"+class+"/"+s.name+"/"+s.backupClass(class)+"/")
		if err != nil || len(objs) == 0 {
			t.Fatal(len(objs), err)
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
			os.WriteFile(filepath.Join(dir, path.Base(o.Key)), b, 0o644)
		}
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
	mustDocker(t, "exec", "--user", "0", m.name, "chown", "-R", "postgres", "/restore")
	if out, err := m.sh("set -eo pipefail; cd /restore/files\n(cd 1\n" + steps[0] + ")\n(cd 2\n" + steps[0] + ")\n" + steps[1]); err != nil {
		t.Fatal(err)
	} else if strings.Count(out, "successfully verified") != 3 {
		t.Fatalf("unexpected output: %s", out)
	}
}
