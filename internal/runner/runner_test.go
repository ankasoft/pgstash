package runner

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ankasoft/pgstash/internal/backup"
	"github.com/ankasoft/pgstash/internal/config"
	"github.com/ankasoft/pgstash/internal/notify"
	"github.com/ankasoft/pgstash/internal/repo"
	"github.com/ankasoft/pgstash/internal/state"
)

// world is a server, storage and a clock that jumps from tick to tick.
type world struct {
	t    *testing.T
	r    *Runner
	dir  string
	now  time.Time
	log  []string
	said []string

	known    bool // the state survived the last run
	fail     func(what string) error
	uploads  int // how many ticks a full upload takes
	stopAt   int // stop after so many ticks of waiting
	cancel   context.CancelFunc
	sendFail bool
}

type fake struct {
	w  *world
	st *state.State
}

func (w *world) do(what string) error {
	w.log = append(w.log, w.now.Format("02 15:04 ")+what)
	if w.fail != nil {
		return w.fail(what)
	}
	return nil
}

func (f *fake) Learn(context.Context) error {
	if err := f.w.do("learn"); err != nil {
		return err
	}
	return f.st.Rebuild(nil)
}

func (f *fake) Read(ctx context.Context, class string) (func(context.Context) error, error) {
	at := f.w.now
	f.st.Change(func() { f.st.Read[class] = at })
	if err := f.w.do(class); err != nil {
		return nil, err
	}
	return func(context.Context) error {
		if class != repo.ClassFull {
			return f.st.Add(&repo.Manifest{ID: "x", Class: class, StartedAt: at})
		}
		return nil // the clock publishes it, see sleep
	}, nil
}

func (f *fake) Dump(context.Context) error {
	f.st.Change(func() { f.st.Read[repo.ClassDump] = f.w.now })
	if err := f.w.do("dump"); err != nil {
		return err
	}
	return f.st.Add(&repo.Manifest{Class: repo.ClassDump, StartedAt: f.w.now})
}

func (f *fake) Prune(context.Context) error {
	if err := f.w.do("prune"); err != nil {
		return err
	}
	return f.st.Change(func() { f.st.Pruned = f.w.now })
}

func (f *fake) Close() {}

func (w *world) Channels() []string { return []string{"test"} }

func (w *world) Send(_ context.Context, m notify.Message) error {
	if w.sendFail {
		return errors.New("no network")
	}
	w.said = append(w.said, w.now.Format("02 15:04 ")+m.Status+" "+m.Text)
	return nil
}

func newWorld(t *testing.T, server string) *world {
	w := &world{t: t, dir: t.TempDir(), now: time.Date(2026, 1, 11, 3, 0, 0, 0, time.Local)} // a Sunday
	f := filepath.Join(w.dir, "c.toml")
	os.WriteFile(f, []byte(`spool_dir = "`+w.dir+`"
[storage]
endpoint = "https://example.com"
bucket = "b"
[encryption]
public_keys = ["age1ql3z7hjy54pw3hyww5ayyfg7zqgvc7w3j2elw8zmrj2kudt4e4yqpvhqv6"]
[[server]]
name = "prod"
`+server), 0o600)
	c, err := config.Load(f)
	if err != nil {
		t.Fatal(err)
	}
	dir := backup.Dir(c, &c.Servers[0])
	os.MkdirAll(dir, 0o700)
	var st *state.State
	w.r = &Runner{cfg: c, log: slog.New(slog.DiscardHandler), notify: w, now: func() time.Time { return w.now }}
	w.r.open = func(*config.Server) (session, *state.State, error) {
		st = state.Load(dir)
		return &fake{w, st}, st, nil
	}
	w.r.ping = func(context.Context, string) error { return w.do("ping") }
	waited := 0
	w.r.sleep = func(ctx context.Context, until time.Time, done <-chan error) (error, bool) {
		if waited++; w.cancel != nil && waited == w.stopAt {
			w.cancel()
			<-done
			return ctx.Err(), true
		}
		if waited%(w.uploads+1) != 0 {
			w.now = until
			return nil, false
		}
		waited = 0
		err := <-done
		if w.fail != nil {
			err = w.fail("upload")
		}
		if err == nil {
			w.log = append(w.log, w.now.Format("02 15:04 ")+"full published")
			st.Add(&repo.Manifest{Class: repo.ClassFull, StartedAt: st.History().Read[repo.ClassFull]})
		}
		return err, true
	}
	return w
}

func (w *world) run() error { return w.r.Run(w.t.Context()) }

// day runs every tick until a moment.
func (w *world) until(end time.Time) (failed int) {
	for !w.now.After(end) {
		if w.run() != nil {
			failed++
		}
		w.now = w.now.Add(15 * time.Minute)
	}
	return failed
}

func (w *world) expect(what string, want ...string) {
	w.t.Helper()
	if !slices.Equal(w.log, want) {
		w.t.Errorf("%s:\n got %s\nwant %s", what, strings.Join(w.log, ", "), strings.Join(want, ", "))
	}
	w.log = nil
}

func TestSmallBackupsGoOnDuringAFullUpload(t *testing.T) {
	w := newWorld(t, "ping_url = \"https://example.com/x\"\n")
	if err := w.run(); err != nil {
		t.Fatal(err)
	}
	// Nothing can build on a full backup that is not there yet.
	w.expect("first", "11 03:00 learn", "11 03:00 full", "11 03:00 prune", "11 03:00 full published", "11 03:00 ping")
	w.now = w.now.Add(15 * time.Minute)
	w.run()
	w.expect("nothing due")
	w.now = time.Date(2026, 1, 18, 3, 0, 0, 0, time.Local)
	w.uploads = 5
	if err := w.run(); err != nil {
		t.Fatal(err)
	}
	w.expect("a week later", "18 03:00 full", "18 03:00 prune", "18 03:15 daily", "18 03:15 ping", "18 03:30 frequent", "18 03:30 ping",
		"18 04:00 hourly4", "18 04:00 ping", "18 04:15 full published", "18 04:15 ping")
}

func TestFailures(t *testing.T) {
	w := newWorld(t, "dump = \"daily\"\n")
	broken := errors.New("broken")
	w.fail = func(what string) error {
		if what == "upload" {
			return broken
		}
		return nil
	}
	if err := w.run(); !errors.Is(err, broken) {
		t.Errorf("got %v", err)
	}
	w.log = nil
	if n := w.until(w.now.Add(20 * time.Hour)); n != 0 {
		t.Errorf("%d runs failed", n)
	}
	w.expect("waits for the next night")
	if len(w.said) != 1 || !strings.Contains(w.said[0], "11 03:00 problem") || !strings.Contains(w.said[0], "prod: full backup failed.\nbroken") {
		t.Errorf("said %q", w.said)
	}
	w.fail, w.said = nil, nil
	w.until(time.Date(2026, 1, 12, 3, 15, 0, 0, time.Local))
	w.expect("next night", "12 02:00 dump", "12 02:00 prune", "12 03:00 full", "12 03:00 full published")
	if len(w.said) != 1 || !strings.Contains(w.said[0], "solved") {
		t.Errorf("said %q", w.said)
	}

	// Storage is down from 05:00 to 08:00. One message at the second failure,
	// one at the end.
	w.said = nil
	w.fail = func(string) error {
		if h := w.now.Hour(); h >= 5 && h < 8 {
			return broken
		}
		return nil
	}
	if n := w.until(time.Date(2026, 1, 12, 9, 0, 0, 0, time.Local)); n != 12 {
		t.Errorf("%d runs failed", n)
	}
	if len(w.said) != 2 || !strings.HasPrefix(w.said[0], "12 05:15 problem") || !strings.HasPrefix(w.said[1], "12 08:00 solved") {
		t.Errorf("said %q", w.said)
	}
}

func TestMissingParentIsReportedAtOnce(t *testing.T) {
	w := newWorld(t, "")
	w.run()
	w.fail = func(string) error {
		return &backup.NoParentError{Class: repo.ClassFrequent, Reason: "the server was rolled back"}
	}
	w.now = w.now.Add(30 * time.Minute)
	w.sendFail = true
	w.run()
	w.sendFail = false
	w.now = w.now.Add(15 * time.Minute)
	w.run() // tries again, because nobody has heard of it
	if len(w.said) != 1 || !strings.Contains(w.said[0], "pgstash backup prod") || !strings.Contains(w.said[0], "rolled back") {
		t.Errorf("said %q", w.said)
	}
}

func TestStoppedIsNotAFailure(t *testing.T) {
	w := newWorld(t, "")
	ctx, cancel := context.WithCancel(t.Context())
	w.cancel, w.stopAt, w.uploads = cancel, 2, 9
	if err := w.r.Run(ctx); err != nil {
		t.Error(err)
	}
	if len(w.said) > 0 {
		t.Errorf("said %q", w.said)
	}
}

// While one server is read, others wait, but not while one is uploaded.
func TestOneReadAtATime(t *testing.T) {
	c := &config.Config{Servers: []config.Server{{Name: "a"}, {Name: "b"}, {Name: "c"}}}
	var mu sync.Mutex
	reading, most := 0, 0
	r := &Runner{cfg: c, log: slog.New(slog.DiscardHandler), notify: &notify.Notifier{}, now: time.Now, sleep: sleep}
	all := make(chan struct{}, 3)
	r.open = func(s *config.Server) (session, *state.State, error) {
		dir := filepath.Join(t.TempDir(), s.Name)
		os.MkdirAll(dir, 0o700)
		st := state.Load(dir)
		st.Rebuild(nil)
		return &slow{read: func() {
			mu.Lock()
			reading++
			most = max(most, reading)
			mu.Unlock()
			time.Sleep(20 * time.Millisecond)
			mu.Lock()
			reading--
			mu.Unlock()
		}, publish: func() error {
			all <- struct{}{}
			for len(all) < 3 { // ends only if all three upload at once
				if t.Context().Err() != nil {
					return t.Context().Err()
				}
				time.Sleep(time.Millisecond)
			}
			return nil
		}}, st, nil
	}
	for i := range c.Servers {
		x, _, _ := r.open(&c.Servers[i])
		w := &work{Runner: r, server: &c.Servers[i], x: x, state: state.Load(t.TempDir())}
		go func() {
			w.physical(t.Context(), repo.ClassFull)
		}()
	}
	for len(all) < 3 {
		time.Sleep(time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if most != 1 {
		t.Errorf("%d servers were read at once", most)
	}
}

type slow struct {
	fake
	read    func()
	publish func() error
}

func (s *slow) Read(context.Context, string) (func(context.Context) error, error) {
	s.read()
	return func(context.Context) error { return s.publish() }, nil
}
