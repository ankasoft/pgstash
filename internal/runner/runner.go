// Package runner does what is due: it is what the timer starts.
package runner

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ankasoft/pgstash/internal/alert"
	"github.com/ankasoft/pgstash/internal/backup"
	"github.com/ankasoft/pgstash/internal/config"
	"github.com/ankasoft/pgstash/internal/fsutil"
	"github.com/ankasoft/pgstash/internal/notify"
	"github.com/ankasoft/pgstash/internal/repo"
	"github.com/ankasoft/pgstash/internal/schedule"
	"github.com/ankasoft/pgstash/internal/state"
)

// Kinds of problems. Each is reported and solved on its own.
const (
	kindFull        = "full backup"
	kindIncremental = "incremental backup"
	kindDump        = "dump"
	kindCleanup     = "deleting old backups"
	kindStorage     = "storage"
)

// pruneEvery is how often old backups are deleted. It is a bit less than a day,
// so that it doesn't move to a later hour every day.
const pruneEvery = 23 * time.Hour

func kindOf(class string) string {
	switch class {
	case repo.ClassFull:
		return kindFull
	case repo.ClassDump:
		return kindDump
	}
	return kindIncremental
}

// session is the part of backup.Session that is needed here.
type session interface {
	Learn(context.Context) error
	Read(ctx context.Context, class string) (publish func(context.Context) error, err error)
	Dump(context.Context) error
	Prune(context.Context) error
	Close()
}

type realSession struct{ *backup.Session }

func (r realSession) Read(ctx context.Context, class string) (func(context.Context) error, error) {
	u, err := r.Session.Read(ctx, class)
	if err != nil {
		return nil, err
	}
	return u.Publish, nil
}

func (r realSession) Dump(ctx context.Context) error {
	_, err := r.Take(ctx, repo.ClassDump)
	return err
}

func (r realSession) Prune(ctx context.Context) error {
	_, err := r.Session.Prune(ctx, false)
	return err
}

// Runner takes scheduled backups of all servers.
type Runner struct {
	cfg     *config.Config
	version string
	log     *slog.Logger
	notify  alert.Sender

	heavy fsutil.LockFile // only one full backup or dump is read at a time on this machine
	only  string          // take just this request, by its ID
	took  *atomic.Bool    // whether that has happened

	// Reload reads the configuration again. It is called now and then while a run
	// goes on, to find servers that were added. Optional.
	Reload func() (*config.Config, error)

	// Replaced in tests.
	with  func(*config.Config) (*Runner, error) // a runner for another configuration
	now   func() time.Time
	sleep func(ctx context.Context, until time.Time, done <-chan error, wake func() bool) (error, bool)
	open  func(*config.Server) (session, *state.State, error)
	ping  func(context.Context, string) error
}

// New returns a runner for the servers in c.
func New(c *config.Config, version string, log *slog.Logger) (*Runner, error) {
	n, err := c.Notifier()
	if err != nil {
		return nil, err
	}
	r := &Runner{cfg: c, version: version, log: log, notify: n, now: time.Now, sleep: sleep, ping: notify.Ping}
	r.with = func(c *config.Config) (*Runner, error) { return New(c, version, log) }
	r.heavy.Path = filepath.Join(c.SpoolDir, ".heavy-lock")
	r.open = func(s *config.Server) (session, *state.State, error) {
		own := *c // Open changes it, and servers run in parallel
		x, err := backup.Open(&own, s, version, log.With("server", s.Name))
		if err != nil {
			return nil, nil, err
		}
		return realSession{x}, x.State, nil
	}
	return r, nil
}

// sleep waits until a time, until done delivers, which it reports, or until wake
// returns true.
func sleep(ctx context.Context, until time.Time, done <-chan error, wake func() bool) (error, bool) {
	t := time.NewTimer(time.Until(until))
	defer t.Stop()
	look := time.NewTicker(5 * time.Second)
	defer look.Stop()
	for {
		select {
		case err := <-done:
			return err, true
		case <-t.C:
			return nil, false
		case <-look.C:
			if wake() {
				return nil, false
			}
		}
	}
}

// tryHeavy returns false if a full backup or dump of any server is being read.
func (r *Runner) tryHeavy() bool {
	ok, err := r.heavy.TryLock()
	if err != nil {
		r.log.Error("could not lock "+r.heavy.Path, "error", err)
	}
	return ok
}

// request returns the class and the ID of a requested backup that this run takes.
func (r *Runner) request(s *config.Server) (class, id string) {
	class, id = state.Asked(backup.Dir(r.cfg, s), r.now())
	if r.only != "" && r.only != id {
		return "", ""
	}
	return class, id
}

func (r *Runner) asked(s *config.Server) string {
	class, _ := r.request(s)
	return class
}

// crowd counts the servers that are being worked on.
type crowd struct {
	mu    sync.Mutex
	busy  int
	empty chan error // closed when nothing is left to do
}

func (c *crowd) leave() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.busy--; c.busy == 0 {
		close(c.empty)
	}
}

// join returns false if everyone has left.
func (c *crowd) join() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.busy == 0 {
		return false
	}
	c.busy++
	return true
}

// RunAsked takes only the backup that was requested with this ID. While a full one
// is under way, small ones are taken as scheduled, because the timer can't.
func (r *Runner) RunAsked(ctx context.Context, id string) error {
	r.only, r.took = id, new(atomic.Bool)
	err := r.Run(ctx)
	for i := range r.cfg.Servers {
		// Whoever stopped us doesn't want it later either.
		s := &r.cfg.Servers[i]
		waiting := state.Answered(backup.Dir(r.cfg, s), id)
		if ctx.Err() != nil || err != nil || r.took.Load() {
			continue
		}
		if waiting {
			err = fmt.Errorf("%s: the backup was not taken, because another one was running for too long", s.Name)
		}
	}
	if ctx.Err() == nil && err == nil && !r.took.Load() {
		r.log.Info("this run took no backup: its request was withdrawn, replaced or already taken care of")
	}
	return errors.Join(err, ctx.Err())
}

// Run does everything that is due now. It goes on while a full backup of any
// server is under way: the timer doesn't start a second pgstash, and smaller
// backups must not wait for it.
func (r *Runner) Run(ctx context.Context) error {
	var mu sync.Mutex
	errs := map[string]error{}
	all := &crowd{busy: len(r.cfg.Servers), empty: make(chan error)}
	var wg sync.WaitGroup
	start := func(r *Runner, s *config.Server) {
		wg.Go(func() {
			told := false
			for {
				if err := r.server(ctx, s); err != nil {
					mu.Lock()
					errs[s.Name] = fmt.Errorf("%s: %w", s.Name, err) // the last one is enough
					mu.Unlock()
				} else if r.only != "" && r.asked(s) != "" && ctx.Err() == nil {
					// Something else is being read. The timer may be off, so
					// nobody would take care of the request later.
					if !told {
						r.log.Info("waiting for another backup on this machine", "server", s.Name)
						told = true
					}
					r.sleep(ctx, r.now().Add(5*time.Second), nil, func() bool { return ctx.Err() != nil })
					continue
				}
				all.leave()
				wake := func() bool { return r.asked(s) != "" }
				if _, over := r.sleep(ctx, schedule.NextTick(r.now()), all.empty, wake); over || !all.join() {
					return
				}
			}
		})
	}
	known := map[string]bool{}
	for i := range r.cfg.Servers {
		known[r.cfg.Servers[i].Name] = true
		start(r, &r.cfg.Servers[i])
	}
	// A server that is added during a long upload must not wait for its end.
	added := func() {
		c, err := r.Reload()
		if err != nil {
			return // the next run tells
		}
		var own *Runner
		for i := range c.Servers {
			s := &c.Servers[i]
			if known[s.Name] {
				continue
			}
			if own == nil {
				if own, err = r.with(c); err != nil {
					return
				}
			}
			if all.join() {
				known[s.Name] = true
				r.log.Info("a server was added to the configuration", "server", s.Name)
				start(own, s)
			}
		}
	}
	if r.Reload != nil && r.only == "" && len(known) > 0 {
		wg.Go(func() {
			for {
				if _, over := r.sleep(ctx, r.now().Add(30*time.Second), all.empty, func() bool { return false }); over {
					return
				}
				added()
			}
		})
	}
	wg.Wait()
	var out []error
	for _, name := range slices.Sorted(maps.Keys(errs)) {
		out = append(out, errs[name])
	}
	return errors.Join(out...)
}

func (r *Runner) server(ctx context.Context, s *config.Server) error {
	if r.only != "" && r.asked(s) == "" {
		return nil
	}
	x, st, err := r.open(s)
	if errors.Is(err, backup.ErrRunning) {
		r.log.Info("another pgstash is working on this server", "server", s.Name)
		return nil
	}
	if err != nil {
		return err
	}
	defer x.Close()
	w := &work{Runner: r, server: s, x: x, state: st}
	w.catchUp(ctx)
	if !st.Known {
		if err := w.note(ctx, kindStorage, x.Learn(ctx)); err != nil {
			return err
		}
	}
	w.loop(ctx)
	return errors.Join(w.errs...)
}

// work is one run for one server.
type work struct {
	*Runner
	server *config.Server
	x      session
	state  *state.State

	full  chan error // the result of a full backup that is under way, or nil
	since time.Time  // when that one began

	failed string    // the class of the last small backup, if it failed
	next   time.Time // when a scheduled one of that class may be taken again
	errs   []error

	manual bool  // someone waits for the full backup, and hears about its result
	result error // of that one
}

// catchUp deals with what the last run left undone.
func (w *work) catchUp(ctx context.Context) {
	w.desk().CatchUp(ctx)
	for _, class := range w.state.Interrupted() {
		// Full backups and dumps are tried once per night. This one doesn't
		// count, unless it keeps happening.
		w.state.TryAgain(class, kindOf(class))
		w.finish(ctx, class, errors.New("it was interrupted, for example by a restart of this machine"))
	}
}

func (w *work) loop(ctx context.Context) {
	defer func() {
		if w.full != nil { // it ends soon, because ctx has ended
			w.finish(ctx, repo.ClassFull, <-w.full)
		}
	}()
	busy := false
	for ctx.Err() == nil {
		h := w.state.History()
		if w.full != nil {
			h.Read[repo.ClassFull] = w.now() // one at a time, even if it takes days
			if !h.WaitsForFull() {
				// Small ones go on, but a daily one beside it is of no use unless
				// the full one needs more than a day.
				h.Published[repo.ClassFull] = w.since
			}
		} else if h.Read[repo.ClassFull].Before(w.since) {
			h.Read[repo.ClassFull] = w.since // it failed before it read anything
		}
		// scheduled returns what is due. In a run for requests that is nothing,
		// except while the timer can't do its work because of us.
		scheduled := func() string {
			if w.only != "" && w.full == nil {
				return ""
			}
			return w.server.Schedule().Physical(w.now(), h)
		}
		// claim returns false if the request was withdrawn or replaced just now.
		claim := func(id string) bool {
			ok := state.Answered(backup.Dir(w.cfg, w.server), id)
			if ok && w.only != "" && id == w.only {
				w.took.Store(true)
			}
			return ok
		}
		class := ""
		asked, id := w.request(w.server)
		switch {
		case asked == "" || asked == repo.ClassDump:
		case asked != repo.ClassFull:
			if claim(id) {
				class = asked
			}
		case w.full != nil:
			claim(id) // it is under way
		case w.tryHeavy():
			if claim(id) {
				class = asked
			} else {
				w.heavy.Unlock()
			}
		}
		if class == "" {
			class = scheduled()
			if class == repo.ClassFull && !w.tryHeavy() {
				// Later. A small backup doesn't have to wait.
				h.Read[class] = w.now()
				class = scheduled()
			}
			if now, id := w.request(w.server); now != "" && now == class {
				claim(id) // this is it, also if it came just now; don't take it twice
			} else if class != "" && class == w.failed && w.now().Before(w.next) {
				class = "" // a waiting request wakes us every few seconds
			}
		}
		if class == repo.ClassFull {
			w.startFull(ctx)
			busy = false // nothing to clean up before it ends
		} else if class != "" {
			busy = true
			err := w.small(ctx, class)
			w.failed = ""
			if err != nil {
				w.failed, w.next = class, schedule.NextTick(w.now())
			}
			w.finish(ctx, class, err)
		}
		due := w.only == "" && w.server.Schedule().DumpDue(w.now(), w.state.History())
		asked, id = w.request(w.server) // that may have taken hours
		if ctx.Err() == nil && class != repo.ClassFull && (due || asked == repo.ClassDump) && w.tryHeavy() {
			if asked == repo.ClassDump && claim(id) || due {
				busy = true
				err := w.x.Dump(ctx)
				w.heavy.Unlock()
				w.finish(ctx, repo.ClassDump, err)
			} else {
				w.heavy.Unlock()
			}
		}
		// Also after a failure: failed uploads leave something behind.
		if ctx.Err() == nil && busy && !w.prunedLately() {
			w.fail(w.note(ctx, kindCleanup, w.x.Prune(ctx)))
		}
		busy = false
		if w.full == nil {
			return
		}
		wake := func() bool { return w.asked(w.server) != "" }
		if err, done := w.sleep(ctx, schedule.NextTick(w.now()), w.full, wake); done {
			w.full, busy = nil, true
			w.finish(ctx, repo.ClassFull, err)
		}
	}
}

func (w *work) prunedLately() bool {
	ago := w.now().Sub(w.state.LastPrune())
	return ago >= 0 && ago < pruneEvery
}

// startFull takes a full backup in the background. The caller has locked heavy, which is
// released when everything is read.
func (w *work) startFull(ctx context.Context) {
	done := make(chan error, 1)
	w.full, w.since = done, w.now()
	go func() {
		publish, err := w.x.Read(ctx, repo.ClassFull)
		w.heavy.Unlock()
		if err == nil {
			err = publish(ctx)
		}
		done <- err
	}()
}

func (w *work) small(ctx context.Context, class string) error {
	publish, err := w.x.Read(ctx, class)
	if err != nil {
		return err
	}
	return publish(ctx)
}

// finish records how a backup went.
func (w *work) finish(ctx context.Context, class string, err error) {
	if w.manual && class == repo.ClassFull {
		w.result = err
		return
	}
	if err == nil || ctx.Err() == nil {
		w.state.Ended(class)
	}
	w.fail(w.note(ctx, kindOf(class), err))
	if err == nil && class != repo.ClassDump && w.server.PingURL != "" {
		if err := w.ping(ctx, w.server.PingURL); err != nil {
			w.log.Warn("could not send the ping", "server", w.server.Name, "error", err)
		}
	}
}

func (w *work) fail(err error) {
	if err != nil {
		w.errs = append(w.errs, err)
	}
}

// note keeps track of a problem and tells people when it starts, goes on or
// ends. It returns err, or nil if we were merely asked to stop.
func (w *work) note(ctx context.Context, kind string, err error) error {
	name := w.server.Name
	if err == nil {
		w.desk().Worked(ctx, kind)
		return nil
	}
	if ctx.Err() != nil {
		w.log.Info("stopped", "server", name, "during", kind)
		return nil
	}
	w.log.Error(kind+" failed", "server", name, "error", err)
	text, threshold := fmt.Sprintf("%s: %s failed.\n%v", name, kind, err), 1
	var np *backup.NoParentError
	switch {
	case errors.As(err, &np) && w.full != nil:
		text = fmt.Sprintf("%s: no incremental backups until the full one that is under way is published.\n%v", name, err)
	case errors.As(err, &np):
		// Nothing is tried until the next full backup, so this is the only
		// chance to speak up.
		text = fmt.Sprintf("%s: no incremental backups until the next full one, which is taken at night (%s). To take it now, run: pgstash backup %s\n%v", name, w.server.Night, name, err)
	case kind == kindIncremental:
		threshold = 2 // the next one is minutes away
	}
	w.desk().Failed(ctx, kind, text, err, threshold)
	return fmt.Errorf("%s: %w", kind, err)
}

func (w *work) desk() *alert.Desk {
	return &alert.Desk{Server: w.server.Name, State: w.state, Notify: w.notify, Log: w.log, Now: w.now}
}

// Backup takes one backup because someone asked for it. If the server has a schedule,
// small backups go on during a full one, because the timer can't take them meanwhile.
func Backup(ctx context.Context, c *config.Config, s *config.Server, class string, scheduled bool, version string, log *slog.Logger) (*repo.Manifest, error) {
	r, err := New(c, version, log)
	if err != nil {
		return nil, err
	}
	x, err := backup.Open(c, s, version, log)
	if err != nil {
		return nil, err
	}
	defer x.Close()
	if err := x.Learn(ctx); err != nil {
		return nil, err
	}
	m, err := take(ctx, r, x, s, class, scheduled)
	if ctx.Err() != nil {
		x.State.TryAgain(class, kindOf(class)) // being stopped doesn't count as tonight's backup
	}
	x.State.Ended(class)
	if err != nil {
		return nil, err
	}
	w := &work{Runner: r, server: s, state: x.State}
	w.note(ctx, kindOf(class), nil)
	return m, nil
}

func take(ctx context.Context, r *Runner, x *backup.Session, s *config.Server, class string, scheduled bool) (*repo.Manifest, error) {
	if class != repo.ClassFull && class != repo.ClassDump {
		return x.Take(ctx, class)
	}
	if ok, err := r.heavy.TryLock(); err != nil {
		return nil, err
	} else if !ok {
		return nil, errors.New("a full backup or dump is being read on this machine. Two at once would be too much for it, so try again later")
	}
	if class == repo.ClassDump {
		defer r.heavy.Unlock()
		return x.Take(ctx, class)
	}
	rs := &manualSession{realSession: realSession{x}}
	if err := beside(ctx, r, rs, x.State, s, scheduled); err != nil {
		return nil, err
	}
	return rs.full, nil
}

// manualSession remembers the full backup that was taken.
type manualSession struct {
	realSession
	full *repo.Manifest
}

func (s *manualSession) Read(ctx context.Context, class string) (func(context.Context) error, error) {
	u, err := s.Session.Read(ctx, class)
	if err != nil {
		return nil, err
	}
	if class == repo.ClassFull {
		s.full = u.Manifest()
	}
	return u.Publish, nil
}

// beside takes a full backup, and small ones beside it if they are scheduled. The caller
// has locked heavy.
func beside(ctx context.Context, r *Runner, x session, st *state.State, s *config.Server, scheduled bool) error {
	r.only = "none" // leave requests to the timer
	w := &work{Runner: r, server: s, x: x, state: st, manual: true}
	w.startFull(ctx)
	if !scheduled {
		return <-w.full
	}
	w.loop(ctx)
	return w.result
}

// Report describes a server from what this machine remembers.
type Report struct {
	Last     map[string]state.Backup
	Running  map[string]time.Time // since when, by class
	Asked    string               // the class of a requested backup that has not started
	Request  string               // its ID
	Problems []string
	Notes    []string // worth knowing, but nothing is wrong
	Next     time.Time
	Healthy  bool
}

// Status reads the saved state of a server.
func Status(c *config.Config, s *config.Server, now time.Time) Report {
	st := state.Load(backup.Dir(c, s))
	r := Report{Last: st.Published, Running: st.Running, Notes: st.Notes, Next: s.Schedule().Next(now, st.History())}
	r.Asked, r.Request = state.Asked(backup.Dir(c, s), now)
	add := func(format string, a ...any) { r.Problems = append(r.Problems, fmt.Sprintf(format, a...)) }
	var last time.Time
	for class, b := range st.Published {
		if class != repo.ClassDump && b.StartedAt.After(last) {
			last = b.StartedAt
		}
		if class != repo.ClassDump && b.EndedAt.After(last) {
			last = b.EndedAt // a full one may take hours
		}
	}
	every := s.Schedule().Every
	switch {
	case last.IsZero():
		add("there is no backup yet")
	case now.Sub(last) > 2*every+schedule.Tick:
		add("the last backup is from %s", last.Local().Format("2006-01-02 15:04"))
	case last.Sub(now) > time.Hour:
		add("the last backup is from the future (%s). Check the clock of this machine", last.Local().Format("2006-01-02 15:04"))
	}
	late := func(class, what string, limit time.Duration) {
		if at := st.Published[class].StartedAt; !at.IsZero() && now.Sub(at) > limit {
			add("the last %s is from %s", what, at.Local().Format("2006-01-02 15:04"))
		}
	}
	const day = 24 * time.Hour
	late(repo.ClassFull, "full backup", 8*day)
	switch s.Dump {
	case schedule.DumpDaily:
		late(repo.ClassDump, "dump", 2*day)
	case schedule.DumpWeekly:
		late(repo.ClassDump, "dump", 8*day)
	}
	if st.NeedsFull != "" {
		add("incremental backups need a new full backup: %s", st.NeedsFull)
	}
	var kinds []string
	for k := range st.Problems {
		kinds = append(kinds, k)
	}
	slices.Sort(kinds)
	for _, k := range kinds {
		p := st.Problems[k]
		add("%s failed %d time(s) since %s: %s", k, p.Count, p.Since.Local().Format("2006-01-02 15:04"), p.Message)
	}
	r.Healthy = len(r.Problems) == 0
	return r
}
