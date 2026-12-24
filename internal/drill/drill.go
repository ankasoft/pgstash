// Package drill proves regularly that backups can be restored. It runs on a machine of
// its own, because it needs a private key.
package drill

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"filippo.io/age"

	"github.com/ankasoft/pgstash/internal/alert"
	"github.com/ankasoft/pgstash/internal/config"
	"github.com/ankasoft/pgstash/internal/crypt"
	"github.com/ankasoft/pgstash/internal/fsutil"
	"github.com/ankasoft/pgstash/internal/notify"
	"github.com/ankasoft/pgstash/internal/pg"
	"github.com/ankasoft/pgstash/internal/repo"
	"github.com/ankasoft/pgstash/internal/restore"
	"github.com/ankasoft/pgstash/internal/schedule"
	"github.com/ankasoft/pgstash/internal/state"
	"github.com/ankasoft/pgstash/internal/store"
)

// Kinds of problems.
const (
	KindBad    = "the restore test" // a backup is bad
	KindNoTest = "starting the restore test"
)

const (
	retryAfter = time.Hour
	// patience is how many attempts in a row may fail before someone hears about it.
	// The network or this machine may just have been away.
	patience = 3
	// maxAge is when a newest backup is so old that something must be wrong. Problems
	// that need attention sooner are reported by the server itself.
	maxAge = 24 * time.Hour
)

// ErrBusy means that a test of the same server is running already.
var ErrBusy = errors.New("another restore test of this server is running")

// Tester tests the backups of one server.
type Tester struct {
	drill  *config.Drill
	repo   *repo.Repo // for the download, which rides out an outage
	quick  *repo.Repo // for the list
	log    *slog.Logger
	notify alert.Sender
	now    func() time.Time

	// For tests.
	image func(ctx context.Context, m *repo.Manifest, scope string) (pg.Runner, error)
	try   func(ctx context.Context, r *repo.Repo, chain []*repo.Manifest, o restore.Options, log *slog.Logger) (*restore.Report, error)
	ping  func(ctx context.Context, url string) error
	clean func(ctx context.Context) error
}

// New prepares the test of one server.
func New(c *config.Config, d *config.Drill, log *slog.Logger) (*Tester, error) {
	r, err := c.Repo()
	if err != nil {
		return nil, err
	}
	hasty := *c
	if hasty.Storage.MaxAttempts == 0 {
		hasty.Storage.MaxAttempts = 8
	}
	quick, err := hasty.Repo()
	if err != nil {
		return nil, err
	}
	n, err := c.Notifier()
	if err != nil {
		return nil, err
	}
	t := &Tester{drill: d, repo: r, quick: quick, log: log.With("server", d.Server), notify: n, now: time.Now, try: restore.Try, ping: notify.Ping}
	t.image = t.docker
	t.clean = func(ctx context.Context) error { return Clean(ctx, d) }
	return t, nil
}

// Clean deletes what an interrupted test left behind, which is unencrypted data. It works
// even if New doesn't.
func Clean(ctx context.Context, d *config.Drill) error {
	t := &Tester{drill: d}
	return restore.RemoveAbandoned(ctx, t.target(), &pg.Docker{Scope: t.scope()})
}

func (t *Tester) dir() string { return Dir(t.drill) }

// Dir is where a test keeps its state, and the restored data while it runs.
func Dir(d *config.Drill) string { return filepath.Join(d.WorkDir, d.Server) }

// Due reports whether the weekly test should start.
func Due(d *config.Drill, last *state.Drill, now time.Time) bool {
	if last == nil {
		return true
	}
	past := func(t time.Time) time.Time { // the clock may have been wrong
		if t.After(now.Add(time.Hour)) {
			return time.Time{}
		}
		return t
	}
	day, at := d.Weekly()
	return past(last.Finished).Before(schedule.LastWeekly(now, day, at)) && now.Sub(past(last.Started)) >= retryAfter
}

// Next returns when the test runs after now, if this machine is on.
func Next(d *config.Drill, last *state.Drill, now time.Time) time.Time {
	if Due(d, last, now) {
		return now
	}
	day, at := d.Weekly()
	if last.Finished.Before(schedule.LastWeekly(now, day, at)) {
		return last.Started.Add(retryAfter)
	}
	return schedule.NextWeekly(now, day, at)
}

// Run tests the newest backup and tells people what came out. A repo.DamagedError means
// that the backup is bad. After any other error, nothing is known about it. If onlyIfDue is
// true, it does nothing unless a test is due.
func (t *Tester) Run(ctx context.Context, onlyIfDue bool) (text string, err error) {
	if err := os.MkdirAll(t.dir(), 0o700); err != nil {
		return "", err
	}
	lock := fsutil.LockFile{Path: filepath.Join(t.dir(), "lock")}
	if ok, err := lock.TryLock(); err != nil {
		return "", err
	} else if !ok {
		if onlyIfDue {
			return "", nil
		}
		return "", ErrBusy
	}
	defer lock.Unlock()
	st := state.Load(t.dir())
	desk := &alert.Desk{Server: t.drill.Server, State: st, Notify: t.notify, Log: t.log, Now: t.now}
	desk.CatchUp(ctx)
	t.deliver(ctx, desk)
	// Before anything else can fail: this is unencrypted data.
	if err := t.clean(ctx); err != nil {
		err = fmt.Errorf("remove what an interrupted test left behind: %w", err)
		desk.Failed(ctx, KindNoTest, t.drill.Server+": "+err.Error(), err, patience)
		return "", err
	}
	if onlyIfDue && !Due(t.drill, st.Drill, t.now()) {
		return "", nil
	}
	start := t.now()
	if err := st.Change(func() {
		if st.Drill == nil {
			st.Drill = &state.Drill{}
		}
		st.Drill.Started = start
	}); err != nil {
		return "", err
	}
	res, err := t.test(ctx)
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	name := t.drill.Server
	var bad *repo.DamagedError
	if err != nil && !errors.As(err, &bad) {
		t.log.Error("the restore test could not be done", "error", err)
		desk.Failed(ctx, KindNoTest, fmt.Sprintf("%s: the restore test could not be done, so nothing is known about the backups. pgstash tries again every hour.\n%s", name, res.public), err, patience)
		return "", err
	}
	// People hear about a bad backup before the test counts as done. If this machine goes
	// down in between, the test runs again.
	if err != nil {
		res.text = err.Error()
		t.log.Error("the restore test found a problem", "backup", res.id, "error", err)
		desk.Failed(ctx, KindBad, fmt.Sprintf("%s: THE RESTORE TEST FAILED.\n%s\n\nTake a new full backup on the database server: pgstash backup %s\nThen test it here: pgstash drill %s", name, res.public, name, name), err, 1)
	} else {
		desk.Worked(ctx, KindBad)
	}
	desk.Worked(ctx, KindNoTest)
	if serr := st.Change(func() {
		d := st.Drill
		d.Finished, d.Good, d.Backup, d.Text = t.now(), err == nil, res.id, res.text
		if d.Good {
			d.LastGood = d.Finished
		}
		d.Ping = d.Good && t.drill.PingURL != ""
		if !d.Good {
			d.Message = ""
		} else if onlyIfDue && len(t.notify.Channels()) > 0 {
			d.Message = name + ": the restore test passed.\n" + res.public
		}
	}); serr != nil {
		return "", errors.Join(err, serr)
	}
	if err != nil {
		return "", err
	}
	t.deliver(ctx, desk)
	return res.text, nil
}

// deliver sends the good news. What doesn't get through is sent again next time.
func (t *Tester) deliver(ctx context.Context, desk *alert.Desk) {
	d := desk.State.Drill
	if d == nil || d.Message == "" && !d.Ping {
		return
	}
	told := d.Message != "" && desk.Tell(ctx, "ok", d.Message)
	pinged := false
	if t.drill.PingURL == "" { // not any more
		pinged = true
	} else if d.Ping {
		err := t.ping(ctx, t.drill.PingURL)
		if pinged = err == nil; err != nil {
			t.log.Warn("could not send the ping", "error", err)
		}
	}
	if err := desk.State.Change(func() {
		if told {
			d.Message = ""
		}
		d.Ping = d.Ping && !pinged
	}); err != nil {
		t.log.Error("could not save the state", "error", err)
	}
}

func (t *Tester) docker(ctx context.Context, m *repo.Manifest, scope string) (pg.Runner, error) {
	image := Image(t.drill, m)
	d := &pg.Docker{Image: image, Scope: scope, CPUs: t.drill.CPUs}
	if err := d.Fetch(ctx, func() { t.log.Info("downloading the Docker image", "image", image) }); err != nil {
		return nil, err
	}
	return d, pg.CheckVersion(ctx, d, m.Postgres.Major(), false)
}

// Image returns the Docker image for testing m. The backup, which someone else may have
// written, only decides between the two official ones. They sort text differently.
func Image(d *config.Drill, m *repo.Manifest) string {
	if d.DockerImage != "" {
		return d.DockerImage
	}
	image := fmt.Sprintf("postgres:%d", m.Postgres.Major())
	if strings.Contains(m.Postgres.Image, "alpine") {
		image += "-alpine"
	}
	return image
}

// Choose returns the newest physical backup with everything it needs. problem says why
// a newer one can't be used, or that there is none that is recent.
func Choose(s *repo.Scan, now time.Time) (chain []*repo.Manifest, problem error) {
	ms := repo.Physical(s.Usable)
	var unread, bad error
	for _, b := range s.Bad {
		class, id, ok := b.Location()
		if !ok || class == repo.ClassDump {
			continue
		}
		if len(ms) > 0 && s.Compare(repo.Ref{Class: class, ID: id}, ms[len(ms)-1].Ref()) <= 0 {
			continue
		}
		var u *repo.UnreadError
		if errors.As(b.Err, &u) { // storage has a problem, not the backup
			unread = fmt.Errorf("%s: %w", b.Key, b.Err)
		} else {
			bad = fmt.Errorf("the newer backup %s can't be used: %w", id, b.Err)
		}
	}
	switch {
	case unread != nil && (bad == nil || len(ms) == 0):
		return nil, unread
	case len(ms) == 0 && bad != nil:
		return nil, &repo.DamagedError{Err: fmt.Errorf("no backup is usable: %w", bad)}
	case len(ms) == 0:
		return nil, &repo.DamagedError{Err: errors.New("there are no backups")}
	case bad != nil:
		problem = &repo.DamagedError{Err: bad}
	}
	m := ms[len(ms)-1]
	ended := m.EndedAt
	if stored := s.Stored[m.Ref()]; ended.After(stored) { // the clock of the server was ahead
		ended = stored
	}
	if age := now.Sub(ended); problem == nil && age > maxAge {
		problem = &repo.DamagedError{Err: fmt.Errorf("the newest backup is %d hours old. Is the database server still taking backups?", int(age.Hours()))}
	}
	chain, err := repo.Chain(ms, m)
	if err != nil {
		return nil, &repo.DamagedError{Err: err}
	}
	return chain, problem
}

// result is what a test found out. public is the part of text that may leave this machine.
type result struct{ id, text, public string }

func (t *Tester) test(ctx context.Context) (res result, err error) {
	defer func() {
		if err != nil && res.public == "" {
			res.public = err.Error()
		}
	}()
	ids, err := t.drill.Identities()
	if err != nil {
		return res, err
	}
	s, err := t.quick.Scan(ctx, t.drill.Server)
	if err != nil {
		return res, err
	}
	chain, problem := Choose(s, t.now())
	if len(chain) == 0 {
		return res, problem
	}
	m := chain[len(chain)-1]
	// Read-only credentials can't do this. The newest backup is safe for days anyway.
	if release, err := t.quick.Pin(ctx, m); err == nil {
		defer release()
	} else {
		t.log.Debug("the backup is not marked as being restored", "error", err)
	}
	start := t.now()
	rep, err := t.restore(ctx, chain, ids)
	private := "What PostgreSQL said may contain data, so it is only on this machine. See it with: pgstash status " + t.drill.Server
	res.id = m.ID
	if err != nil {
		public := err.Error()
		var said *restore.ServerError
		if errors.As(err, &said) {
			public = said.Public + ". " + private
		}
		res.public = fmt.Sprintf("backup %s: %s", m.ID, public)
		err = fmt.Errorf("backup %s: %w", m.ID, err)
		var bad *repo.DamagedError
		if errors.As(err, &bad) && said == nil { // the download
			if gone := t.gone(ctx, chain); gone != nil {
				res, err = result{public: gone.Error()}, gone
			}
		}
		if problem != nil { // which is bad enough, even if this test could not be done
			res.public = problem.Error() + "\n" + res.public
			err = errors.Join(problem, err)
		}
		return res, err
	}
	res.text = fmt.Sprintf("Backup %s (%s, %d parts) opens and has the data as of %s. Read %d rows in %d tables of %d databases in %s.",
		m.ID, m.Class, len(chain), m.EndedAt.Local().Format("2006-01-02 15:04"), rep.Rows, rep.Relations, rep.Databases, t.now().Sub(start).Round(time.Second))
	for _, w := range rep.Warnings {
		res.text += "\nNote: " + strings.TrimSpace(w)
	}
	res.public = res.text
	if len(rep.Said) > 0 {
		res.public += "\nNote: PostgreSQL gave warnings. " + private
		for _, w := range rep.Said {
			res.text += "\nNote: " + strings.TrimSpace(w)
		}
	}
	if problem != nil {
		res.public = problem.Error() + "\n" + res.public
		return res, fmt.Errorf("%w\n%s", problem, res.text)
	}
	return res, nil
}

func (t *Tester) target() string { return filepath.Join(t.dir(), "copy") }

// scope marks our containers.
func (t *Tester) scope() string { return "drill:" + t.target() }

func (t *Tester) restore(ctx context.Context, chain []*repo.Manifest, ids []age.Identity) (*restore.Report, error) {
	target := t.target()
	if err := pg.CheckTarget(target); err != nil {
		return nil, err
	}
	run, err := t.image(ctx, chain[len(chain)-1], t.scope())
	if err != nil {
		return nil, err
	}
	return t.try(ctx, t.repo, chain, restore.Options{Target: target, Identities: ids, Runner: run, MinFree: int64(t.drill.MinFreeGB * (1 << 30))}, t.log)
}

// gone returns an error if a part of the chain was deleted because it was too old while
// we were downloading. That says nothing bad about the backups.
func (t *Tester) gone(ctx context.Context, chain []*repo.Manifest) error {
	for _, m := range chain {
		ok, err := t.quick.Exists(ctx, m)
		if err != nil {
			return fmt.Errorf("find out whether backup %s still exists: %w", m.ID, err)
		}
		if !ok {
			return fmt.Errorf("backup %s was deleted during the test", m.ID)
		}
	}
	return nil
}

// Check finds out whether a test could start, without downloading much.
func Check(ctx context.Context, c *config.Config, d *config.Drill, log *slog.Logger) (note string, err error) {
	t, err := New(c, d, log)
	if err != nil {
		return "", err
	}
	ids, err := d.Identities()
	if err != nil {
		return "", err
	}
	s, err := t.quick.Scan(ctx, d.Server)
	if err != nil {
		return "", err
	}
	chain, problem := Choose(s, time.Now())
	if len(chain) == 0 {
		return "", problem
	}
	m := chain[len(chain)-1]
	for _, m := range chain {
		if err := t.quick.ReadFile(ctx, m, restore.SmallestFile, ids, restore.Discard); err != nil {
			if errors.Is(err, crypt.ErrWrongKey) {
				err = fmt.Errorf("the key in %s does not open it. Add its public key to public_keys on the database server. It opens only backups taken after that, starting with the next full one", d.KeyFile)
			}
			return "", fmt.Errorf("backup %s: %w", m.ID, err)
		}
	}
	if _, err := t.image(ctx, m, "check:"+t.dir()); err != nil {
		return "", err
	}
	need, err := restore.Need(chain)
	if err != nil {
		return "", err
	}
	free, err := fsutil.Free(existing(t.dir()))
	if err != nil {
		return "", err
	}
	if floor := int64(d.MinFreeGB * (1 << 30)); free-need < floor {
		return "", fmt.Errorf("the test needs about %s plus a reserve of %s, but only %s is free in %s", fsutil.Size(need), fsutil.Size(floor), fsutil.Size(free), d.WorkDir)
	}
	note = fmt.Sprintf("the test needs about %s, %s is free", fsutil.Size(need), fsutil.Size(free))
	if problem != nil {
		note += ". " + problem.Error()
	}
	return note, nil
}

func existing(p string) string {
	for {
		if _, err := os.Stat(p); err == nil || p == filepath.Dir(p) {
			return p
		}
		p = filepath.Dir(p)
	}
}

// Access finds out what the storage credentials can do.
func Access(ctx context.Context, r *repo.Repo) (note string, err error) {
	key := r.Prefix + "check/" + repo.NewID(time.Now())
	w, err := r.Store.Create(ctx, key)
	if err == nil {
		if _, err = w.Write([]byte("pgstash storage check\n")); err == nil {
			err = w.Commit()
		}
		if err != nil {
			w.Abort()
		}
	}
	switch {
	case store.Refused(err):
		return "read-only, as it should be", nil
	case err != nil:
		return "", err
	}
	r.Store.Delete(ctx, key)
	return "these credentials can write. This machine only needs to read: with read-only ones, someone who gets into it can't delete or replace backups", nil
}
