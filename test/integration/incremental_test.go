//go:build integration

package integration

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const checksum = "select count(*), sum(abalance), sum(aid::bigint * abalance) from pgbench_accounts"

// The whole chain, taken under write load, restores to the state of its last
// backup on every version.
func TestIncrementalChain(t *testing.T) {
	for _, c := range []struct{ image, user, compression string }{
		{"postgres:17", "root", "lz4"}, {"postgres:18", "postgres", "none"}, {"postgres:19", "root", "gzip:1"}, {"postgres:18.6-alpine", "root", "zstd:3"},
	} {
		t.Run(c.image, func(t *testing.T) {
			t.Parallel()
			s := newServer(t, c.image, 2)
			s.writeConfig(s3Addr, `compression = "`+c.compression+`"`)
			if _, err := s.try("backup", s.name, "--config", s.config, "--class", "daily"); err == nil || !strings.Contains(err.Error(), "full backup is needed") {
				t.Errorf("an incremental backup without a full one: %v", err)
			}
			bench := exec.Command("docker", "exec", s.container, "pgbench", "-n", "-c", "2", "-T", "120", "-R", "200", "-U", "postgres", "postgres")
			if err := bench.Start(); err != nil {
				t.Fatal(err)
			}
			s.backup()
			daily := s.backupClass("daily")
			hourly := s.backupClass("hourly4")
			s.backupClass("frequent")
			docker("exec", s.container, "pkill", "pgbench")
			bench.Wait()
			// New, dropped, truncated and grown relations.
			s.sql("create table late as select g as x from generate_series(1, 50000) g; drop table pgbench_history; truncate pgbench_tellers")
			s.sql("create database extra")
			s.sql("update pgbench_accounts set abalance = 77 where aid <= 3000")
			last := s.backupClass("frequent")
			want := s.sql(checksum)
			s.expectClean()
			s.sql("update pgbench_accounts set abalance = 0") // after the last backup

			out := s.pgstash("list", s.name, "--config", s.config)
			if n := strings.Count(out, "\n"); n != 5 {
				t.Errorf("want 5 backups:\n%s", out)
			}
			if es, _ := os.ReadDir(filepath.Join(s.dir, "spool", s.name, "parents")); len(es) != 5 {
				t.Errorf("%d local manifests, want the newest of each class and the one before", len(es))
			}
			docker("rm", "-f", "-v", s.container)

			m := s.newMachine(c.user)
			if out, err := m.restore(s.keys[1], "latest"); err != nil {
				t.Fatal(err)
			} else if !strings.Contains(out, "Restored "+last) {
				t.Errorf("unexpected output: %s", out)
			}
			if got := m.query(checksum); got != want {
				t.Errorf("restored %s, want %s", got, want)
			}
			if got := m.query("select count(*), sum(x), (select count(*) from pgbench_tellers) from late"); got != "50000|1250025000|0" {
				t.Errorf("got %s", got)
			}
			mustDocker(t, "exec", m.name, "rm", "-rf", "/restore/data")
			gone := "it/hourly4/" + s.name + "/" + hourly + "/backup_manifest.zst.age.00001"
			if err := testStore().Delete(t.Context(), gone); err != nil {
				t.Fatal(err)
			}
			if _, err := m.restore(s.keys[0], last); err == nil || !strings.Contains(err.Error(), hourly+", which is missing or damaged") {
				t.Errorf("a chain with a missing part: %v", err)
			}
			if _, err := m.restore(s.keys[0], daily); err != nil {
				t.Fatal(err)
			}
			if got := m.query(invariant); got != "t" {
				t.Errorf("the daily backup is inconsistent: %s", got)
			}
		})
	}
}

// putBack replaces the server's data directory while it is stopped.
func (s *server) putBack(image, volume string) {
	s.t.Helper()
	mustDocker(s.t, "rm", "-f", s.container)
	mustDocker(s.t, "run", "-d", "--init", "--name", s.container, "--network", runID, "--memory", "500m", "-e", "POSTGRES_PASSWORD="+password,
		"-v", volume+":/snap", "-e", "PGDATA=/snap/data", image, "-c", "summarize_wal=on")
	eventually(s.t, "PostgreSQL", func() bool {
		_, err := docker("exec", s.container, "psql", "-h", "127.0.0.1", "-U", "postgres", "-c", "select 1")
		return err == nil || strings.Contains(err.Error(), "password") // it asks for one, so it is up
	})
}

// A server that was rolled back keeps its identity and its timeline, and
// PostgreSQL accepts an incremental backup on top of one from the abandoned
// history. pgstash must not, because the result would silently be wrong.
func TestRolledBackServer(t *testing.T) {
	for _, image := range []string{"postgres:17", "postgres:18", "postgres:19"} {
		t.Run(image, func(t *testing.T) {
			t.Parallel()
			s := newServer(t, image, 1)
			vol := s.container + "-snap"
			mustDocker(t, "volume", "create", vol)
			t.Cleanup(func() { docker("rm", "-f", "-v", s.container); docker("volume", "rm", vol) })
			s.backup()
			s.backupClass("daily")
			// A disk snapshot of the stopped server.
			mustDocker(t, "stop", s.container)
			mustDocker(t, "run", "--rm", "--volumes-from", s.container, "-v", vol+":/snap", "--entrypoint", "sh", image, "-c", `cp -a "$PGDATA" /snap/data`)
			mustDocker(t, "start", s.container)
			eventually(t, "PostgreSQL", func() bool {
				_, err := docker("exec", s.container, "psql", "-U", "postgres", "-c", "select 1")
				return err == nil
			})
			s.sql("update pgbench_accounts set abalance = 1 where aid <= 20000")
			s.backupClass("hourly4")
			abandoned := s.backupClass("frequent")

			s.putBack(image, vol)
			// Let the new history overtake the old one.
			for i := range 12 {
				s.sql("select pg_switch_wal()")
				s.sql("checkpoint")
				if i%3 == 0 {
					s.sql("update pgbench_accounts set abalance = 5 where aid between 50000 and 50100")
				}
			}
			id := s.backupClass("frequent") // on top of the daily one, which both histories share
			want := s.sql(checksum)
			out := s.pgstash("list", s.name, "--config", s.config)
			for line := range strings.Lines(out) {
				if strings.HasPrefix(line, id) && strings.Fields(line)[4] != "3" {
					t.Errorf("want a chain of 3: %s", line)
				}
			}
			if !strings.Contains(out, abandoned) {
				t.Error("the abandoned history must stay restorable")
			}
			m := s.newMachine("postgres")
			if _, err := m.restore(s.keys[0], id); err != nil {
				t.Fatal(err)
			}
			if got := m.query(checksum); got != want {
				t.Errorf("restored %s, want %s", got, want)
			}

			// A server that was restored from a backup has no marker at all.
			slots := s.sql("select string_agg(slot_name, ' ') from pg_replication_slots")
			s.sql("select pg_drop_replication_slot(slot_name) from pg_replication_slots")
			if _, err := s.try("backup", s.name, "--config", s.config, "--class", "frequent"); err == nil || !strings.Contains(err.Error(), "no record of it") {
				t.Errorf("without the marker %s: %v", slots, err)
			}
			s.backup()
			s.backupClass("frequent")
		})
	}
}
