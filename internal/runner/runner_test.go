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
	"github.com/ankasoft/pgstash/internal/fsutil"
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
	last     *state.State
	waited   int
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
	f.st.Started(class, at)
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
	f.st.Started(repo.ClassDump, f.w.now)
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
	w.r.heavy.Path = filepath.Join(w.dir, ".heavy-lock")
	w.r.open = func(*config.Server) (session, *state.State, error) {
		st = state.Load(dir)
		w.last = st
		return &fake{w, st}, st, nil
	}
	w.r.ping = func(context.Context, string) error { return w.do("ping") }
	var last <-chan error
	w.r.sleep = func(ctx context.Context, until time.Time, done <-chan error, wake func() bool) (error, bool) {
		if done != last { // the fake backup has ended already, only its time has not come
			err, ok := <-done
			if !ok {
				return nil, true // nothing is left to do
			}
			if last = done; err != nil {
				return err, true
			}
		}
		if w.waited++; w.cancel != nil && w.waited == w.stopAt {
			w.cancel()
			return ctx.Err(), true
		}
		if w.waited%(w.uploads+1) != 0 {
			w.now = until
			return nil, false
		}
		w.waited = 0
		var err error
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

func (w *world) st() *state.State { return w.last }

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

func TestSmallBackupsGoOnDuringAFullOne(t *testing.T) {
	w := newWorld(t, "ping_url = \"https://example.com/x\"\n")
	if err := w.run(); err != nil {
		t.Fatal(err)
	}
	// Nothing can build on a full backup that is not there yet.
	w.expect("first", "11 03:00 learn", "11 03:00 full", "11 03:00 full published", "11 03:00 ping", "11 03:00 prune")
	w.now = w.now.Add(15 * time.Minute)
	w.run()
	w.expect("nothing due")
	w.now = time.Date(2026, 1, 18, 3, 0, 0, 0, time.Local)
	w.uploads = 5
	if err := w.run(); err != nil {
		t.Fatal(err)
	}
	// A daily one would be of no use beside the full one.
	w.expect("a week later", "18 03:00 full", "18 03:30 frequent", "18 03:30 ping", "18 03:30 prune",
		"18 04:00 hourly4", "18 04:00 ping", "18 04:15 full published", "18 04:15 ping")

	w.now = time.Date(2026, 1, 25, 3, 0, 0, 0, time.Local)
	w.fail = func(what string) error {
		if what == "upload" {
			return errors.New("broken")
		}
		return nil
	}
	if err := w.run(); err == nil {
		t.Error("no error")
	}
	w.expect("without a new full one, the daily one is needed", "25 03:00 full", "25 03:30 frequent", "25 03:30 ping", "25 03:30 prune",
		"25 04:00 hourly4", "25 04:00 ping", "25 04:15 daily", "25 04:15 ping")
}

// Storage or the server can't be reached, so the full backup fails before it reads
// anything. It is tried again at the next tick, not at once.
func TestFullFailsAtTheStart(t *testing.T) {
	w := newWorld(t, "")
	st := state.Load(t.TempDir())
	st.Add(&repo.Manifest{Class: repo.ClassFull, StartedAt: w.now.Add(-7 * 24 * time.Hour)})
	x := &reader{st: st, now: func() time.Time { return w.now }, read: make(chan struct{}), fail: errors.New("broken")}
	close(x.read)
	w.r.sleep = func(ctx context.Context, until time.Time, done <-chan error, wake func() bool) (error, bool) {
		return <-done, true
	}
	for range 2 {
		x.fulls, x.took = 0, nil
		wk := &work{Runner: w.r, server: &w.r.cfg.Servers[0], x: x, state: st}
		wk.loop(t.Context())
		if x.fulls != 1 || !slices.Equal(x.took, []string{"daily"}) || len(wk.errs) != 1 {
			t.Errorf("%d full backups, then %q, %v", x.fulls, x.took, wk.errs)
		}
		w.now = w.now.Add(15 * time.Minute)
		st.Change(func() { delete(st.Published, repo.ClassDaily) })
	}
}

// A dump that waits for the end of a full backup wakes the loop all the time. A small
// backup that failed is still not tried before the next tick.
func TestFailedSmallOneWaitsForTheTick(t *testing.T) {
	w := newWorld(t, "")
	st := state.Load(t.TempDir())
	st.Add(&repo.Manifest{Class: repo.ClassFull, StartedAt: w.now.Add(-7 * 24 * time.Hour)})
	x := &reader{st: st, now: func() time.Time { return w.now }, read: make(chan struct{}), failSmall: errors.New("no free slot")}
	wakes := 0
	w.r.sleep = func(ctx context.Context, until time.Time, done <-chan error, wake func() bool) (error, bool) {
		if wakes++; wakes == 40 {
			close(x.read)
			return <-done, true
		}
		w.now = w.now.Add(2 * time.Minute)
		return nil, false
	}
	wk := &work{Runner: w.r, server: &w.r.cfg.Servers[0], x: x, state: st}
	wk.loop(t.Context())
	if len(x.took) != 4 { // from 03:30 to 04:18: 03:30, 03:45, 04:00, 04:15
		t.Errorf("tried %d times: %q", len(x.took), x.took)
	}
}

func TestStatusAfterALongFullBackup(t *testing.T) {
	w := newWorld(t, "")
	s := &w.r.cfg.Servers[0]
	st := state.Load(backup.Dir(w.r.cfg, s))
	st.Add(&repo.Manifest{Class: repo.ClassFull, StartedAt: w.now.Add(-4 * time.Hour), EndedAt: w.now.Add(-time.Minute)})
	if r := Status(w.r.cfg, s, w.now); !r.Healthy {
		t.Errorf("%q", r.Problems)
	}
	if r := Status(w.r.cfg, s, w.now.Add(2*time.Hour)); r.Healthy {
		t.Error("no complaint about an old backup")
	}
}

// The full backup is still being read, so nothing else may be read completely, but small
// backups go on.
func TestSmallBackupsDuringTheRead(t *testing.T) {
	w := newWorld(t, "dump = \"daily\"\ndump_at = \"03:15\"\n")
	st := state.Load(t.TempDir())
	st.Add(&repo.Manifest{Class: repo.ClassFull, StartedAt: w.now.Add(-7 * 24 * time.Hour)})
	x := &reader{st: st, now: func() time.Time { return w.now }, read: make(chan struct{})}
	w.r.sleep = func(ctx context.Context, until time.Time, done <-chan error, wake func() bool) (error, bool) {
		if w.now.Hour() == 5 {
			if ok, _ := w.r.heavy.TryLock(); ok {
				t.Error("the lock was released during the read")
			}
			close(x.read)
			return <-done, true
		}
		w.now = until
		return nil, false
	}
	for _, manual := range []bool{false, true} {
		w.now, x.took, x.read = time.Date(2026, 1, 11, 3, 0, 0, 0, time.Local), nil, make(chan struct{})
		want := []string{"frequent", "hourly4", "frequent", "frequent"}
		var err error
		if manual {
			w.r.heavy.TryLock()
			err = beside(t.Context(), w.r, x, st, &w.r.cfg.Servers[0], true)
		} else {
			wk := &work{Runner: w.r, server: &w.r.cfg.Servers[0], x: x, state: st}
			wk.loop(t.Context())
			err = errors.Join(wk.errs...)
			want = append(want, "dump")
		}
		if err != nil || !slices.Equal(x.took, want) {
			t.Errorf("manual %v: took %q, %v", manual, x.took, err)
		}
		if ok, _ := w.r.heavy.TryLock(); !ok {
			t.Error("the lock was not released")
		}
		w.r.heavy.Unlock()
		st.Change(func() { delete(st.Published, repo.ClassHourly4); delete(st.Published, repo.ClassFrequent) })
	}
	// Someone waits for the result, so it is not reported to others.
	x.fail = errors.New("broken")
	for _, scheduled := range []bool{false, true} {
		w.now, w.said, x.took, x.read = time.Date(2026, 1, 11, 5, 0, 0, 0, time.Local), nil, nil, make(chan struct{})
		if !scheduled {
			close(x.read)
		}
		w.r.heavy.TryLock()
		if err := beside(t.Context(), w.r, x, st, &w.r.cfg.Servers[0], scheduled); !errors.Is(err, x.fail) || len(w.said) > 0 || len(x.took) > 0 {
			t.Errorf("got %v, said %q, took %q", err, w.said, x.took)
		}
	}
}

// reader reads a full backup until its channel is closed.
type reader struct {
	quick
	st   *state.State
	now  func() time.Time
	read chan struct{}
	took []string // except full ones
	fail error    // of a full one

	fulls     int
	failSmall error
}

func (r *reader) Prune(context.Context) error { return nil }
func (r *reader) Dump(context.Context) error {
	r.took = append(r.took, repo.ClassDump)
	return r.st.Add(&repo.Manifest{Class: repo.ClassDump, StartedAt: r.now()})
}
func (r *reader) Read(_ context.Context, class string) (func(context.Context) error, error) {
	var at time.Time
	if class == repo.ClassFull {
		r.fulls++
		<-r.read
		at = r.now()
		if r.fail != nil {
			return nil, r.fail
		}
	} else {
		at = r.now()
		r.took = append(r.took, class)
		if r.failSmall != nil {
			return nil, r.failSmall
		}
	}
	return func(context.Context) error { return r.st.Add(&repo.Manifest{Class: class, StartedAt: at}) }, nil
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
		w.st().Change(func() { w.st().NeedsFull = "rolled back" })
		return &backup.NoParentError{Class: repo.ClassFrequent, Reason: "the server was rolled back"}
	}
	w.now = w.now.Add(30 * time.Minute)
	w.sendFail = true
	w.run()
	w.r.server(t.Context(), &w.r.cfg.Servers[0]) // no backup is possible any more
	w.sendFail = false
	w.now = w.now.Add(15 * time.Minute)
	w.fail = func(what string) error { t.Errorf("tried %s", what); return nil }
	w.run() // tries to send it again, because nobody has heard of it
	w.run()
	if len(w.said) != 1 || !strings.Contains(w.said[0], "pgstash backup prod") || !strings.Contains(w.said[0], "rolled back") {
		t.Errorf("said %q", w.said)
	}
}

// A restart of the machine must not use up the one try per night, but something
// that brings the machine down each time must not be repeated all night either.
func TestInterrupted(t *testing.T) {
	w := newWorld(t, "")
	for i := range 2 {
		ctx, cancel := context.WithCancel(t.Context())
		w.cancel, w.stopAt, w.uploads = cancel, w.waited+1, 9
		if err := w.r.Run(ctx); (err != nil) != (i > 0) {
			t.Error(err)
		}
		if len(w.said) != i {
			t.Errorf("said %q", w.said)
		}
		w.now = w.now.Add(15 * time.Minute)
	}
	if !slices.Contains(w.log, "11 03:15 full") {
		t.Errorf("no second try: %q", w.log)
	}
	w.log, w.uploads, w.waited = nil, 0, 0
	w.run()
	w.expect("after two interruptions")
	w.now = w.now.Add(24 * time.Hour)
	w.run()
	w.expect("next night", "12 03:30 full", "12 03:30 full published", "12 03:30 prune")
}

func TestOneFullUploadAtATime(t *testing.T) {
	w := newWorld(t, "")
	w.run()
	w.now, w.uploads, w.log = time.Date(2026, 1, 18, 3, 0, 0, 0, time.Local), 200, nil // more than two days
	if err := w.run(); err != nil {
		t.Fatal(err)
	}
	full, daily := 0, 0
	for _, l := range w.log {
		if strings.HasSuffix(l, " full") {
			full++
		}
		if strings.HasSuffix(l, " daily") {
			daily++
		}
	}
	if full != 1 || daily != 2 { // none in the first night
		t.Errorf("%d full and %d daily backups: %q", full, daily, w.log)
	}
}

// The timer can't start a second pgstash while one server's full backup is being
// uploaded, so the first one has to take care of all of them.
func TestOtherServersGoOnDuringAnUpload(t *testing.T) {
	w := newWorld(t, "[[server]]\nname = \"other\"\n")
	start, base := time.Now(), w.now
	const speed = 9000 // 15 minutes take 100 ms
	r := &Runner{cfg: w.r.cfg, log: w.r.log, notify: &notify.Notifier{}, ping: w.r.ping}
	r.heavy.Path = filepath.Join(w.dir, ".heavy-lock")
	r.now = func() time.Time { return base.Add(time.Since(start) * speed) }
	r.sleep = func(ctx context.Context, until time.Time, done <-chan error, wake func() bool) (error, bool) {
		return sleep(ctx, time.Now().Add(until.Sub(r.now())/speed+time.Millisecond), done, wake)
	}
	var mu sync.Mutex
	taken := map[string]int{}
	uploading := make(chan struct{})
	var once sync.Once
	r.open = func(s *config.Server) (session, *state.State, error) {
		if s.Name != "prod" {
			select { // or it may be the one with the full backup first
			case <-uploading:
			case <-time.After(20 * time.Second):
				t.Error("the first server didn't start")
			}
		}
		dir := backup.Dir(r.cfg, s)
		os.MkdirAll(dir, 0o700)
		st := state.Load(dir)
		x := &quick{fake: fake{st: st}}
		x.read = func(class string) error {
			if s.Name == "prod" {
				once.Do(func() { close(uploading) })
			}
			mu.Lock()
			taken[s.Name+" "+class]++
			mu.Unlock()
			if s.Name == "prod" && class == repo.ClassFull {
				time.Sleep(450 * time.Millisecond)
			}
			return st.Add(&repo.Manifest{Class: class, StartedAt: r.now()})
		}
		return x, st, nil
	}
	if err := r.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	if taken["prod full"] != 1 || taken["other full"] != 1 || taken["other frequent"]+taken["other hourly4"] < 1 {
		t.Errorf("got %v", taken)
	}
}

type quick struct {
	fake
	read func(class string) error
}

func (q *quick) Learn(context.Context) error { return q.st.Rebuild(nil) }
func (q *quick) Prune(context.Context) error { return nil }
func (q *quick) Read(_ context.Context, class string) (func(context.Context) error, error) {
	return func(context.Context) error { return q.read(class) }, nil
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

// Only one server is read completely at a time. Small backups of the others don't
// wait for that.
func TestOneHeavyReadAtATime(t *testing.T) {
	w := newWorld(t, "[[server]]\nname = \"other\"\n")
	start, base := time.Now(), w.now
	const speed = 9000 // 15 minutes take 100 ms
	r := &Runner{cfg: w.r.cfg, log: w.r.log, notify: &notify.Notifier{}}
	r.heavy.Path = filepath.Join(w.dir, ".heavy-lock")
	r.now = func() time.Time { return base.Add(time.Since(start) * speed) }
	r.sleep = func(ctx context.Context, until time.Time, done <-chan error, wake func() bool) (error, bool) {
		return sleep(ctx, time.Now().Add(until.Sub(r.now())/speed+time.Millisecond), done, wake)
	}
	var mu sync.Mutex
	var log []string
	reading, most := 0, 0
	r.open = func(s *config.Server) (session, *state.State, error) {
		dir := backup.Dir(r.cfg, s)
		os.MkdirAll(dir, 0o700)
		st := state.Load(dir)
		if !st.Known {
			st.Rebuild([]*repo.Manifest{{Class: repo.ClassFull, StartedAt: base.AddDate(0, 0, -7)}})
			st = state.Load(dir)
		}
		return &slow{fake: fake{st: st}, read: func(class string) error {
			at := r.now()
			st.Started(class, at)
			if class == repo.ClassFull {
				mu.Lock()
				reading++
				most = max(most, reading)
				mu.Unlock()
				time.Sleep(350 * time.Millisecond)
				mu.Lock()
				reading--
				mu.Unlock()
			}
			mu.Lock()
			defer mu.Unlock()
			log = append(log, s.Name+" "+class)
			return st.Add(&repo.Manifest{Class: class, StartedAt: at})
		}}, st, nil
	}
	for range 2 { // the timer starts it again
		if err := r.Run(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	count := func(what string) (n int) {
		for _, l := range log {
			if strings.HasSuffix(l, what) {
				n++
			}
		}
		return n
	}
	if most != 1 || count(" full") != 2 {
		t.Errorf("%d full reads at once: %q", most, log)
	}
	if first := slices.IndexFunc(log, func(l string) bool { return strings.HasSuffix(l, " full") }); first < 1 || !strings.HasSuffix(log[0], " daily") {
		t.Errorf("small backups waited for a full one: %q", log)
	}
}

type slow struct {
	fake
	read func(class string) error
}

func (s *slow) Prune(context.Context) error { return nil }

func (s *slow) Read(_ context.Context, class string) (func(context.Context) error, error) {
	err := s.read(class)
	return func(context.Context) error { return nil }, err
}

func (w *world) ask(class string) (id string) {
	w.t.Helper()
	id, err := state.Ask(backup.Dir(w.r.cfg, &w.r.cfg.Servers[0]), class, w.now)
	if err != nil {
		w.t.Fatal(err)
	}
	return id
}

// Someone asks for a backup in the middle of the day. The timer's pgstash takes
// it, and goes on with the small ones while it uploads.
func TestRequestedBackup(t *testing.T) {
	w := newWorld(t, "")
	w.until(time.Date(2026, 1, 11, 12, 0, 0, 0, time.Local))
	w.log, w.uploads, w.waited = nil, 2, 0
	w.ask(repo.ClassFull)
	if err := w.run(); err != nil {
		t.Fatal(err)
	}
	w.expect("a full backup at noon", "11 12:15 full", "11 12:30 frequent", "11 12:45 full published")
	w.log = nil
	w.run()
	w.expect("the request counts once")
}

func TestOnlyRequests(t *testing.T) {
	w := newWorld(t, `dump = "daily"`)
	if err := w.r.RunAsked(t.Context(), "x"); err != nil {
		t.Fatal(err)
	}
	w.expect("nobody asked")
	w.r.RunAsked(t.Context(), w.ask(repo.ClassDump))
	w.expect("a dump, but not the full backup that is due", "11 03:00 learn", "11 03:00 dump", "11 03:00 prune")
}

func TestOldRequestIsIgnored(t *testing.T) {
	w := newWorld(t, "")
	w.until(time.Date(2026, 1, 11, 6, 0, 0, 0, time.Local))
	w.ask(repo.ClassFull)
	w.log, w.now = nil, w.now.Add(13*time.Hour)
	w.run()
	w.expect("too old", "11 19:15 hourly4")
}

// Another pgstash on this machine is reading a full backup.
func TestRequestWaitsForHeavyLock(t *testing.T) {
	w := newWorld(t, "")
	w.until(time.Date(2026, 1, 11, 6, 0, 0, 0, time.Local))
	other := &fsutil.LockFile{Path: w.r.heavy.Path}
	if ok, err := other.TryLock(); !ok || err != nil {
		t.Fatal(ok, err)
	}
	w.ask(repo.ClassFull)
	w.log, w.now = nil, time.Date(2026, 1, 11, 6, 30, 0, 0, time.Local)
	w.run()
	w.expect("only a small backup", "11 06:30 frequent")
	other.Unlock()
	w.log = nil
	w.run()
	w.expect("now it is possible", "11 06:30 full", "11 06:30 full published")
}

// A server that is added while another one uploads for hours is taken care of at once.
func TestAddedServer(t *testing.T) {
	w := newWorld(t, "[[server]]\nname = \"new\"\n")
	more := *w.r.cfg
	w.r.cfg.Servers = more.Servers[:1]
	uploading, seen := make(chan struct{}), make(chan string, 9)
	first := &Runner{cfg: w.r.cfg, log: w.r.log, notify: &notify.Notifier{}, now: func() time.Time { return w.now }}
	first.sleep = func(ctx context.Context, _ time.Time, done <-chan error, wake func() bool) (error, bool) {
		return sleep(ctx, time.Now().Add(5*time.Millisecond), done, wake)
	}
	first.heavy.Path = filepath.Join(w.dir, ".heavy-lock")
	open := func(s *config.Server) (session, *state.State, error) {
		st := state.Load(t.TempDir())
		return &quick{fake: fake{st: st}, read: func(class string) error {
			if s.Name == "prod" {
				<-uploading
			} else {
				seen <- s.Name
			}
			return st.Add(&repo.Manifest{Class: class, StartedAt: w.now})
		}}, st, nil
	}
	first.open = open
	first.Reload = func() (*config.Config, error) { return &more, nil }
	first.with = func(c *config.Config) (*Runner, error) {
		r := &Runner{cfg: c, log: first.log, notify: first.notify, now: first.now, sleep: first.sleep, open: open}
		r.heavy.Path = first.heavy.Path
		return r, nil
	}
	go func() {
		select {
		case s := <-seen:
			if s != "new" {
				t.Errorf("got %q", s)
			}
		case <-time.After(5 * time.Second):
			t.Error("the new server has to wait")
		}
		close(uploading)
	}()
	if err := first.Run(t.Context()); err != nil {
		t.Error(err)
	}
}

// While something else is being read, a request waits instead of ending without a
// backup: the timer may be off.
func TestRequestWaitsForTheMachine(t *testing.T) {
	w := newWorld(t, "")
	id := w.ask(repo.ClassFull)
	other := fsutil.LockFile{Path: w.r.heavy.Path}
	if ok, err := other.TryLock(); !ok || err != nil {
		t.Fatal(ok, err)
	}
	wait, waits := w.r.sleep, 0
	w.r.sleep = func(ctx context.Context, until time.Time, done <-chan error, wake func() bool) (error, bool) {
		if done != nil {
			return wait(ctx, until, done, wake)
		}
		if waits++; waits == 3 {
			other.Unlock()
		}
		return nil, false
	}
	if err := w.r.RunAsked(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	if waits != 3 || !slices.ContainsFunc(w.log, func(l string) bool { return strings.HasSuffix(l, " full") }) {
		t.Errorf("waited %d times: %q", waits, w.log)
	}
}

// Whoever cancels a waiting request doesn't get the backup later.
func TestCancelledRequest(t *testing.T) {
	w := newWorld(t, "")
	id := w.ask(repo.ClassFull)
	asked := func() string {
		class, _ := state.Asked(backup.Dir(w.r.cfg, &w.r.cfg.Servers[0]), w.now)
		return class
	}
	other := fsutil.LockFile{Path: w.r.heavy.Path}
	other.TryLock()
	defer other.Unlock()
	ctx, cancel := context.WithCancel(t.Context())
	sleep := w.r.sleep
	w.r.sleep = func(context.Context, time.Time, <-chan error, func() bool) (error, bool) { cancel(); return nil, false }
	if err := w.r.RunAsked(ctx, id); !errors.Is(err, context.Canceled) {
		t.Errorf("got %v", err)
	}
	w.r.sleep = sleep
	if a := asked(); a != "" {
		t.Errorf("%s is still requested", a)
	}
	// A request that someone else made since then stays, for whoever takes it.
	w.ask(repo.ClassFull)
	if err := w.r.RunAsked(t.Context(), id); err != nil {
		t.Error(err)
	}
	if a := asked(); a != repo.ClassFull {
		t.Errorf("the request of someone else is gone")
	}
}

// Whoever is told that a request was withdrawn doesn't get the backup, no matter
// when it happens.
func TestWithdrawnAtAnyMoment(t *testing.T) {
	results := map[bool]int{}
	for moment := 1; moment <= 40; moment++ {
		w := newWorld(t, "")
		id := w.ask(repo.ClassDump)
		calls, withdrawn := 0, false
		w.r.now = func() time.Time {
			if calls++; calls == moment {
				withdrawn = state.Answered(backup.Dir(w.r.cfg, &w.r.cfg.Servers[0]), id)
			}
			return w.now
		}
		if err := w.r.Run(t.Context()); err != nil {
			t.Fatal(err)
		}
		took := slices.ContainsFunc(w.log, func(l string) bool { return strings.HasSuffix(l, " dump") })
		if took == withdrawn {
			t.Errorf("moment %d: withdrawn %v, but dump taken %v", moment, withdrawn, took)
		}
		results[withdrawn]++
	}
	if len(results) != 2 {
		t.Errorf("tested only one side: %v", results)
	}
}

// Withdrawing a request doesn't take away the same backup that is due anyway.
func TestWithdrawnButDue(t *testing.T) {
	for _, class := range []string{repo.ClassFull, repo.ClassDump} {
		for moment := 1; moment <= 10; moment++ {
			w := newWorld(t, `dump = "daily"`)
			id := w.ask(class)
			calls := 0
			w.r.now = func() time.Time {
				if calls++; calls == moment {
					state.Answered(backup.Dir(w.r.cfg, &w.r.cfg.Servers[0]), id)
				}
				return w.now
			}
			w.run()
			if n := len(slices.DeleteFunc(slices.Clone(w.log), func(l string) bool { return !strings.HasSuffix(l, "11 03:00 "+class) })); n != 1 {
				t.Errorf("%s, moment %d: taken %d times at once: %q", class, moment, n, w.log)
			}
		}
	}
}

// A request that got too old while it waited is a failure, not a success.
func TestWaitedTooLong(t *testing.T) {
	w := newWorld(t, "")
	id := w.ask(repo.ClassFull)
	other := fsutil.LockFile{Path: w.r.heavy.Path}
	other.TryLock()
	defer other.Unlock()
	w.r.sleep = func(_ context.Context, until time.Time, done <-chan error, _ func() bool) (error, bool) {
		w.now = w.now.Add(time.Hour)
		return nil, done != nil
	}
	if err := w.r.RunAsked(t.Context(), id); err == nil || !strings.Contains(err.Error(), "not taken") {
		t.Errorf("got %v", err)
	}
}

// The last moment of the night for a full backup. A small one that was requested and
// withdrawn doesn't take its place.
func TestWithdrawnSmallOneBeforeFull(t *testing.T) {
	for moment := 1; moment <= 10; moment++ {
		w := newWorld(t, "")
		id := w.ask(repo.ClassFrequent)
		calls, withdrawn := 0, false
		w.r.now = func() time.Time {
			if calls++; calls == moment {
				withdrawn = state.Answered(backup.Dir(w.r.cfg, &w.r.cfg.Servers[0]), id)
			}
			return w.now
		}
		w.run()
		full := slices.Contains(w.log, "11 03:00 full")
		if withdrawn && !full {
			t.Errorf("moment %d: %q", moment, w.log)
		}
	}
}

// A dump request gets too old while a physical backup is read.
func TestDumpRequestExpires(t *testing.T) {
	w := newWorld(t, "")
	w.run()
	w.now = w.now.Add(24 * time.Hour)
	w.ask(repo.ClassDump)
	w.fail = func(what string) error {
		if what == repo.ClassDaily {
			w.now = w.now.Add(13 * time.Hour)
		}
		return nil
	}
	w.run()
	if !slices.Contains(w.log, "12 03:00 daily") || slices.ContainsFunc(w.log, func(l string) bool { return strings.HasSuffix(l, " dump") }) {
		t.Errorf("a surprise in the middle of the day: %q", w.log)
	}
}

// A full backup was requested and is due as well. It is taken once, whenever the lock of
// another one becomes free.
func TestRequestedAndDueIsTakenOnce(t *testing.T) {
	for moment := 1; moment <= 10; moment++ {
		w := newWorld(t, "")
		w.ask(repo.ClassFull)
		other := fsutil.LockFile{Path: w.r.heavy.Path}
		if ok, err := other.TryLock(); !ok || err != nil {
			t.Fatal(ok, err)
		}
		calls := 0
		w.r.now = func() time.Time {
			if calls++; calls == moment {
				other.Unlock()
			}
			return w.now
		}
		for range 3 {
			w.run()
			w.now = w.now.Add(15 * time.Minute)
		}
		if n := len(slices.DeleteFunc(slices.Clone(w.log), func(l string) bool { return !strings.HasSuffix(l, " full") })); n != 1 {
			t.Errorf("moment %d: taken %d times: %q", moment, n, w.log)
		}
	}
}
