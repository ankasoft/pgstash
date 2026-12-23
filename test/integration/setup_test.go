//go:build integration

package integration

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ankasoft/pgstash/internal/check"
	"github.com/ankasoft/pgstash/internal/config"
	pgsetup "github.com/ankasoft/pgstash/internal/setup"
)

// The setup prepares a fresh server with another superuser than postgres, and what
// it makes is enough for physical backups and dumps.
func TestSetup(t *testing.T) {
	t.Parallel()
	name := runID + "-setup"
	mustDocker(t, "run", "-d", "--name", name, "--memory", "300m", "-e", "POSTGRES_PASSWORD="+password, "-e", "POSTGRES_USER=boss", "postgres:18", "-c", "log_statement=all")
	t.Cleanup(func() { docker("rm", "-f", "-v", name) })
	eventually(t, "PostgreSQL", func() bool {
		_, err := docker("exec", name, "pg_isready", "-h", "127.0.0.1", "-U", "boss")
		return err == nil
	})
	all := pgsetup.Find(t.Context())
	i := slices.IndexFunc(all, func(s pgsetup.Server) bool { return s.Container == name })
	if i < 0 {
		t.Fatalf("not found among %+v", all)
	}
	srv := all[i]
	look := func() *pgsetup.Info {
		t.Helper()
		info, err := srv.Look(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		return info
	}
	info := look()
	if info.Problem() != nil || info.Summaries || info.VersionNum/10000 != 18 || info.Bytes == 0 || info.NewRole() != "pgstash" {
		t.Fatalf("got %+v", info)
	}
	pw := pgsetup.NewPassword()
	create, err := pgsetup.CreateRole("pgstash", pw)
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Prepare(t.Context(), create); err != nil {
		t.Fatal(err)
	}
	if err := srv.Prepare(t.Context(), create); err == nil {
		t.Error("an existing role was changed")
	}
	c := &config.Config{SpoolDir: t.TempDir(), Servers: []config.Server{{Name: "x", DockerContainer: name, User: "pgstash", Dump: "daily", PasswordFile: writeSecret(t, "*:*:*:pgstash:"+pw)}}}
	c.Storage.Endpoint, c.Storage.Bucket = "http://"+s3Addr, bucket
	if err := c.Check(); err != nil {
		t.Fatal(err)
	}
	if _, err := check.Server(t.Context(), c, &c.Servers[0]); err == nil || !strings.Contains(err.Error(), "grant pg_read_all_data to pgstash") {
		t.Errorf("a dump without rights: %v", err)
	}
	for range 2 {
		if err := srv.Prepare(t.Context(), pgsetup.Settings("pgstash", false, true)...); err != nil {
			t.Fatal(err)
		}
	}
	note, err := check.Server(t.Context(), c, &c.Servers[0])
	if err != nil || strings.Contains(note, "summarize_wal") {
		t.Errorf("%q, %v", note, err)
	}
	if info := look(); !info.Summaries || info.NewRole() != "pgstash_2" {
		t.Errorf("got %+v", info)
	}
	out, errs, _ := command(20*time.Second, "docker", "logs", name)
	if log := out + errs; !strings.Contains(log, "create role pgstash") || strings.Contains(log, pw) {
		t.Error("the password is in the server's log, or nothing is")
	}
	// The right password works and another one doesn't, also where a container
	// trusts local connections.
	try := func(pw string) error {
		_, err := docker("run", "--rm", "--network", "container:"+name, "-e", "PGPASSWORD="+pw, "postgres:18", "sh", "-c", `psql -h "$(hostname -i)" -U pgstash -d postgres -c 'select 1'`)
		return err
	}
	if err := try(pw); err != nil {
		t.Error(err)
	}
	if try("wrong") == nil {
		t.Error("any password works")
	}
}

func writeSecret(t *testing.T, text string) string {
	f := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(f, []byte(text+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return f
}
