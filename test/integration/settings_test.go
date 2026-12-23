//go:build integration

package integration

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Configuration files outside the data directory are in the backup, and pgstash says
// what is not.
func TestWhatIsNotInTheDataDirectory(t *testing.T) {
	for _, image := range []string{"postgres:17", "postgres:18.6-alpine", "postgres:19"} {
		t.Run(image, func(t *testing.T) {
			t.Parallel()
			s := newServer(t, image, 1)
			s.sql("create database app")
			mustDocker(t, "exec", s.container, "psql", "-U", "postgres", "-d", "app", "-c", "create unlogged table u(i int primary key)")

			const hidden = "grant pg_read_all_settings to backup"
			if out := s.pgstash("check", s.name, "--config", s.config); !strings.Contains(out, hidden) {
				t.Errorf("check without the right to see the settings:\n%s", out)
			}
			s.backup()
			status := func() string { out, _ := s.try("status", s.name, "--config", s.config); return out }
			if out := status(); !strings.Contains(out, hidden) || !strings.Contains(out, "UNLOGGED tables in app are") {
				t.Errorf("status:\n%s", out)
			}

			s.sql(hidden)
			mustDocker(t, "exec", s.container, "sh", "-c", `mkdir -p /etc/postgresql/conf.d && cd /etc/postgresql && cp "$PGDATA/pg_hba.conf" hba.conf &&
				mv "$PGDATA/pg_ident.conf" ident.conf && ln -s /etc/postgresql/ident.conf "$PGDATA/pg_ident.conf" &&
				mkdir "$PGDATA/config.from-backup" && echo old >"$PGDATA/config.from-backup/old" &&
				echo "work_mem = '5MB'" >conf.d/a.conf && echo "include_dir '/etc/postgresql/conf.d'" >>"$PGDATA/postgresql.conf" && chown -R postgres . && chmod 600 hba.conf`)
			s.sql("alter system set hba_file = '/etc/postgresql/hba.conf'")
			mustDocker(t, "restart", s.container)
			eventually(t, "PostgreSQL", func() bool {
				_, err := docker("exec", s.container, "psql", "-U", "postgres", "-c", "select 1")
				return err == nil
			})
			want := mustDocker(t, "exec", s.container, "cat", "/etc/postgresql/hba.conf")
			if out := s.pgstash("check", s.name, "--config", s.config); !strings.Contains(out, "backups include /etc/postgresql/conf.d/a.conf, /etc/postgresql/hba.conf") || strings.Contains(out, hidden) {
				t.Errorf("check:\n%s", out)
			}
			s.backup()
			s.backupClass("daily")
			if out := status(); strings.Contains(out, hidden) || !strings.Contains(out, "UNLOGGED tables in app are") {
				t.Errorf("status:\n%s", out)
			}
			m := s.newMachine("root")
			out, err := m.restore(s.keys[0], "latest")
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(out, "config.from-backup-2/") {
				t.Errorf("unexpected output:\n%s", out)
			}
			if got, err := m.sh("cd /restore/data/config.from-backup-2 && cat ../config.from-backup/old etc/postgresql/hba.conf"); err != nil || got != "old\n"+want {
				t.Errorf("%v, got\n%s", err, got)
			}
			if got, err := m.sh("cd /restore/data/config.from-backup-2 && grep -c work_mem etc/postgresql/conf.d/a.conf && find . -name pg_ident.conf -size +0 -user postgres | wc -l"); err != nil || strings.Join(strings.Fields(got), " ") != "1 1" {
				t.Errorf("%v, got %s", err, got)
			}
			if got := m.query("show work_mem"); got != "4MB" {
				t.Errorf("the saved configuration was used: %s", got)
			}

			// A file that can't be read doesn't stop a backup. The name comes from the
			// server, so root must not read what postgres may not.
			if strings.Contains(image, "alpine") {
				return
			}
			mustDocker(t, "exec", s.container, "sh", "-c", "chown root /etc/postgresql/conf.d/a.conf && chmod 600 /etc/postgresql/conf.d/a.conf && mkdir /work")
			conf, _ := os.ReadFile(s.config)
			text := strings.NewReplacer(s3Addr, s3Name+":8333", filepath.Join(s.dir, "spool"), "/work/spool", filepath.Join(s.dir, "secret"), "/work/secret",
				filepath.Join(s.dir, "pgpass"), "/work/pgpass", `docker_container = "`+s.container+`"`, "").Replace(string(conf))
			f := filepath.Join(s.dir, "native.toml")
			os.WriteFile(f, []byte(text), 0o600)
			mustDocker(t, "cp", linuxBin, s.container+":/usr/local/bin/pgstash")
			for _, n := range []string{"native.toml", "secret", "pgpass"} {
				mustDocker(t, "cp", filepath.Join(s.dir, n), s.container+":/work/"+n)
			}
			mustDocker(t, "exec", s.container, "chown", "-R", "root", "/work")
			mustDocker(t, "exec", s.container, "pgstash", "backup", s.name, "--config", "/work/native.toml")
			if out, _ := docker("exec", s.container, "pgstash", "status", s.name, "--config", "/work/native.toml"); !strings.Contains(out, "not backed up: /etc/postgresql/conf.d/a.conf: ") || strings.Contains(out, "hba.conf") {
				t.Errorf("status after a native backup:\n%s", out)
			}
		})
	}
}
