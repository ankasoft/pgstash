package drill

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"filippo.io/age"

	"github.com/ankasoft/pgstash/internal/config"
	"github.com/ankasoft/pgstash/internal/notify"
	"github.com/ankasoft/pgstash/internal/pg"
	"github.com/ankasoft/pgstash/internal/repo"
	"github.com/ankasoft/pgstash/internal/restore"
	"github.com/ankasoft/pgstash/internal/state"
	"github.com/ankasoft/pgstash/internal/store"
)

type outbox struct {
	sent []notify.Message
	down bool
}

func (o *outbox) Channels() []string { return []string{"test"} }
func (o *outbox) Send(_ context.Context, m notify.Message) error {
	if o.down {
		return errors.New("no network")
	}
	o.sent = append(o.sent, m)
	return nil
}

type fixture struct {
	*Tester
	t     *testing.T
	mem   *store.Memory
	key   age.Recipient
	mail  *outbox
	pings int
	clock time.Time
	tried []string // IDs
	fail  error
	dirty error // what cleaning up returns
}

func newFixture(t *testing.T) *fixture {
	id, _ := age.GenerateX25519Identity()
	key := filepath.Join(t.TempDir(), "key")
	os.WriteFile(key, []byte(id.String()), 0o600)
	d := &config.Drill{Server: "prod", KeyFile: key, WorkDir: t.TempDir(), PingURL: "https://ping"}
	if err := d.Check(); err != nil {
		t.Fatal(err)
	}
	f := &fixture{t: t, mem: store.NewMemory(), key: id.Recipient(), mail: &outbox{}, clock: time.Date(2026, 1, 6, 12, 0, 0, 0, time.Local)} // a Tuesday
	r := &repo.Repo{Store: f.mem, ObjectSize: 1 << 20}
	f.Tester = &Tester{drill: d, repo: r, quick: r, log: slog.New(slog.DiscardHandler), notify: f.mail,
		now:   func() time.Time { return f.clock },
		image: func(context.Context, *repo.Manifest, string) (pg.Runner, error) { return nil, nil },
		clean: func(context.Context) error { return f.dirty },
		ping:  func(context.Context, string) error { f.pings++; return nil },
		try: func(_ context.Context, _ *repo.Repo, chain []*repo.Manifest, _ restore.Options, _ *slog.Logger) (*restore.Report, error) {
			f.tried = append(f.tried, chain[len(chain)-1].ID)
			if f.fail != nil {
				return nil, f.fail
			}
			return &restore.Report{Databases: 3, Relations: 40, Rows: 1000}, nil
		}}
	return f
}

func (f *fixture) publish(old time.Duration, parent *repo.Manifest) *repo.Manifest {
	at := f.clock.Add(-old)
	f.mem.Now = func() time.Time { return at }
	m := &repo.Manifest{ID: repo.NewID(at), Server: "prod", Class: repo.ClassFull, StartedAt: at, EndedAt: at, Encryption: repo.Encryption{Scheme: "age"},
		Postgres: repo.Postgres{VersionNum: 180001, SystemIdentifier: "1", Timeline: 1, StartLSN: "0/2000028", EndLSN: "0/2000120"}}
	if parent != nil {
		m.Class, m.Ancestors = repo.ClassFrequent, append(slices.Clone(parent.Ancestors), parent.Ref())
	}
	w := f.repo.NewWriter(m, []age.Recipient{f.key})
	if err := w.AddFile(f.t.Context(), restore.SmallestFile, strings.NewReader("small")); err != nil {
		f.t.Fatal(err)
	}
	if err := w.Publish(f.t.Context()); err != nil {
		f.t.Fatal(err)
	}
	return m
}

func (f *fixture) last() string {
	if len(f.mail.sent) == 0 {
		return ""
	}
	m := f.mail.sent[len(f.mail.sent)-1]
	return m.Status + ": " + m.Text
}

func damaged(err error) bool { var d *repo.DamagedError; return errors.As(err, &d) }

func TestGoodBackup(t *testing.T) {
	f := newFixture(t)
	full := f.publish(2*time.Hour, nil)
	m := f.publish(time.Hour, full)
	text, err := f.Run(t.Context(), true)
	if err != nil || !strings.Contains(text, m.ID+" (frequent, 2 parts)") || !strings.Contains(text, "1000 rows in 40 tables") {
		t.Fatal(text, err)
	}
	if f.pings != 1 || !strings.HasPrefix(f.last(), "ok: ") {
		t.Errorf("%d pings, %q", f.pings, f.last())
	}
	// Not again before next Monday.
	f.clock = f.clock.Add(24 * time.Hour)
	if text, err := f.Run(t.Context(), true); text != "" || err != nil || len(f.tried) != 1 {
		t.Error(text, err, f.tried)
	}
	st := state.Load(Dir(f.drill)).Drill
	if next := Next(f.drill, st, f.clock); next.Weekday() != time.Monday || next.Hour() != 12 || !Due(f.drill, st, next) || Due(f.drill, st, next.Add(-time.Minute)) {
		t.Error(next)
	}
	// Unless someone asks. Then nobody else has to hear about it.
	f.publish(0, nil)
	if text, err := f.Run(t.Context(), false); text == "" || err != nil || len(f.mail.sent) != 1 {
		t.Error(text, err, f.last())
	}
}

func TestBadBackup(t *testing.T) {
	f := newFixture(t)
	f.publish(time.Hour, nil)
	f.fail = &repo.DamagedError{Err: errors.New("a page is damaged")}
	if _, err := f.Run(t.Context(), true); !damaged(err) || !strings.Contains(f.last(), "problem: ") || !strings.Contains(f.last(), "a page is damaged") || f.pings != 0 {
		t.Fatal(err, f.last())
	}
	if d := state.Load(Dir(f.drill)).Drill; d.Good || d.Finished.IsZero() || !strings.Contains(d.Text, "a page is damaged") {
		t.Errorf("%+v", d)
	}
	f.fail = nil
	if _, err := f.Run(t.Context(), false); err != nil || !strings.HasPrefix(f.last(), "solved: ") {
		t.Fatal(err, f.last())
	}
}

// A test that could not be done says nothing about the backup.
func TestNoResult(t *testing.T) {
	f := newFixture(t)
	f.publish(time.Hour, nil)
	f.fail = errors.New("Docker is not running")
	for i := range patience {
		if len(f.mail.sent) > 0 {
			t.Fatalf("a message after %d attempts: %s", i, f.last())
		}
		if _, err := f.Run(t.Context(), true); err == nil || damaged(err) {
			t.Fatal(err)
		}
		if text, err := f.Run(t.Context(), true); text != "" || err != nil {
			t.Fatal("tried again at once:", text, err)
		}
		f.clock = f.clock.Add(retryAfter)
	}
	if len(f.mail.sent) != 1 || !strings.Contains(f.last(), "nothing is known about the backups") {
		t.Fatal(f.last())
	}
	f.fail = nil
	if _, err := f.Run(t.Context(), true); err != nil || !strings.HasPrefix(f.mail.sent[1].Status, "solved") || !strings.HasPrefix(f.last(), "ok") {
		t.Fatal(err, f.last())
	}
}

func TestDeletedDuringTheTest(t *testing.T) {
	f := newFixture(t)
	m := f.publish(time.Hour, nil)
	try := f.try
	f.try = func(ctx context.Context, r *repo.Repo, chain []*repo.Manifest, o restore.Options, log *slog.Logger) (*restore.Report, error) {
		f.mem.Delete(ctx, "full/prod/"+m.ID+"/manifest.json")
		f.fail = &repo.DamagedError{Err: errors.New("an object is missing")}
		return try(ctx, r, chain, o, log)
	}
	if _, err := f.Run(t.Context(), false); err == nil || damaged(err) || !strings.Contains(err.Error(), "was deleted during the test") {
		t.Fatal(err)
	}
}

// A good older backup must not hide that newer ones are unusable or missing.
func TestNewestBackup(t *testing.T) {
	for name, c := range map[string]struct {
		prepare func(f *fixture)
		want    string
	}{
		"none": {func(*fixture) {}, "there are no backups"},
		"old":  {func(f *fixture) { f.publish(30*time.Hour, nil) }, "30 hours old"},
		"newer one is broken": {func(f *fixture) {
			f.publish(3*time.Hour, nil)
			m := f.publish(time.Hour, nil)
			f.mem.Delete(f.t.Context(), "full/prod/"+m.ID+"/"+restore.SmallestFile+".age.00001")
		}, "newer backup"},
		"all broken": {func(f *fixture) {
			m := f.publish(time.Hour, nil)
			f.mem.Delete(f.t.Context(), "full/prod/"+m.ID+"/"+restore.SmallestFile+".age.00001")
		}, "no backup is usable"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			c.prepare(f)
			if _, err := f.Run(t.Context(), true); !damaged(err) || !strings.Contains(err.Error(), c.want) || f.pings != 0 {
				t.Error(err)
			}
		})
	}
	// An older one that is broken doesn't matter.
	f := newFixture(t)
	m := f.publish(3*time.Hour, nil)
	f.publish(time.Hour, nil)
	f.mem.Delete(t.Context(), "full/prod/"+m.ID+"/"+restore.SmallestFile+".age.00001")
	if _, err := f.Run(t.Context(), true); err != nil {
		t.Error(err)
	}
}

func TestImageIsNotTakenFromTheBackup(t *testing.T) {
	m := &repo.Manifest{Postgres: repo.Postgres{VersionNum: 180001, Image: "evil:18"}}
	if got := Image(&config.Drill{}, m); got != "postgres:18" {
		t.Error(got)
	}
	m.Postgres.Image = "evil:18-alpine"
	if got := Image(&config.Drill{}, m); got != "postgres:18-alpine" {
		t.Error(got)
	}
	if got := Image(&config.Drill{DockerImage: "postgis/postgis:18-3.6"}, m); got != "postgis/postgis:18-3.6" {
		t.Error(got)
	}
}

// flaky can't open some objects for a while.
type flaky struct {
	store.Store
	down string
}

func (f *flaky) Open(ctx context.Context, key string, off int64) (io.ReadCloser, error) {
	if f.down != "" && strings.Contains(key, f.down) {
		return nil, errors.New("status 503")
	}
	return f.Store.Open(ctx, key, off)
}

func TestStorageOutageIsNotABadBackup(t *testing.T) {
	f := newFixture(t)
	f.publish(2*time.Hour, nil)
	m := f.publish(time.Hour, nil)
	f.quick = &repo.Repo{Store: &flaky{f.mem, m.ID}, ObjectSize: 1 << 20}
	if _, err := f.Run(t.Context(), true); err == nil || damaged(err) || !strings.Contains(err.Error(), "503") {
		t.Fatal(err)
	}
}

// An old backup that can't be read says nothing about the newest one, unless that one
// needs it.
func TestOldBackupCannotBeRead(t *testing.T) {
	f := newFixture(t)
	old := f.publish(9*time.Hour, nil)
	full := f.publish(5*time.Hour, nil)
	f.publish(time.Hour, full)
	f.quick = &repo.Repo{Store: &flaky{f.mem, old.ID}, ObjectSize: 1 << 20}
	if _, err := f.Run(t.Context(), false); err != nil {
		t.Error(err)
	}
	f.quick = &repo.Repo{Store: &flaky{f.mem, full.ID}, ObjectSize: 1 << 20}
	if _, err := f.Run(t.Context(), false); err == nil || damaged(err) {
		t.Error(err)
	}
}

// What PostgreSQL says can contain data. It must not leave this machine.
func TestDataStaysHere(t *testing.T) {
	const secret = "card 4111"
	f := newFixture(t)
	f.publish(time.Hour, nil)
	try := f.try
	f.try = func(ctx context.Context, r *repo.Repo, chain []*repo.Manifest, o restore.Options, log *slog.Logger) (*restore.Report, error) {
		rep, err := try(ctx, r, chain, o, log)
		if err == nil {
			rep.Said = []string{"WARNING: " + secret}
			rep.Warnings = []string{"not everything was checked"}
		}
		return rep, err
	}
	check := func(want string) {
		t.Helper()
		for _, m := range f.mail.sent {
			if strings.Contains(m.Text, secret) {
				t.Errorf("sent: %s", m.Text)
			}
		}
		if !strings.Contains(f.last(), want) || !strings.Contains(f.last(), "pgstash status prod") {
			t.Error(f.last())
		}
	}
	text, err := f.Run(t.Context(), true)
	if err != nil || !strings.Contains(text, secret) || !strings.Contains(state.Load(Dir(f.drill)).Drill.Text, secret) {
		t.Fatal(text, err)
	}
	check("not everything was checked")
	f.fail = &restore.ServerError{Public: "a table is damaged", Err: &repo.DamagedError{Err: errors.New("ERROR: " + secret)}}
	if _, err := f.Run(t.Context(), false); !damaged(err) || !strings.Contains(err.Error(), secret) {
		t.Fatal(err)
	}
	check("a table is damaged")
	f.fail = &restore.ServerError{Public: "no idea", Err: errors.New("ERROR: " + secret)}
	for range patience {
		if _, err := f.Run(t.Context(), false); err == nil || damaged(err) {
			t.Fatal(err)
		}
	}
	check("no idea")
}

// Otherwise a monitor would report for a week that tests have stopped.
func TestGoodNewsIsSentLater(t *testing.T) {
	f := newFixture(t)
	f.publish(time.Hour, nil)
	ping := f.ping
	f.mail.down = true
	f.ping = func(context.Context, string) error { return errors.New("no network") }
	if _, err := f.Run(t.Context(), true); err != nil || len(f.mail.sent) > 0 {
		t.Fatal(err)
	}
	if _, err := f.Run(t.Context(), false); err != nil { // doesn't replace the message
		t.Fatal(err)
	}
	f.mail.down, f.ping = false, ping
	for range 2 {
		if text, err := f.Run(t.Context(), true); text != "" || err != nil || len(f.mail.sent) != 1 || f.pings != 1 || !strings.HasPrefix(f.last(), "ok: ") {
			t.Fatal(text, err, f.pings, f.last())
		}
	}
}

// Damage that was found in the restored data doesn't depend on the storage any more.
func TestDamageSurvivesAnOutage(t *testing.T) {
	f := newFixture(t)
	m := f.publish(time.Hour, nil)
	try := f.try
	f.fail = &restore.ServerError{Public: "damaged data", Err: &repo.DamagedError{Err: errors.New("an index")}}
	f.try = func(ctx context.Context, r *repo.Repo, chain []*repo.Manifest, o restore.Options, log *slog.Logger) (*restore.Report, error) {
		f.mem.Delete(ctx, "full/prod/"+m.ID+"/manifest.json")
		return try(ctx, r, chain, o, log)
	}
	if _, err := f.Run(t.Context(), true); !damaged(err) {
		t.Fatal(err)
	}
}

// The test of an older backup can fail for any reason. The newest is still damaged.
func TestDamageIsNotHidden(t *testing.T) {
	f := newFixture(t)
	f.publish(3*time.Hour, nil)
	m := f.publish(time.Hour, nil)
	f.mem.Delete(t.Context(), "full/prod/"+m.ID+"/"+restore.SmallestFile+".age.00001")
	f.fail = errors.New("the key does not open it")
	if _, err := f.Run(t.Context(), true); !damaged(err) || !strings.Contains(f.last(), "newer backup "+m.ID) || !strings.Contains(f.last(), "does not open") {
		t.Fatal(err, f.last())
	}
}

// The clock of the database server was a day ahead when it took the first one.
func TestClockWasAhead(t *testing.T) {
	now := time.Date(2026, 1, 6, 12, 0, 0, 0, time.UTC)
	m := &repo.Manifest{ID: repo.NewID(now.Add(20 * time.Hour)), Class: repo.ClassFull, EndedAt: now.Add(20 * time.Hour)}
	newer := repo.Ref{Class: repo.ClassFull, ID: repo.NewID(now.Add(-time.Hour))}
	s := &repo.Scan{Usable: []*repo.Manifest{m}, Stored: map[repo.Ref]time.Time{m.Ref(): now.Add(-4 * time.Hour), newer: now.Add(-time.Hour)},
		Bad: []repo.BadBackup{{Key: "full/prod/" + newer.ID + "/manifest.json", Err: &repo.UnreadError{Err: errors.New("503")}}}}
	if _, err := Choose(s, now); err == nil || damaged(err) {
		t.Error(err)
	}
	s.Bad, s.Stored[m.Ref()] = nil, now.Add(-30*time.Hour)
	if _, err := Choose(s, now); !damaged(err) || !strings.Contains(err.Error(), "30 hours old") {
		t.Error(err)
	}
}

func TestLeftoversAreAProblem(t *testing.T) {
	f := newFixture(t)
	f.publish(time.Hour, nil)
	f.dirty = errors.New("busy")
	if _, err := f.Run(t.Context(), true); err == nil || damaged(err) || len(f.tried) > 0 {
		t.Fatal(err)
	}
}

func TestInterrupted(t *testing.T) {
	f := newFixture(t)
	f.publish(time.Hour, nil)
	ctx, cancel := context.WithCancel(t.Context())
	f.fail = &repo.DamagedError{Err: errors.New("killed")}
	try := f.try
	f.try = func(c context.Context, r *repo.Repo, chain []*repo.Manifest, o restore.Options, log *slog.Logger) (*restore.Report, error) {
		cancel()
		return try(c, r, chain, o, log)
	}
	if _, err := f.Run(ctx, true); !errors.Is(err, context.Canceled) || len(f.mail.sent) > 0 {
		t.Fatal(err, f.last())
	}
	if d := state.Load(Dir(f.drill)).Drill; !d.Finished.IsZero() || !Due(f.drill, d, f.clock.Add(retryAfter)) {
		t.Errorf("%+v", d)
	}
}
