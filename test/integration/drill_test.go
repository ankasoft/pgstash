//go:build integration

package integration

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func (s *server) restart() {
	s.t.Helper()
	mustDocker(s.t, "restart", s.container)
	eventually(s.t, "PostgreSQL", func() bool {
		_, err := docker("exec", s.container, "psql", "-U", "postgres", "-c", "select 1")
		return err == nil
	})
}

// drill runs a restore test with credentials that can only read. It returns the exit
// status and everything that was printed.
func (s *server) drill(args ...string) (int, string) {
	s.t.Helper()
	b, _ := os.ReadFile(s.config)
	conf, _, _ := strings.Cut(string(b), "[[server]]")
	secret, config := filepath.Join(s.dir, "reader-secret"), filepath.Join(s.dir, "drill.toml")
	os.WriteFile(secret, []byte(readerSecret), 0o600)
	conf = strings.NewReplacer(accessKey, readerKey, filepath.Join(s.dir, "secret"), secret).Replace(conf)
	conf += "[[drill]]\nserver = \"" + s.name + "\"\nkey_file = \"" + s.keys[1] + "\"\nwork_dir = \"" + filepath.Join(s.dir, "drill") + "\"\nmin_free_gb = 0.5\n"
	os.WriteFile(config, []byte(conf), 0o600)
	out, err := s.try(append(args, "--config", config)...)
	var e *exec.ExitError
	if errors.As(err, &e) {
		return e.ExitCode(), out + err.Error()
	}
	if err != nil {
		s.t.Fatal(err)
	}
	return 0, out
}

// expectDeleted checks that no restored data is left.
func (s *server) expectDeleted() {
	s.t.Helper()
	es, err := os.ReadDir(filepath.Join(s.dir, "drill", s.name))
	if err != nil {
		s.t.Fatal(err)
	}
	for _, e := range es {
		if e.Name() != "lock" && e.Name() != "state.json" {
			s.t.Errorf("%s is still there", e.Name())
		}
	}
}

func TestDrill(t *testing.T) {
	for _, image := range []string{"postgres:17", "postgres:18.6-alpine", "postgres:19"} {
		t.Run(image, func(t *testing.T) {
			t.Parallel()
			s := newServer(t, image, 1)
			s.sql("alter system set max_prepared_transactions = 5")
			s.restart()
			// Things that could get in the way: time limits, locks, code that runs when
			// someone connects, long values, and functions in an index.
			s.sql("create table long_values(id int, v text); alter table long_values alter v set storage external; insert into long_values select g, repeat(md5(g::text), 500) from generate_series(1, 50) g")
			s.sql("create function f(int) returns int immutable language sql return $1 + 1; create index on pgbench_accounts(f(aid)); create index on long_values(md5(v))")
			s.sql(`create materialized view "a View" as select count(*) from pgbench_accounts`)
			s.backup()
			s.sql("update pgbench_accounts set abalance = 7 where aid % 10 = 0")
			s.sql("begin; alter table pgbench_tellers add column x int; prepare transaction 'waiting'")
			s.sql("create database \"other db\"")
			mustDocker(t, "exec", s.container, "psql", "-U", "postgres", "-d", "other db", "-v", "ON_ERROR_STOP=1",
				"-c", "create table t as select generate_series(1, 100000) i",
				"-c", "alter database \"other db\" set statement_timeout = '1ms'", "-c", "alter database \"other db\" set default_transaction_read_only = on",
				"-c", "create function stop() returns event_trigger language plpgsql as $$ begin raise exception 'code from the backup'; end $$",
				"-c", "create event trigger stop on login execute function stop()")
			s.sql("create database \"dbname=template1\"")
			if image != "postgres:19" { // which doesn't allow it
				s.sql("create database \"new\nline\"")
			} else {
				s.sql("create database new_line")
			}
			s.sql("create table \"tablo ğ\"(t text); insert into \"tablo ğ\" values ('ğ €'); alter database postgres set client_encoding = 'LATIN1'")
			// An index with a function that doesn't work any more is no damage.
			s.sql("create table lookup(i int); create function broken(int) returns int immutable language plpgsql as $$ begin perform 1 from public.lookup; return $1; end $$; create index on pgbench_branches(broken(bid)); drop table lookup")
			// amcheck is there already, but not where programs look for it, and it is old.
			s.sql("create schema tools; create extension amcheck schema tools version '1.2'")
			s.sql("create table parent(i int); create table child() inherits(parent)")
			s.sql("alter database template1 allow_connections false")
			s.sql("begin; lock table child in access exclusive mode; alter table child add y int; prepare transaction 'child'")
			s.backupClass("daily")

			code, out := s.drill("check")
			if code != 0 || !strings.Contains(out, "read-only, as it should be") || !strings.Contains(out, "restore test of "+s.name) {
				t.Fatalf("check: %d\n%s", code, out)
			}
			if code, out = s.drill("status"); code != 1 || !strings.Contains(out, "no result yet") {
				t.Errorf("status: %d\n%s", code, out)
			}
			code, out = s.drill("run")
			if code != 0 || !strings.Contains(out, "(daily, 2 parts) opens") || !strings.Contains(out, "of 4 databases") || !strings.Contains(out, "database \"template1\" was not read") || !strings.Contains(out, "1 indexes of database \"postgres\" could not be checked") {
				t.Fatalf("%d\n%s", code, out)
			}
			if strings.Contains(out, "that can contain text") {
				t.Errorf("about the indexes:\n%s", out)
			}
			s.expectDeleted()
			if code, out = s.drill("status"); code != 0 || !strings.Contains(out, "passed 0 minutes ago") || !strings.Contains(out, "next test at") {
				t.Errorf("status: %d\n%s", code, out)
			}
			if code, out = s.drill("run"); code != 0 || out != "" { // not due any more
				t.Errorf("%d\n%s", code, out)
			}
			if strings.HasSuffix(image, "alpine") { // Debian sorts text differently
				if code, out = s.drill("drill", "--docker-image", "postgres:18"); code != 0 || !strings.Contains(out, "that can contain text") {
					t.Errorf("with another image: %d\n%s", code, out)
				}
			}
		})
	}
}

// Damage that a plain restore doesn't notice.
func TestDrillFindsDamage(t *testing.T) {
	t.Parallel()
	s := newServer(t, "postgres:17", 1) // no checksums by default
	s.sql("create index damaged on pgbench_accounts(abalance, aid)")
	file := s.sql("select pg_relation_filepath('damaged')")
	mustDocker(t, "stop", s.container)
	mustDocker(t, "start", s.container)
	eventually(t, "PostgreSQL", func() bool {
		_, err := docker("exec", s.container, "psql", "-U", "postgres", "-c", "select 1")
		return err == nil
	})
	mustDocker(t, "exec", s.container, "sh", "-c", "yes damaged | dd of=\"$PGDATA/"+file+"\" bs=8192 seek=20 count=1 conv=notrunc iflag=fullblock")
	s.backup()
	s.pgstash("restore", s.name, "--config", s.config, "--key", s.keys[0], "--to", filepath.Join(s.dir, "restored"), "--docker-image", "postgres:17", "--min-free-gb", "0.5")
	code, out := s.drill("drill", s.name)
	if code != 1 || !strings.Contains(out, "THE RESTORE TEST FAILED") || !strings.Contains(out, "public.damaged") {
		t.Errorf("%d\n%s", code, out)
	}
	s.expectDeleted()
	if code, out = s.drill("status"); code != 1 || !strings.Contains(out, "FAILED 0 minutes ago") {
		t.Errorf("status: %d\n%s", code, out)
	}
	// No statement about the backup if the test can't be done.
	if code, out = s.drill("drill", "--docker-image", "postgres:19"); code != 2 || !strings.Contains(out, "could not be done") {
		t.Errorf("wrong image: %d\n%s", code, out)
	}
	if code, out = s.drill("drill", "--key", s.newKey()); code != 2 || !strings.Contains(out, "does not open the backup") {
		t.Errorf("wrong key: %d\n%s", code, out)
	}
	// What a killed test left behind goes away, even if the next one can't be done.
	left := filepath.Join(s.dir, "drill", s.name, "copy.pgstash-partial")
	os.MkdirAll(filepath.Join(left, "data"), 0o700)
	os.WriteFile(filepath.Join(left, ".pgstash-restore-test"), nil, 0o600)
	if code, out = s.drill("drill", "--key", s.newKey()); code != 2 {
		t.Errorf("%d\n%s", code, out)
	}
	s.expectDeleted()
	if code, out = s.drill("check"); code != 0 {
		t.Errorf("check: %d\n%s", code, out)
	}
}

func (s *server) newKey() string {
	f := filepath.Join(s.t.TempDir(), "other.txt")
	s.pgstash("keygen", f)
	return f
}
