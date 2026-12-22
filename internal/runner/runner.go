// Package runner does what is due: it is what the timer starts.
package runner

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/ankasoft/pgstash/internal/backup"
	"github.com/ankasoft/pgstash/internal/config"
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

type sender interface {
	Channels() []string
	Send(context.Context, notify.Message) error
}

// Runner takes scheduled backups of all servers.
type Runner struct {
	cfg     *config.Config
	version string
	log     *slog.Logger
	notify  sender

	heavy sync.Mutex // only one full backup or dump is read at a time, of all servers

	// Replaced in tests.
	now   func() time.Time
	sleep func(context.Context, time.Time, <-chan error) (error, bool)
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

// sleep waits until a time or until done delivers, which it reports.
func sleep(ctx context.Context, until time.Time, done <-chan error) (error, bool) {
	t := time.NewTimer(time.Until(until))
	defer t.Stop()
	select {
	case err := <-done:
		return err, true
	case <-t.C:
	}
	return nil, false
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

// Run does everything that is due now. It goes on while a full backup of any
// server is being uploaded: the timer doesn't start a second pgstash, and smaller
// backups must not wait for it.
func (r *Runner) Run(ctx context.Context) error {
	errs := make([]error, len(r.cfg.Servers))
	all := &crowd{busy: len(errs), empty: make(chan error)}
	var wg sync.WaitGroup
	for i := range r.cfg.Servers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s := &r.cfg.Servers[i]
			for {
				if err := r.server(ctx, s); err != nil {
					errs[i] = fmt.Errorf("%s: %w", s.Name, err) // the last one is enough
				}
				all.leave()
				if _, over := r.sleep(ctx, schedule.NextTick(r.now()), all.empty); over || !all.join() {
					return
				}
			}
		}()
	}
	wg.Wait()
	return errors.Join(errs...)
}

func (r *Runner) server(ctx context.Context, s *config.Server) error {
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

	upload chan error // of a full backup, nil if there is none
	errs   []error
}

// catchUp deals with what the last run left undone.
func (w *work) catchUp(ctx context.Context) {
	for kind, text := range w.state.AllUntold() {
		if w.tell(ctx, "problem", text) {
			w.state.Alerted(kind, w.now())
		}
	}
	for _, class := range w.state.Interrupted() {
		// Full backups and dumps are tried once per night. This one doesn't
		// count, unless it keeps happening.
		w.state.TryAgain(class, kindOf(class))
		w.finish(ctx, class, errors.New("it was interrupted, for example by a restart of this machine"))
	}
}

func (w *work) loop(ctx context.Context) {
	defer func() {
		if w.upload != nil { // it ends soon, because ctx has ended
			w.finish(ctx, repo.ClassFull, <-w.upload)
		}
	}()
	for ctx.Err() == nil {
		busy, h := false, w.state.History()
		if w.upload != nil {
			h.Read[repo.ClassFull] = w.now() // one at a time, even if it takes days
		}
		class := w.server.Schedule().Physical(w.now(), h)
		if class == repo.ClassFull && !w.heavy.TryLock() {
			// Later tonight. A small backup doesn't have to wait.
			h.Read[class] = w.now()
			class = w.server.Schedule().Physical(w.now(), h)
		}
		if class != "" {
			busy = true
			w.physical(ctx, class)
		}
		if ctx.Err() == nil && w.server.Schedule().DumpDue(w.now(), w.state.History()) && w.heavy.TryLock() {
			busy = true
			err := w.x.Dump(ctx)
			w.heavy.Unlock()
			w.finish(ctx, repo.ClassDump, err)
		}
		// Also after a failure: failed uploads leave something behind.
		if ctx.Err() == nil && busy && !w.prunedLately() {
			w.fail(w.note(ctx, kindCleanup, w.x.Prune(ctx)))
		}
		if w.upload == nil {
			return
		}
		if err, done := w.sleep(ctx, schedule.NextTick(w.now()), w.upload); done {
			w.upload = nil
			w.finish(ctx, repo.ClassFull, err)
		}
	}
}

func (w *work) prunedLately() bool {
	ago := w.now().Sub(w.state.LastPrune())
	return ago >= 0 && ago < pruneEvery
}

// physical takes a backup. For a full one, the caller has locked heavy.
func (w *work) physical(ctx context.Context, class string) {
	publish, err := w.x.Read(ctx, class)
	if class == repo.ClassFull {
		w.heavy.Unlock()
	}
	if err == nil && class == repo.ClassFull {
		w.upload = make(chan error, 1)
		go func(done chan<- error) { done <- publish(ctx) }(w.upload)
		return
	}
	if err == nil {
		err = publish(ctx)
	}
	w.finish(ctx, class, err)
}

// finish records how a backup went.
func (w *work) finish(ctx context.Context, class string, err error) {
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
		if p := w.state.Worked(kind); p != nil {
			w.tell(ctx, "solved", fmt.Sprintf("%s: %s works again. It had failed since %s.", name, kind, p.Since.Local().Format("2006-01-02 15:04")))
		}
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
	case errors.As(err, &np):
		// Nothing is tried until the next full backup, so this is the only
		// chance to speak up.
		text = fmt.Sprintf("%s: no incremental backups until the next full one, which is taken at night (%s). To take it now, run: pgstash backup %s\n%v", name, w.server.Night, name, err)
	case kind == kindIncremental:
		threshold = 2 // the next one is minutes away
	}
	if w.state.Failed(kind, w.now(), err, threshold) {
		if w.tell(ctx, "problem", text) {
			w.state.Alerted(kind, w.now())
		} else if len(w.notify.Channels()) > 0 {
			w.state.Untold(kind, text)
		}
	}
	return fmt.Errorf("%s: %w", kind, err)
}

func (w *work) tell(ctx context.Context, status, text string) bool {
	if len(w.notify.Channels()) == 0 {
		return false
	}
	host, _ := os.Hostname()
	if err := w.notify.Send(ctx, notify.Message{Server: w.server.Name, Host: host, Status: status, Text: "pgstash on " + host + "\n" + text, Time: w.now()}); err != nil {
		w.log.Error("could not send a notification", "server", w.server.Name, "error", err)
		return false
	}
	return true
}

// Backup takes one backup because someone asked for it.
func Backup(ctx context.Context, c *config.Config, s *config.Server, class, version string, log *slog.Logger) (*repo.Manifest, error) {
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
	m, err := x.Take(ctx, class)
	x.State.Ended(class)
	if err != nil {
		return nil, err
	}
	w := &work{Runner: r, server: s, state: x.State}
	w.note(ctx, kindOf(class), nil)
	return m, nil
}

// Report describes a server from what this machine remembers.
type Report struct {
	Last     map[string]state.Backup
	Problems []string
	Next     time.Time
	Healthy  bool
}

// Status reads the saved state of a server.
func Status(c *config.Config, s *config.Server, now time.Time) Report {
	st := state.Load(backup.Dir(c, s))
	r := Report{Last: st.Published, Next: s.Schedule().Next(now, st.History())}
	add := func(format string, a ...any) { r.Problems = append(r.Problems, fmt.Sprintf(format, a...)) }
	var last time.Time
	for class, b := range st.Published {
		if class != repo.ClassDump && b.StartedAt.After(last) {
			last = b.StartedAt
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
