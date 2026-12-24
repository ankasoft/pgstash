//go:build integration

package integration

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ankasoft/pgstash/internal/repo"
)

// A backup taken while the database is being written to must restore on an
// empty machine, with nothing but storage access and a private key.
func TestRestoreOnEmptyMachine(t *testing.T) {
	for _, c := range []struct{ image, user string }{
		{"postgres:17", "root"}, {"postgres:18", "postgres"}, {"postgres:19", "root"}, {"postgres:18.6-alpine", "root"},
	} {
		t.Run(c.image, func(t *testing.T) {
			t.Parallel()
			s := newServer(t, c.image, 3)
			s.sql("create database empty; ")
			s.sql(`create table "odd ""name" as select 1 as x; create materialized view mv as select 1 as y with no data`)
			before := s.sql("select count(*) from pgbench_history")
			bench := exec.Command("docker", "exec", s.container, "pgbench", "-n", "-c", "3", "-T", "60", "-R", "300", "-U", "postgres", "postgres")
			if err := bench.Start(); err != nil {
				t.Fatal(err)
			}
			eventually(t, "writes", func() bool { return s.sql("select count(*) from pgbench_history") != before })
			id := s.backup()
			docker("exec", s.container, "pkill", "pgbench")
			bench.Wait()
			s.expectClean()
			if out := s.pgstash("list", s.name, "--config", s.config); !strings.Contains(out, id) {
				t.Fatalf("list does not show %s:\n%s", id, out)
			}
			docker("rm", "-f", "-v", s.container) // the original server is gone

			m := s.newMachine(c.user)
			out, err := m.restore(s.keys[1], "latest") // the recovery key
			if err != nil {
				t.Fatal(err)
			}
			t.Log(out)
			if !strings.Contains(out, "Restored "+id) || !strings.Contains(out, "of 3 databases without errors") {
				t.Errorf("unexpected output")
			}
			if got := m.query(invariant); got != "t" {
				t.Errorf("the restored data is inconsistent: %q", got)
			}
			if got := m.query("select count(*) > 0, (select count(*) from pgbench_accounts) from pgbench_history"); got != "t|300000" {
				t.Errorf("got %q", got)
			}
			if got := m.query("show archive_mode"); got != "off" {
				t.Errorf("archive_mode is %q", got)
			}
		})
	}
}

// Restoring with the programs from a Docker image instead of installed ones.
func TestRestoreWithDocker(t *testing.T) {
	t.Parallel()
	s := newServer(t, "postgres:18", 1)
	s.backup()
	s.sql("update pgbench_accounts set abalance = 7 where aid % 10 = 0")
	s.backupClass("daily")
	to := filepath.Join(s.dir, "restored")
	out := s.pgstash("restore", s.name, "--config", s.config, "--key", s.keys[0], "--to", to, "--docker-image", "postgres:18", "--min-free-gb", "0.5")
	if !strings.Contains(out, "without errors") {
		t.Fatal(out)
	}
	restored := out
	if b, err := os.ReadFile(filepath.Join(to, "PG_VERSION")); err != nil || strings.TrimSpace(string(b)) != "18" {
		t.Fatalf("%q %v", b, err)
	}
	out = s.pgstash("restore", s.name, "--config", s.config, "--key", s.keys[0], "--to", to+"-files", "--docker-image", "postgres:18", "--min-free-gb", "0.5", "--no-start")
	if _, err := os.Stat(filepath.Join(to+"-files", "postgresql.auto.conf")); err != nil || !strings.Contains(out, "not started") {
		t.Fatalf("--no-start: %v\n%s", err, out)
	}
	// The printed commands start the copy.
	var cmds []string
	for line := range strings.Lines(restored) {
		if c := strings.TrimSpace(line); strings.HasPrefix(c, "docker ") {
			cmds = append(cmds, strings.NewReplacer("pgstash-restored", s.container+"-copy", " -it ", " ").Replace(c))
		}
	}
	t.Cleanup(func() { docker("rm", "-f", "-v", s.container+"-copy") })
	if len(cmds) != 2 {
		t.Fatal(restored)
	}
	if out, errs, err := command(time.Minute, "sh", "-c", cmds[0]+" && for i in $(seq 100); do "+cmds[1]+" -Atc 'select sum(abalance) from pgbench_accounts' && break; sleep 0.2; done"); err != nil || !strings.HasSuffix(out, "70000") {
		t.Errorf("the printed commands: %s %s %v", out, errs, err)
	}
	if _, err := s.try("restore", s.name, "--config", s.config, "--key", s.keys[0], "--to", to, "--docker-image", "postgres:18"); err == nil || !strings.Contains(err.Error(), "is not empty") {
		t.Fatalf("restoring over existing data: %v", err)
	}
	if _, err := s.try("restore", s.name, "--config", s.config, "--key", s.keys[0], "--to", to+"2", "--docker-image", "postgres:17"); err == nil || !strings.Contains(err.Error(), "PostgreSQL 18") {
		t.Fatalf("restoring with the wrong version: %v", err)
	}
	if _, err := s.try("restore", s.name, "--config", s.config, "--key", s.keys[0], "--to", to+"2", "--docker-image", "postgres:18", "--min-free-gb", "9000000"); err == nil || !strings.Contains(err.Error(), "restoring needs about") {
		t.Fatalf("restoring without enough space: %v", err)
	}
}

func TestDamagedBackupIsRefused(t *testing.T) {
	t.Parallel()
	s := newServer(t, "postgres:18", 3)
	id := s.backup()
	st := testStore()
	ctx := context.Background()
	dir := "it/full/" + s.name + "/" + id + "/"
	objs, err := st.List(ctx, dir+"base.tar.zst.age.")
	if err != nil || len(objs) < 3 {
		t.Fatalf("want several objects, got %d, %v", len(objs), err)
	}
	m := s.newMachine("postgres")
	refused := func(key, want string) {
		t.Helper()
		_, err := m.restore(key, id)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("want an error with %q, got %v", want, err)
		}
		if out, _ := m.sh("ls -A /restore"); out != "" {
			t.Errorf("left behind after a failed restore: %s", out)
		}
	}
	other := filepath.Join(s.dir, "other.txt")
	s.pgstash("keygen", other)
	refused(other, "does not open the backup")

	read := func(key string) []byte {
		rc, err := st.Open(ctx, key, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer rc.Close()
		b := make([]byte, 0, 2<<20)
		for {
			n, err := rc.Read(b[len(b):cap(b)])
			b = b[:len(b)+n]
			if err != nil {
				return b
			}
		}
	}
	write := func(key string, b []byte) {
		w, _ := st.Create(ctx, key)
		if _, err := w.Write(b); err != nil {
			t.Fatal(err)
		}
		if err := w.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	key := objs[1].Key
	good := read(key)
	bad := append([]byte(nil), good...)
	bad[len(bad)-1] ^= 1
	write(key, bad)
	refused(s.keys[0], "base.tar.zst")
	write(key, good[:len(good)-1])
	refused(s.keys[0], "can't be restored")
	if err := st.Delete(ctx, key); err != nil {
		t.Fatal(err)
	}
	refused(s.keys[0], "can't be restored")
	write(key, good)
	if _, err := m.restore(s.keys[0], id); err != nil {
		t.Fatalf("the repaired backup does not restore: %v", err)
	}
}

func TestStorageOutage(t *testing.T) {
	t.Parallel()
	s := newServer(t, "postgres:18", 3)
	first := s.backup()
	p := newProxy(t)
	s.writeConfig(p.l.Addr().String(), "")

	p.max = 3 << 20 // fails in the middle of the upload and stays down
	if _, err := s.try("backup", s.name, "--config", s.config); err == nil {
		t.Fatal("the backup reported success without storage")
	}
	if !p.isDown() {
		t.Fatal("the outage did not happen")
	}
	s.expectClean()
	p.setDown(false)
	only := func(want ...string) {
		t.Helper()
		out := s.pgstash("list", s.name, "--config", s.config)
		if n := strings.Count(out, "\n"); n != len(want) {
			t.Errorf("want %d backups:\n%s", len(want), out)
		}
		for _, id := range want {
			if !strings.Contains(out, id) {
				t.Errorf("%s is not listed", id)
			}
		}
	}
	only(first)

	// A short outage must not fail the backup.
	b, _ := os.ReadFile(s.config)
	os.WriteFile(s.config, []byte(strings.Replace(string(b), "max_attempts = 4", "", 1)), 0o600)
	p.max = p.sent + 3<<20
	p.recover(8 * time.Second)
	second := s.backup()
	only(first, second)

	// Nor a restore: the download continues where it stopped.
	p.mu.Lock()
	p.back = 3 << 20
	p.mu.Unlock()
	p.recover(8 * time.Second)
	start := time.Now()
	s.pgstash("restore", s.name, "--config", s.config, "--key", s.keys[0], "--backup", second, "--docker-image", "postgres:18",
		"--to", filepath.Join(s.dir, "restored"), "--min-free-gb", "0.5")
	if d := time.Since(start); d < 8*time.Second {
		t.Errorf("the outage did not happen: restored in %s", d)
	}
}

func TestKilledBackup(t *testing.T) {
	t.Parallel()
	s := newServer(t, "postgres:18", 3)
	first := s.backup()
	good := s.config
	s.writeConfig(s3Addr, `max_rate = "2M"`) // slow enough to be caught in the act

	start := func() *exec.Cmd {
		cmd := exec.Command(hostBin, "backup", s.name, "--config", s.config)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		eventually(t, "the backup to start", func() bool {
			return s.sql("select count(*) from pg_stat_progress_basebackup where phase like 'streaming%'") == "1"
		})
		return cmd
	}
	cmd := start()
	if _, err := s.try("backup", s.name, "--config", s.config); err == nil || !strings.Contains(err.Error(), "already running") {
		t.Errorf("a second backup at the same time: %v", err)
	}
	cmd.Process.Signal(syscall.SIGTERM)
	if err := cmd.Wait(); err == nil {
		t.Error("an interrupted backup reported success")
	}
	s.expectClean()

	cmd = start()
	cmd.Process.Kill()
	cmd.Wait()
	time.Sleep(time.Second)
	t.Logf("after kill -9: %d client container(s) still running, %s slot(s)", len(s.clients()), s.sql("select count(*) from pg_replication_slots"+notMarker))

	s.config = good
	s.writeConfig(s3Addr, "")
	second := s.backup()
	s.expectClean()
	out := s.pgstash("list", s.name, "--config", s.config)
	if strings.Count(out, "\n") != 2 || !strings.Contains(out, first) || !strings.Contains(out, second) {
		t.Errorf("want exactly two backups:\n%s", out)
	}
	if _, err := s.newMachine("postgres").restore(s.keys[0], first); err != nil {
		t.Errorf("the older backup no longer restores: %v", err)
	}
}

func TestUnsupportedServers(t *testing.T) {
	t.Parallel()
	s := newServer(t, "postgres:18", 1)
	if out := s.pgstash("check", "--config", s.config); strings.Contains(out, "FAIL") || !strings.Contains(out, "PostgreSQL 18") {
		t.Error(out)
	}
	refused := func(want string) {
		t.Helper()
		if _, err := s.try("backup", s.name, "--config", s.config); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("want an error with %q, got %v", want, err)
		}
		s.expectClean()
	}
	s.writeConfig(s3Addr, "")
	b, _ := os.ReadFile(s.config)
	os.WriteFile(s.config, []byte(strings.Replace(string(b), "min_free_gb = 0.5", "min_free_gb = 9000000", 1)), 0o600)
	refused("configured minimum")
	s.writeConfig(s3Addr, "")

	// The marker must leave a slot for the next backup.
	s.sql("select pg_create_physical_replication_slot('s' || g) from generate_series(1, 9) g")
	s.backup()
	if n := s.sql("select count(*) from pg_replication_slots"); n != "9" {
		t.Errorf("%s slots in use, want 9 of 10", n)
	}
	s.sql("select pg_create_physical_replication_slot('s10')")
	if _, err := s.try("backup", s.name, "--config", s.config); err == nil || !strings.Contains(err.Error(), "replication slots are in use") {
		t.Errorf("without a free slot: %v", err)
	}
	s.sql("select pg_drop_replication_slot(slot_name) from pg_replication_slots")

	s.sql("alter role backup noreplication")
	refused("REPLICATION")
	s.sql("alter role backup replication")
	mustDocker(t, "exec", "--user", "postgres", s.container, "mkdir", "/tmp/ts")
	s.sql("create tablespace late location '/tmp/ts'")
	refused("tablespaces (late)")
}

// The native path: PostgreSQL and pgstash on the same machine, no Docker.
func TestNativeBackup(t *testing.T) {
	t.Parallel()
	s := newServer(t, "postgres:18", 1)
	conf, _ := os.ReadFile(s.config)
	text := string(conf)
	for old, new := range map[string]string{
		s3Addr:                                     s3Name + ":8333",
		filepath.Join(s.dir, "spool"):              "/work/spool",
		filepath.Join(s.dir, "secret"):             "/work/secret",
		filepath.Join(s.dir, "pgpass"):             "/work/pgpass",
		`docker_container = "` + s.container + `"`: "",
	} {
		text = strings.ReplaceAll(text, old, new)
	}
	f := filepath.Join(s.dir, "native.toml")
	os.WriteFile(f, []byte(text), 0o600)
	mustDocker(t, "exec", s.container, "mkdir", "/work")
	mustDocker(t, "cp", linuxBin, s.container+":/usr/local/bin/pgstash")
	for _, n := range []string{"native.toml", "secret", "pgpass"} {
		mustDocker(t, "cp", filepath.Join(s.dir, n), s.container+":/work/"+n)
	}
	mustDocker(t, "exec", s.container, "chown", "-R", "postgres", "/work")
	run := func(args string) (string, error) {
		return docker("exec", "--user", "postgres", s.container, "sh", "-c", "pgstash "+args+" --config /work/native.toml")
	}
	id, err := run("backup " + s.name)
	if err != nil {
		t.Fatal(err)
	}
	if !repo.ValidID(id) {
		t.Fatalf("got %q", id)
	}
	s.sql("update pgbench_accounts set abalance = 7 where aid % 10 = 0")
	if id, err = run("backup --class frequent " + s.name); err != nil {
		t.Fatal(err)
	}
	m := s.newMachine("postgres")
	if _, err := m.restore(s.keys[0], id); err != nil {
		t.Fatal(err)
	}
	if got, want := m.query(checksum), s.sql(checksum); got != want {
		t.Errorf("restored %s, want %s", got, want)
	}

	// Stopping or killing pgstash must also stop both pg_basebackup processes.
	// The second one would otherwise hold its slot, and with it WAL, forever.
	mustDocker(t, "exec", s.container, "sed", "-i", `s/^checkpoint.*/&\nmax_rate = "1M"/`, "/work/native.toml")
	streaming := func() bool {
		return s.sql("select count(*) from pg_stat_progress_basebackup where phase like 'streaming%'") == "1"
	}
	idle := func() bool {
		return s.sql("select (select count(*) from pg_stat_replication) + (select count(*) from pg_replication_slots"+notMarker+")") == "0"
	}
	for _, kill := range []string{
		"pkill -TERM -x pgstash",
		"pkill -KILL -x pgstash",
		"pkill -KILL -o -x pg_basebackup", // -o: the older one, which started the other
	} {
		result := make(chan error, 1)
		go func() { _, err := run("backup " + s.name); result <- err }()
		eventually(t, "the backup to start", streaming)
		mustDocker(t, "exec", s.container, "sh", "-c", kill)
		if err := <-result; err == nil {
			t.Errorf("%s: the backup reported success", kill)
		}
		stopped := time.Now()
		eventually(t, "the server to be idle after "+kill, idle)
		if d := time.Since(stopped); d > 15*time.Second {
			t.Errorf("%s: it took %s until the slot was gone", kill, d)
		}
		if out, err := docker("exec", s.container, "pgrep", "-a", "pg_basebackup|pgstash"); err == nil {
			t.Errorf("%s: still running: %s", kill, out)
		}
	}

	// If even the guard is killed, the next backup cleans up. The guard goes first,
	// or it would notice the end of pgstash and still do its job.
	go run("backup " + s.name)
	eventually(t, "the backup to start", streaming)
	mustDocker(t, "exec", s.container, "sh", "-c", "pkill -KILL pg-guard; pkill -KILL pgstash")
	time.Sleep(time.Second)
	if idle() {
		t.Error("expected leftovers; this test no longer tests the cleanup")
	}
	mustDocker(t, "exec", s.container, "sed", "-i", "/^max_rate/d", "/work/native.toml")
	if _, err := run("backup " + s.name); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the server to be idle", idle)
}

// Without checksums, a page that was damaged on the original server gets into the
// backup unnoticed. The restore finds it, but doesn't throw away the rest.
func TestUntestedDataIsKept(t *testing.T) {
	t.Parallel()
	s := newServer(t, "postgres:17", 1) // no checksums by default
	file := s.sql("select pg_relation_filepath('pgbench_accounts')")
	s.sql("checkpoint")
	mustDocker(t, "stop", s.container)
	mustDocker(t, "start", s.container)
	eventually(t, "PostgreSQL", func() bool {
		_, err := docker("exec", s.container, "psql", "-U", "postgres", "-c", "select 1")
		return err == nil
	})
	mustDocker(t, "exec", s.container, "sh", "-c", "yes damaged | dd of=\"$PGDATA/"+file+"\" bs=8192 seek=20 count=1 conv=notrunc iflag=fullblock")
	s.backup()
	to := filepath.Join(s.dir, "restored")
	_, err := s.try("restore", s.name, "--config", s.config, "--key", s.keys[0], "--to", to, "--docker-image", "postgres:17", "--min-free-gb", "0.5")
	if err == nil || !strings.Contains(err.Error(), "invalid page") || !strings.Contains(err.Error(), "restored.untested") {
		t.Fatal(err)
	}
	if _, err := os.Stat(to); err == nil {
		t.Error("the untested data looks like a good restore")
	}
	if _, err := os.Stat(filepath.Join(to+".untested", "PG_VERSION")); err != nil {
		t.Error(err)
	}
	if _, err := os.Stat(to + ".pgstash-partial"); err == nil {
		t.Error("the working directory is still there")
	}
}

// A transaction that was prepared when the backup was made is there again after a
// restore, with its locks.
func TestPreparedTransaction(t *testing.T) {
	for _, image := range []string{"postgres:17", "postgres:19"} {
		t.Run(image, func(t *testing.T) {
			t.Parallel()
			s := newServer(t, image, 1)
			s.sql("alter system set max_prepared_transactions = 5")
			mustDocker(t, "restart", s.container)
			eventually(t, "PostgreSQL", func() bool {
				_, err := docker("exec", s.container, "psql", "-U", "postgres", "-c", "select 1")
				return err == nil
			})
			s.sql("begin; alter table pgbench_tellers add column x int; prepare transaction 'waiting'")
			s.backup()
			out := s.pgstash("restore", s.name, "--config", s.config, "--key", s.keys[0], "--to", filepath.Join(s.dir, "restored"), "--docker-image", image, "--min-free-gb", "0.5")
			if !strings.Contains(out, "table pgbench_tellers was not read") {
				t.Error(out)
			}
		})
	}
}
