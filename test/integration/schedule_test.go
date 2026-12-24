//go:build integration

package integration

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ankasoft/pgstash/internal/backup"
	"github.com/ankasoft/pgstash/internal/config"
	"github.com/ankasoft/pgstash/internal/repo"
	"github.com/ankasoft/pgstash/internal/state"
)

// Small backups go on with the old chain while a full one is being uploaded, and
// the next ones build on the new one.
func TestBackupDuringUpload(t *testing.T) {
	t.Parallel()
	s := newServer(t, "postgres:18", 2)
	c, err := config.Load(s.config)
	if err != nil {
		t.Fatal(err)
	}
	x, err := backup.Open(c, &c.Servers[0], "it", slog.New(slog.NewTextHandler(t.Output(), nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer x.Close()
	ctx := t.Context()
	take := func(class string, parent *repo.Manifest) (*repo.Manifest, string) {
		t.Helper()
		s.sql("update pgbench_accounts set abalance = abalance + 1 where aid % 7 = 0")
		sum := s.sql(checksum)
		m, err := x.Take(ctx, class)
		if err != nil {
			t.Fatal(err)
		}
		if parent != nil && m.Ancestors[len(m.Ancestors)-1].ID != parent.ID {
			t.Errorf("the %s backup builds on %v, want %s", class, m.Ancestors, parent.ID)
		}
		return m, sum
	}
	first, _ := take("full", nil)
	upload, err := x.Read(ctx, "full")
	if err != nil {
		t.Fatal(err)
	}
	take("frequent", first)
	daily, _ := take("daily", first)
	hourly, _ := take("hourly4", daily)
	during, wantDuring := take("frequent", hourly)
	if err := upload.Publish(ctx); err != nil {
		t.Fatal(err)
	}
	r, err := c.Repo()
	if err != nil {
		t.Fatal(err)
	}
	ms, _, err := r.List(ctx, s.name)
	if err != nil || len(ms) != 6 {
		t.Fatalf("%d backups, %v", len(ms), err)
	}
	var second *repo.Manifest
	for _, m := range ms {
		if m.Class == "full" && m.ID != first.ID {
			second = m
		}
	}
	next, _ := take("hourly4", second)
	last, wantLast := take("frequent", next)
	s.expectClean()
	docker("rm", "-f", "-v", s.container)

	m := s.newMachine("postgres")
	for _, r := range []struct{ id, want string }{{during.ID, wantDuring}, {last.ID, wantLast}} {
		if _, err := m.restore(s.keys[0], r.id); err != nil {
			t.Fatal(err)
		}
		if got := m.query(checksum); got != r.want {
			t.Errorf("restored %s, want %s", got, r.want)
		}
		mustDocker(t, "exec", m.name, "rm", "-rf", "/restore/data")
	}
}

// Small backups also go on while a full one is still being read. Everything can be
// restored, and the full one contains what changed until its end.
func TestBackupDuringFullRead(t *testing.T) {
	for _, image := range []string{"postgres:17", "postgres:18", "postgres:19"} {
		t.Run(image, func(t *testing.T) {
			t.Parallel()
			s := newServer(t, image, 3)
			c, err := config.Load(s.config)
			if err != nil {
				t.Fatal(err)
			}
			x, err := backup.Open(c, &c.Servers[0], "it", slog.New(slog.NewTextHandler(t.Output(), nil)))
			if err != nil {
				t.Fatal(err)
			}
			defer x.Close()
			ctx := t.Context()
			n := 0
			take := func(class string, ancestors ...*repo.Manifest) (*repo.Manifest, string) {
				t.Helper()
				n++
				s.sql(fmt.Sprintf("update pgbench_accounts set abalance = %d where aid %% 1000 = %d", n, n))
				sum := s.sql(checksum)
				m, err := x.Take(ctx, class)
				if err != nil {
					t.Fatal(err)
				}
				var got, want []string
				for _, a := range m.Ancestors {
					got = append(got, a.ID)
				}
				for _, a := range ancestors {
					want = append(want, a.ID)
				}
				if !slices.Equal(got, want) {
					t.Errorf("the %s backup builds on %v, want %v", class, got, want)
				}
				return m, sum
			}
			first, _ := take("full")

			c.Servers[0].MaxRate = "2M"
			type result struct {
				u   *backup.Upload
				err error
			}
			done := make(chan result, 1)
			go func() {
				u, err := x.Read(ctx, "full")
				done <- result{u, err}
			}()
			reading := func() bool {
				return s.sql("select count(*) from pg_stat_progress_basebackup where phase = 'streaming database files'") == "1"
			}
			eventually(t, "the full backup", reading)
			hourly, wantHourly := take("hourly4", first)
			frequent, wantFrequent := take("frequent", first, hourly)
			if !reading() {
				t.Fatal("the full backup was not being read any more, so this test shows nothing")
			}
			r := <-done
			if r.err != nil {
				t.Fatal(r.err)
			}
			full := r.u.Manifest()
			between, wantBetween := take("frequent", first, hourly, frequent)
			if err := r.u.Publish(ctx); err != nil {
				t.Fatal(err)
			}
			repository, err := c.Repo()
			if err != nil {
				t.Fatal(err)
			}
			ms, _, err := repository.List(ctx, s.name)
			var order []string
			for _, m := range ms {
				order = append(order, m.ID)
			}
			if want := []string{first.ID, hourly.ID, frequent.ID, full.ID, between.ID}; err != nil || !slices.Equal(order, want) {
				t.Errorf("listed %v, want %v; %v", order, want, err)
			}
			last, wantLast := take("frequent", full)
			s.expectClean()

			m := s.newMachine("postgres")
			for _, r := range []struct{ id, want string }{
				{hourly.ID, wantHourly}, {frequent.ID, wantFrequent}, {full.ID, wantFrequent}, {between.ID, wantBetween}, {last.ID, wantLast}, {"latest", wantLast},
			} {
				if _, err := m.restore(s.keys[0], r.id); err != nil {
					t.Fatal(err)
				}
				if got := m.query(checksum); got != r.want {
					t.Errorf("restored %s from %s, want %s", got, r.id, r.want)
				}
				mustDocker(t, "exec", m.name, "rm", "-rf", "/restore/data")
			}
		})
	}
}

// What the timer does: a full backup, then small ones, one message when things
// break and one when they work again.
func TestScheduledRuns(t *testing.T) {
	t.Parallel()
	s := newServer(t, "postgres:18", 1)
	var mu sync.Mutex
	var said []string
	pings := 0
	web := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path == "/ping" {
			pings++
			return
		}
		var m struct{ Status, Text string }
		b, _ := io.ReadAll(r.Body)
		json.Unmarshal(b, &m)
		said = append(said, m.Status+": "+m.Text)
	}))
	defer web.Close()
	hook := filepath.Join(s.dir, "webhook")
	os.WriteFile(hook, []byte(web.URL+"/hook\n"), 0o600)
	s.writeConfig(s3Addr, `night = "00:00"
night_hours = 24
dump = "daily"
dump_at = "00:00"
dump_user = "postgres"
ping_url = "`+web.URL+`/ping"
[notify]
webhook_url_file = "`+hook+`"`)
	f, _ := os.OpenFile(filepath.Join(s.dir, "pgpass"), os.O_APPEND|os.O_WRONLY, 0)
	io.WriteString(f, "*:*:*:postgres:"+password+"\n")
	f.Close()
	cfg := []string{"--config", s.config}
	run := func() error { _, err := s.try(append([]string{"run"}, cfg...)...); return err }
	count := func(want int) {
		t.Helper()
		if n := strings.Count(s.pgstash(append([]string{"list", s.name}, cfg...)...), "\n"); n != want {
			t.Errorf("%d backups, want %d", n, want)
		}
	}
	// back makes the last backups look older than they are.
	back := func(d time.Duration) {
		st := state.Load(filepath.Join(s.dir, "spool", s.name))
		st.Change(func() {
			for c, b := range st.Published {
				if c != repo.ClassDump {
					b.StartedAt = b.StartedAt.Add(-d)
					st.Published[c] = b
				}
			}
		})
	}
	if out, err := s.try(append([]string{"status"}, cfg...)...); err == nil || !strings.Contains(out, "no backup yet") {
		t.Errorf("status before the first backup: %v\n%s", err, out)
	}
	s.pgstash(append([]string{"check", "--locks", "--notify"}, cfg...)...)
	if err := run(); err != nil {
		t.Fatal(err)
	}
	count(2) // full and dump
	if err := run(); err != nil {
		t.Fatal(err)
	}
	count(2) // nothing was due
	// Which class is due depends on the time of day this runs at.
	back(time.Hour)
	if err := run(); err != nil {
		t.Fatal(err)
	}
	count(3)
	if out := s.pgstash(append([]string{"status"}, cfg...)...); !strings.Contains(out, "next backup at") {
		t.Errorf("status: %s", out)
	}

	// Another process has the lock: not an error, and nothing happens.
	c, _ := config.Load(s.config)
	x, err := backup.Open(c, &c.Servers[0], "it", slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	back(2 * time.Hour)
	if err := run(); err != nil {
		t.Errorf("while another one is running: %v", err)
	}
	x.Close()
	count(3)

	mustDocker(t, "stop", s.container)
	for range 3 {
		if run() == nil {
			t.Error("reported success without a server")
		}
	}
	if out, err := s.try(append([]string{"status"}, cfg...)...); err == nil || !strings.Contains(out, "PROBLEM: incremental backup failed 3 time(s)") {
		t.Errorf("status during the outage: %v\n%s", err, out)
	}
	mustDocker(t, "start", s.container)
	eventually(t, "PostgreSQL", func() bool {
		_, err := docker("exec", s.container, "psql", "-U", "postgres", "-c", "select 1")
		return err == nil
	})
	if err := run(); err != nil {
		t.Fatal(err)
	}
	count(4)
	s.expectClean()
	s.pgstash(append([]string{"prune", s.name, "--dry-run"}, cfg...)...)
	mu.Lock()
	defer mu.Unlock()
	if len(said) != 3 || !strings.HasPrefix(said[0], "test") || !strings.HasPrefix(said[1], "problem") || !strings.HasPrefix(said[2], "solved") {
		t.Errorf("messages: %q", said)
	}
	if pings != 3 {
		t.Errorf("%d pings", pings)
	}
}
