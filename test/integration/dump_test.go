//go:build integration

package integration

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// newDumpServer has a second account that may read everything.
func newDumpServer(t *testing.T, image, extra string) *server {
	t.Helper()
	s := newServer(t, image, 2)
	s.sql("create role dumper login password '" + password + "'")
	s.sql("grant pg_read_all_data to dumper")
	f, _ := os.OpenFile(filepath.Join(s.dir, "pgpass"), os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString("*:*:*:dumper:" + password + "\n")
	f.Close()
	s.writeConfig(s3Addr, "dump_user = \"dumper\"\n"+extra)
	return s
}

// A dump, loaded with the printed commands into an empty server, also of a
// newer version.
func TestDump(t *testing.T) {
	for _, c := range []struct{ image, to, compression string }{
		{"postgres:17", "postgres:19", "zstd:1"}, {"postgres:18.6-alpine", "postgres:18.6-alpine", "lz4"}, {"postgres:19", "postgres:19", "none"},
	} {
		t.Run(c.image, func(t *testing.T) {
			t.Parallel()
			s := newDumpServer(t, c.image, "compression = \""+c.compression+"\"\ndump_exclude = [\"scratch\"]")
			s.sql("create role app login password 'x'")
			s.sql("alter table pgbench_accounts owner to app")
			s.sql("alter database postgres set work_mem = '5MB'")
			s.sql("create database scratch")
			const odd = `we ird"='\x`
			s.sql(`create database "we ird""='\x" owner app`)
			mustDocker(t, "exec", s.container, "psql", "-XU", "postgres", "-d", `dbname='we ird"=\'\\x'`, "-c", "create table t as select 42 as x")
			want := s.sql(checksum)
			id := s.backupClass("dump")
			s.expectClean()
			if slots := s.sql("select count(*) from pg_replication_slots"); slots != "0" {
				t.Errorf("a dump left %s slots", slots)
			}
			objs, err := testStore().List(t.Context(), "it/dump/"+s.name+"/"+id+"/")
			if err != nil || len(objs) < 5 {
				t.Fatal(objs, err)
			}
			docker("rm", "-f", "-v", s.container)

			dir, _ := filepath.EvalSymlinks(s.dir) // as pgstash prints it
			to := filepath.Join(dir, "dump")
			out := s.pgstash("restore", s.name, "--config", s.config, "--key", s.keys[1], "--backup", "latest-dump", "--to", to, "--docker-image", c.to, "--min-free-gb", "0.5")
			if !strings.Contains(out, odd) || strings.Contains(out, "scratch") {
				t.Errorf("unexpected output: %s", out)
			}
			n := s.container + "-new"
			mustDocker(t, "run", "-d", "--init", "--name", n, "--network", "none", "--memory", "500m", "-e", "POSTGRES_HOST_AUTH_METHOD=trust", c.to)
			t.Cleanup(func() { docker("rm", "-f", "-v", n) })
			eventually(t, "the new server", func() bool {
				_, err := docker("exec", n, "psql", "-h", "127.0.0.1", "-U", "postgres", "-c", "select 1")
				return err == nil
			})
			mustDocker(t, "cp", to, n+":/dump")
			mustDocker(t, "exec", n, "chown", "-R", "postgres", "/dump")
			ran := 0
			for line := range strings.Lines(out) {
				cmd := strings.TrimSpace(line)
				if !strings.HasPrefix(cmd, "psql ") && !strings.HasPrefix(cmd, "pg_restore ") {
					continue
				}
				ran++
				if !strings.Contains(cmd, "-h NEW_HOST -p NEW_PORT") {
					t.Errorf("this command could reach a live server: %s", cmd)
				}
				if _, err := docker("exec", "--user", "postgres", n, "sh", "-c", strings.NewReplacer(to, "/dump", "NEW_HOST", "127.0.0.1", "NEW_PORT", "5432", "NEW_SUPERUSER", "postgres").Replace(cmd)); err != nil {
					t.Fatal(err)
				}
			}
			if ran != 3 {
				t.Errorf("ran %d commands, want 3:\n%s", ran, out)
			}
			q := func(db, sql string) string {
				return mustDocker(t, "exec", n, "psql", "-XAt", "-U", "postgres", "-d", db, "-c", sql)
			}
			if got := q("postgres", checksum); got != want {
				t.Errorf("restored %s, want %s", got, want)
			}
			if got := q("postgres", "select tableowner, current_setting('work_mem') from pg_tables where tablename = 'pgbench_accounts'"); got != "app|5MB" {
				t.Errorf("owner and settings: %s", got)
			}
			if got := q(`dbname='we ird"=\'\\x'`, "select x from t"); got != "42" {
				t.Errorf("got %s", got)
			}
		})
	}
}

// Nothing may be published unless every program succeeded.
func TestFailedDumps(t *testing.T) {
	t.Parallel()
	s := newDumpServer(t, "postgres:18", "")
	fails := func(what, want string) {
		t.Helper()
		if _, err := s.try("backup", s.name, "--config", s.config, "--class", "dump"); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", what, err)
		}
		s.expectClean()
	}
	s.sql("create table secret (x int)")
	s.sql("alter table secret enable row level security")
	fails("row-level security", "row-level security")
	s.sql("drop table secret")

	// The server ends the connection in the middle of the data.
	s.sql("create table slow as select g, repeat(md5(g::text), 20) as x from generate_series(1, 400000) g")
	result := make(chan error, 1)
	start := func() {
		go func() { _, err := s.try("backup", s.name, "--config", s.config, "--class", "dump"); result <- err }()
		eventually(t, "the dump to read data", func() bool {
			return s.sql("select count(*) from pg_stat_progress_copy") == "1"
		})
	}
	start()
	s.sql("select pg_terminate_backend(pid) from pg_stat_progress_copy")
	if err := <-result; err == nil || !strings.Contains(err.Error(), "pg_dump failed") {
		t.Errorf("a dump that lost its connection: %v", err)
	}
	s.expectClean()

	// pgstash is killed: the next run removes what is left.
	cmd := exec.Command(hostBin, "backup", s.name, "--config", s.config, "--class", "dump")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the dump to read data", func() bool { return s.sql("select count(*) from pg_stat_progress_copy") == "1" })
	cmd.Process.Kill()
	cmd.Wait()

	// Storage goes away.
	p := newProxy(t)
	s.writeConfig(p.l.Addr().String(), `dump_user = "dumper"`)
	p.max = 3 << 20
	fails("storage outage", "dump")
	if !p.isDown() {
		t.Error("the outage did not happen")
	}
	eventually(t, "the dump to end", func() bool { return s.sql("select count(*) from pg_stat_activity where usename = 'dumper'") == "0" })

	s.writeConfig(s3Addr, "")
	if out := s.pgstash("list", s.name, "--config", s.config); !strings.Contains(out, "No backups") {
		t.Errorf("a failed dump was published:\n%s", out)
	}
}
