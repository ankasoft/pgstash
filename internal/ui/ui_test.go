package ui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"filippo.io/age"
	"github.com/charmbracelet/x/ansi"

	"github.com/ankasoft/pgstash/internal/check"
	"github.com/ankasoft/pgstash/internal/config"
	"github.com/ankasoft/pgstash/internal/job"
	"github.com/ankasoft/pgstash/internal/repo"
	"github.com/ankasoft/pgstash/internal/runner"
	pgsetup "github.com/ankasoft/pgstash/internal/setup"
	"github.com/ankasoft/pgstash/internal/state"
)

var noon = time.Date(2026, 12, 23, 12, 10, 0, 0, time.Local)

// fake is a backend without anything behind it.
type fake struct {
	mu   sync.Mutex
	over overview
	all  *listing
	did  []string
	job_ job.Info
	log  []job.Line

	listErr, checkErr error
	keyErr            error
	programs_         []program
	applyErr          []error // of each try
	plan              restorePlan
	setup             *setupPlan
	found             []pgsetup.Server
	info              *pgsetup.Info
	space             int64
	secrets           map[string]string
}

func (f *fake) do(format string, a ...any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.did = append(f.did, fmt.Sprintf(format, a...))
}

func (f *fake) overview() overview { return f.over }
func (f *fake) servers(_ context.Context, c *config.Config) ([]string, error) {
	f.do("servers in %s with %s", c.Storage.Endpoint, c.Storage.SecretAccessKey)
	return []string{"production"}, f.listErr
}
func (f *fake) list(_ context.Context, _ *config.Config, server string) (*listing, error) {
	return f.all, f.listErr
}
func (f *fake) ask(_ context.Context, server, class string) error {
	f.do("ask %s %s", server, class)
	return nil
}
func (f *fake) withdraw(server, id string) bool {
	f.do("withdraw %s %s", server, id)
	return true
}
func (f *fake) programs(context.Context, *repo.Manifest) []program {
	return f.programs_
}
func (f *fake) keyFits(string, []*repo.Manifest) error { return f.keyErr }
func (f *fake) free(string) (int64, error)             { return f.space, nil }
func (f *fake) startRestore(_ context.Context, _ *config.Config, p restorePlan) (string, error) {
	f.plan = p
	return "20261223T120000Z-aaaaaaaa", nil
}
func (f *fake) job(string) (job.Info, []job.Line, error) { return f.job_, f.log, nil }
func (f *fake) cancel(id string) error                   { f.do("cancel"); return nil }
func (f *fake) check(_ context.Context, o check.Options, report func(check.Result)) error {
	f.do("check locks=%v notify=%v", o.Locks, o.Notify)
	report(check.Result{What: "storage"})
	report(check.Result{What: "server production", Err: errors.New("line one\nline two")})
	return f.checkErr
}
func (f *fake) testAlert(context.Context) error { f.do("test alert"); return nil }
func (f *fake) edit(c []config.Change) error {
	for _, x := range c {
		f.do("set %s%s.%s=%v", x.Section, x.Server, x.Key, x.Value)
	}
	return nil
}
func (f *fake) saveSecret(name, value string) (string, error) {
	if f.secrets == nil {
		f.secrets = map[string]string{}
	}
	f.secrets[name] = value
	return "/etc/pgstash/" + name, nil
}
func (f *fake) schedule(_ context.Context, on bool) error { f.do("schedule %v", on); return nil }
func (f *fake) find(context.Context) []pgsetup.Server     { return f.found }
func (f *fake) look(context.Context, *pgsetup.Server) (*pgsetup.Info, error) {
	if f.info == nil {
		return nil, errors.New("permission denied")
	}
	return f.info, nil
}
func (f *fake) tryStorage(_ context.Context, c *config.Config) ([]string, error) {
	f.do("try %s", c.Storage.Endpoint)
	return []string{"old"}, f.listErr
}
func (f *fake) apply(_ context.Context, p *setupPlan, report func(check.Result)) error {
	f.setup = p
	f.do("apply")
	if err := p.cfg.Check(); err != nil {
		return err
	}
	var err error
	if len(f.applyErr) > 0 {
		err, f.applyErr = f.applyErr[0], f.applyErr[1:]
	}
	report(check.Result{What: "prepare PostgreSQL"})
	report(check.Result{What: "connect as pgstash", Err: err})
	return err
}

func manifest(class string, at time.Time, parents ...*repo.Manifest) *repo.Manifest {
	m := &repo.Manifest{ID: repo.NewID(at), Server: "production", Class: class, StartedAt: at, EndedAt: at.Add(time.Minute), UploadedAt: at.Add(2 * time.Minute),
		Postgres:   repo.Postgres{Version: "18.6", VersionNum: 180006, SystemIdentifier: "1", Timeline: 1, StartLSN: "0/1000000", EndLSN: "0/2000000", RestoredBytes: 1 << 30, Arch: "amd64", Image: "postgres:18"},
		Encryption: repo.Encryption{Recipients: []string{"age1one", "age1two"}},
		Files:      []repo.File{{Name: "base.tar.zst", Objects: []repo.Object{{Name: "x", Size: 300 << 20}}}}}
	for _, p := range parents {
		m.Ancestors = append(m.Ancestors, p.Ref())
	}
	return m
}

func newFake() *fake {
	full := manifest(repo.ClassFull, noon.Add(-57*time.Hour))
	daily := manifest(repo.ClassDaily, noon.Add(-9*time.Hour), full)
	last := manifest(repo.ClassFrequent, noon.Add(-10*time.Minute), full, daily)
	dump := manifest(repo.ClassDump, noon.Add(-10*time.Hour))
	c := &config.Config{SpoolDir: "/var/lib/pgstash", Storage: config.Storage{Endpoint: "https://x", Bucket: "b"}, Encryption: config.Encryption{PublicKeys: []string{"age1one"}},
		Servers: []config.Server{{Name: "production", DockerContainer: "pg", PasswordFile: "/etc/pgstash/pgpass"}, {Name: "reporting"}}}
	if err := c.Check(); err != nil {
		panic(err)
	}
	r := runner.Report{Last: map[string]state.Backup{}, Healthy: true, Next: noon.Add(20 * time.Minute)}
	for _, m := range []*repo.Manifest{full, daily, last, dump} {
		r.Last[m.Class] = state.Backup{ID: m.ID, StartedAt: m.StartedAt, EndedAt: m.EndedAt, PublishedAt: m.UploadedAt, Bytes: m.StoredBytes()}
	}
	return &fake{
		over: overview{host: "db1", path: "/etc/pgstash/config.toml", cfg: c, timer: timerOn,
			servers: []serverInfo{{name: "production", where: "Docker", Report: r}, {name: "reporting", where: "native", Report: r}}},
		all:       &listing{at: noon, usable: []*repo.Manifest{full, dump, daily, last}, scan: &repo.Scan{}},
		space:     100 << 30,
		programs_: []program{{image: "postgres:18", label: "Docker image postgres:18"}},
	}
}

type driver struct {
	t *testing.T
	a *app
	f *fake
}

func drive(t *testing.T, f *fake) *driver {
	t.Helper()
	d := &driver{t, newApp(t.Context(), f, "v1"), f}
	d.a.now = func() time.Time { return noon }
	d.run(d.a.look())
	return d
}

// run carries out commands and everything that follows from them.
func (d *driver) run(cmds ...tea.Cmd) {
	d.t.Helper()
	msgs, pending := make(chan tea.Msg), 0
	start := func(c tea.Cmd) {
		if c != nil {
			pending++
			go func() { msgs <- c() }()
		}
	}
	for _, c := range cmds {
		start(c)
	}
	for pending > 0 {
		select {
		case m := <-msgs:
			pending--
			switch m := m.(type) {
			case nil:
			case tea.BatchMsg:
				for _, c := range m {
					start(c)
				}
			default:
				_, c := d.a.Update(m)
				start(c)
			}
		case <-time.After(5 * time.Second):
			d.t.Fatal("a command doesn't end")
		}
	}
	d.fits()
}

// fits checks that the screen has exactly the size of the window.
func (d *driver) fits() {
	d.t.Helper()
	w, h := d.a.width, d.a.height
	for _, size := range [][2]int{{80, 24}, {60, 16}, {132, 50}} {
		d.a.width, d.a.height = size[0], size[1]
		lines := strings.Split(d.a.render(), "\n")
		if len(lines) != size[1] {
			d.t.Errorf("%d lines in a window of %v:\n%s", len(lines), size, d.text())
		}
		for _, l := range lines {
			if ansi.StringWidth(l) > size[0] {
				d.t.Errorf("a line is too long for %v: %q", size, ansi.Strip(l))
			}
		}
	}
	d.a.width, d.a.height = w, h
}

var special = map[string]rune{"enter": tea.KeyEnter, "esc": tea.KeyEscape, "up": tea.KeyUp, "down": tea.KeyDown, "left": tea.KeyLeft, "right": tea.KeyRight, "tab": tea.KeyTab}

// press sends keys, separated by spaces.
func (d *driver) press(keys string) *driver {
	d.t.Helper()
	for _, k := range strings.Fields(keys) {
		m := tea.KeyPressMsg{}
		if c, ok := special[k]; ok {
			m.Code = c
		} else if r, ok := strings.CutPrefix(k, "ctrl+"); ok {
			m.Code, m.Mod = rune(r[0]), tea.ModCtrl
		} else {
			m.Code, m.Text = rune(k[0]), k
		}
		_, c := d.a.Update(m)
		d.run(c)
	}
	return d
}

func (d *driver) paste(s string) *driver {
	d.t.Helper()
	_, c := d.a.Update(tea.PasteMsg{Content: s})
	d.run(c)
	return d
}

func (d *driver) text() string { return ansi.Strip(d.a.render()) }

func (d *driver) see(want ...string) *driver {
	d.t.Helper()
	got := d.text()
	for _, w := range want {
		if !strings.Contains(got, w) {
			d.t.Errorf("%q is missing:\n%s", w, got)
		}
	}
	return d
}

func (d *driver) dont(unwanted ...string) *driver {
	d.t.Helper()
	for _, w := range unwanted {
		if strings.Contains(d.text(), w) {
			d.t.Errorf("%q should not be there:\n%s", w, d.text())
		}
	}
	return d
}

func (d *driver) did(want ...string) {
	d.t.Helper()
	if !reflect.DeepEqual(d.f.did, want) {
		d.t.Errorf("did %q, want %q", d.f.did, want)
	}
	d.f.did = nil
}

func TestStatus(t *testing.T) {
	f := newFake()
	d := drive(t, f)
	d.see("● ALL GOOD", "last recoverable point 9 min ago", "next backup 12:30", "production", "18.6", "Docker", "1.2 GB in 4 backups")
	f.over.timer = timerOff
	d.run(d.a.look())
	d.see("SCHEDULE IS OFF").dont("12:30")
	f.over.timer = timerOn
	f.over.servers[1].Healthy, f.over.servers[1].Problems = false, []string{"full backup failed 2 time(s): disk \x1b[2Jfull"}
	d.run(d.a.look())
	d.see("NEEDS ATTENTION", "▲ problem")
	d.press("down").see("disk full")
}

// This machine remembers a backup that someone has deleted from storage.
func TestMissingInStorage(t *testing.T) {
	f := newFake()
	f.all.usable = f.all.usable[1:]
	drive(t, f).see("NEEDS ATTENTION", "the last full backup (21 Dec 03:10) is missing or incomplete in storage")
	f = newFake()
	f.listErr = errors.New("no route to host")
	drive(t, f).see("NEEDS ATTENTION", "no route to host")
}

func TestBrokenConfiguration(t *testing.T) {
	f := newFake()
	f.over = overview{host: "db1", path: "/etc/pgstash/config.toml", err: errors.New("unknown setting \"x\"")}
	d := drive(t, f)
	d.see("unknown setting", "/etc/pgstash/config.toml")
	d.press("enter").see("unknown setting") // the setup would replace the file
	d.press("r").see("Account ID")
}

func TestBackupNow(t *testing.T) {
	f := newFake()
	d := drive(t, f)
	d.press("b enter")
	d.did("ask production frequent")
	d.see("Requested")
	d.press("b down enter").see("real load", "The last one took 2 min 00 s")
	d.press("n").did()
	d.press("enter y").did("ask production full")
	f.over.servers[0].Running = map[string]time.Time{repo.ClassFull: noon}
	d.run(d.a.look())
	d.press("b down enter").see("is running").did()
	f.over.servers[0].Running, f.over.servers[0].Last = nil, nil
	d.run(d.a.look())
	d.press("up enter").see("no full backup yet").did()
}

func TestFirstBackup(t *testing.T) {
	f := newFake()
	f.over.servers = f.over.servers[:1]
	s := &f.over.servers[0]
	s.Last, s.Healthy, s.Problems = nil, false, []string{"there is no backup yet"}
	d := drive(t, f)
	d.see("NEEDS ATTENTION", "there is no backup yet")
	s.Running = map[string]time.Time{repo.ClassFull: noon.Add(-time.Minute)}
	d.run(d.a.look())
	d.see("TAKING THE FIRST BACKUP", "gentle checkpoint").dont("no backup yet")
	s.Problems = append(s.Problems, "disk full")
	d.run(d.a.look())
	d.see("NEEDS ATTENTION", "disk full")
}

func TestWithdraw(t *testing.T) {
	f := newFake()
	f.over.servers[0].Asked, f.over.servers[0].Request = repo.ClassFull, "r1"
	d := drive(t, f)
	d.see("◌ requested").press("w").did("withdraw production r1")
}

func TestBackups(t *testing.T) {
	f := newFake()
	f.all.bad = []repo.BadBackup{{Key: "full/x", Err: errors.New("a part is missing")}}
	d := drive(t, f)
	d.press("l").see("Today", "12:01", "frequent", "300.0 MB", "needs 2 others", "03:11", "Monday 21 December 2026", "a part is missing")
	d.press("enter").see("Restores to     23 Dec 2026 12:01:00", "Download: 900.0 MB", "21 Dec 03:11")
	d.press("esc tab tab").see("[pg_dump]", "02:10").dont("frequent")
}

func TestRestore(t *testing.T) {
	f := newFake()
	d := drive(t, f)
	d.press("r").see("pick a point in time")
	d.press("down enter").see("To 23 Dec 2026 03:11:00", "/var/lib/pgstash-restored/production-20261223-0311", "Docker image postgres:18")
	d.press("up up enter down down down down").see("[ Continue ]").press("enter").see("the private key is needed")
	d.paste("key.txt").press("tab").see("use the full path")
	d.press("up ctrl+u")
	const secret = "AGE-SECRET-KEY-1QQQQQQQQQQQQ"
	d.paste(secret).dont("QQQQ")
	f.keyErr = errors.New("does not open")
	d.press("tab").see("does not open")
	f.keyErr = nil
	d.press("tab tab tab").see("[ Continue ]")
	f.space = 1 << 30
	d.press("enter").see("this disk has only 1.0 GB")
	f.space = 100 << 30
	d.press("tab tab tab enter").see("Private key:  as pasted", "2 parts", "This machine also runs a live server").dont("QQQQ")
	f.job_ = job.Info{Spec: job.Spec{Title: "Restore production", Created: noon.Add(-time.Minute)}, State: job.Running}
	f.log = []job.Line{{Text: "downloading", Attrs: map[string]any{"part": "1 of 2"}, Time: noon}, {Text: "downloaded", Attrs: map[string]any{"bytes": 5.0, "total": 10.0, "so_far": "5 B", "of": "10 B"}}}
	d.press("n").see("[ Continue ]")
	if d.a.top().(*restoreScreen).busy {
		t.Error("it started without a yes")
	}
}

func TestRestoreStarts(t *testing.T) {
	f := newFake()
	d := drive(t, f)
	d.press("r enter")
	d.paste("/root/key.txt")
	s := d.a.top().(*restoreScreen)
	s.form.get("dir").text.SetValue(t.TempDir() + "/sub/new")
	s.form.get("try").at = 1
	f.job_ = job.Info{Spec: job.Spec{Title: "Restore production", Created: noon.Add(-time.Minute)}, State: job.Running}
	f.log = []job.Line{{Text: "downloading", Attrs: map[string]any{"part": "1 of 3"}, Time: noon}, {Text: "downloaded", Attrs: map[string]any{"bytes": 5.0, "total": 10.0, "so_far": "5 B", "of": "10 B"}}}
	d.press("tab tab tab tab enter y")
	if f.plan.key != "/root/key.txt" || !f.plan.noStart || f.plan.program.image != "postgres:18" || f.plan.m.Class != repo.ClassFrequent || !strings.HasSuffix(f.plan.dir, "/sub/new") {
		t.Errorf("got %+v", f.plan)
	}
	d.see("◌ running", "1 of 3", "5 B of 10 B downloaded", "███████████████░")
	d.press("c").see("Stop this job?").press("y").did("cancel")
	f.job_.State, f.job_.Error, f.job_.Ended = job.Failed, "first\nsecond", noon
	d.run(func() tea.Msg { return tickMsgForTest(d) })
	d.see("▲ failed", "first", "second").dont("downloaded")
	d.press("esc").see("ALL GOOD")
}

// tickMsgForTest refreshes the visible screen without starting the clock.
func tickMsgForTest(d *driver) tea.Msg { return answer{d.a.top(), tickMsg{}} }

func TestSettings(t *testing.T) {
	f := newFake()
	d := drive(t, f)
	d.press("s").see("‹ 30 minutes ›", "scheduled backups are on")
	d.press("left ctrl+s").see("Every", "30m → 15m").press("y")
	d.did("set production.every=15m")
	d.see("Saved")
	d.press("right esc").see("not saved", "15m → 30m").press("n esc y").see("ALL GOOD")
	d.press("s ctrl+o").see("Switch off").press("y").did("schedule false")
	s := d.a.top().(*settingsScreen)
	s.form.get("keep_full").text.SetValue("0")
	d.press("ctrl+s").see("a number from 1 to 3650").did()
	s.form.get("keep_full").text.SetValue("60")
	d.a.height = 40
	d.press("ctrl+s").see("Keep full        40 → 60", "full/", "60 days")
	d.press("y").did("set production.keep_full=60")
	d.press("ctrl+t").see("● storage", "line one", "line two").did("check locks=false notify=false")
	d.press("l y").did("check locks=true notify=false")
}

func TestAlerts(t *testing.T) {
	f := newFake()
	d := drive(t, f)
	d.press("s ctrl+n tab").paste("12:token").dont("12:token").press("tab").paste("-100").press("tab enter")
	d.did("set notify.telegram_token_file=/etc/pgstash/telegram-token", "set notify.telegram_chat_id=-100", "test alert")
	if f.secrets["telegram-token"] != "12:token" {
		t.Error(f.secrets)
	}
	d.see("a test message was sent")
}

const account = "0123456789abcdef0123456789abcdef"

func (d *driver) typeStorage() {
	d.t.Helper()
	d.press("tab").paste(account).press("tab").paste("backups").press("tab").paste("id").press("tab").paste("s3cret").dont("s3cret").press("tab tab enter")
}

func TestRestoreOnEmptyMachine(t *testing.T) {
	f := newFake()
	f.over = overview{host: "new", missing: true, timer: timerOff}
	d := drive(t, f)
	d.see("Welcome", "Restore a backup")
	d.press("r").typeStorage()
	d.did("servers in https://" + account + ".r2.cloudflarestorage.com with s3cret")
	d.see("Whose backup", "production")
	d.press("enter").see("pick a point in time", "12:01").press("enter").see("To 23 Dec 2026 12:01:00")
}

func TestSetup(t *testing.T) {
	key := func() *age.X25519Identity { k, _ := age.GenerateX25519Identity(); return k }
	f := newFake()
	f.over = overview{host: "new", missing: true, timer: timerOff}
	f.found = []pgsetup.Server{{Container: "My_App.db", Image: "postgres:18", Superuser: "postgres", Port: 5432}}
	f.info = &pgsetup.Info{Version: "18.6", VersionNum: 180006, WALLevel: "replica", Bytes: 1 << 40, Roles: []string{"pgstash"}}
	f.applyErr = []error{errors.New("no pg_hba.conf entry")}
	d := drive(t, f)
	d.press("enter").see("Docker container My_App.db").press("enter").see("1024.0 GB of data", "checksums are off", "only 100.0 GB is free", "my_app-db")
	d.press("tab left tab tab right tab enter").see("Where should the backups go?")
	d.typeStorage()
	d.did("try https://" + account + ".r2.cloudflarestorage.com")
	one, two := key(), key()
	d.see("Who can open the backups?").press("tab").paste(one.String()).press("tab").see("a private key was given").dont(one.String())
	d.press("up ctrl+u").paste(one.Recipient().String()).press("tab").paste(two.Recipient().String()).press("tab enter")
	d.see("create role pgstash_2 login replication password '(random)';", "grant pg_read_all_data", "alter system set summarize_wal = on;", "changes every 15m")
	d.did() // nothing before this page
	d.press("enter").see("no pg_hba.conf entry", "host  all          pgstash_2  127.0.0.1/32")
	d.press("enter").see("Everything is set up.", "Cloudflare dashboard", "Now take the first full", "prefix full/", "40 days", "3 days")
	d.did("apply", "apply")
	p := f.setup
	if len(p.password) < 20 || p.role != "pgstash_2" || p.entry().Name != "my_app-db" || p.entry().Every != "15m" || p.entry().Dump != "daily" ||
		!reflect.DeepEqual(p.cfg.Encryption.PublicKeys, []string{one.Recipient().String(), two.Recipient().String()}) || !p.fresh {
		t.Errorf("got %+v", p)
	}
}

func TestNewKeysMustBeSaved(t *testing.T) {
	f := newFake()
	f.over = overview{host: "new", missing: true, timer: timerOff}
	f.found = []pgsetup.Server{{Container: "db", Image: "postgres:18", Superuser: "postgres", Port: 5432}}
	f.info = &pgsetup.Info{Version: "18.6", VersionNum: 180006, WALLevel: "replica", Checksums: true, Summaries: true}
	d := drive(t, f)
	d.press("enter enter tab tab tab tab enter").typeStorage()
	d.press("right tab enter").see("Private key 1 of 2", "AGE-SECRET-KEY-1")
	s := d.a.top().(*setupScreen)
	first, second := s.made[0].String(), s.made[1].String()
	d.paste(first[:len(first)-1]).press("tab enter").see("this is not the key above", "1 of 2")
	d.press("ctrl+u").paste(first).press("tab enter").see("Private key 2 of 2").dont(first)
	d.paste(first).press("tab enter").see("this is not the key above")
	d.press("ctrl+u").paste(second).press("tab enter").see("This is what will happen").dont("AGE-SECRET")
	if s.made != nil || s.back != nil {
		t.Error("the private keys are still in memory")
	}
	if len(s.plan.cfg.Encryption.PublicKeys) != 2 {
		t.Error("public keys are missing")
	}
}

func TestAddServer(t *testing.T) {
	f := newFake()
	f.found = []pgsetup.Server{{SocketDir: "/var/run/postgresql", Port: 5433, Superuser: "postgres"}}
	d := drive(t, f)
	d.press("s ctrl+a enter").see("permission denied", "create role pgstash login")
	s := d.a.top().(*setupScreen)
	s.account.get("name").text.SetValue("production")
	d.press("tab").see("this name is taken")
	s.account.get("name").text.SetValue("third")
	s.account.get("pass").text.SetValue("pw")
	d.press("tab tab tab tab tab enter").see("This is what will happen").dont("In PostgreSQL")
	d.press("enter")
	if p := f.setup; p.fresh || len(p.cfg.Servers) != 3 || p.entry().Port != 5433 || p.password != "pw" || len(f.over.cfg.Servers) != 2 {
		t.Errorf("got %+v", p)
	}
}

func TestNoPrograms(t *testing.T) {
	f := newFake()
	f.programs_ = nil
	drive(t, f).press("r enter").see("neither Docker nor the programs of PostgreSQL 18")
}

func TestPastedKeyFile(t *testing.T) {
	id, _ := age.GenerateX25519Identity()
	d := drive(t, newFake()).press("r enter")
	d.paste("# created: 2026-12-23T00:00:00Z\n# public key: "+id.Recipient().String()+"\n"+id.String()+"\n").dont("AGE-SECRET-KEY-1", "created:")
	if got := d.a.top().(*restoreScreen).form.value("key"); got != id.String() {
		t.Errorf("got %q", got)
	}
}

// Every part of a chain needs a key that opens it.
func TestKeyFitsWholeChain(t *testing.T) {
	old, _ := age.GenerateX25519Identity()
	id, _ := age.GenerateX25519Identity()
	f := manifest(repo.ClassFull, noon)
	d := manifest(repo.ClassDaily, noon, f)
	f.Encryption.Recipients, d.Encryption.Recipients = []string{old.Recipient().String()}, []string{id.Recipient().String()}
	l := &local{}
	if l.keyFits(id.String(), []*repo.Manifest{f, d}) == nil || l.keyFits(id.String(), []*repo.Manifest{d}) != nil || l.keyFits(id.String()+" "+old.String(), []*repo.Manifest{f, d}) != nil {
		t.Error("wrong answer")
	}
}

// Other lines of a result must not push its beginning off the screen.
func TestResultStartsAtTheTop(t *testing.T) {
	f := newFake()
	f.job_ = job.Info{ID: "x", Spec: job.Spec{Title: "Restore", Created: noon}, State: job.Done, Ended: noon}
	for range 20 {
		f.log = append(f.log, job.Line{Text: "verifying", Attrs: map[string]any{}})
	}
	f.log = append(f.log, job.Line{Text: "Read 5 rows without errors."})
	for range 40 {
		f.log = append(f.log, job.Line{Text: "WARNING"})
	}
	f.over.jobs = []job.Info{f.job_}
	d := drive(t, f)
	d.a.width, d.a.height = 80, 24
	d.run(d.a.push(&jobScreen{id: "x"}))
	d.see("without errors", "WARNING")
}

func TestOnlyKeys(t *testing.T) {
	if got := onlyKeys("# x\nAGE-SECRET-KEY-PQ-1ABC\n# y\nAGE-SECRET-KEY-1DEF\n"); got != "AGE-SECRET-KEY-PQ-1ABC\nAGE-SECRET-KEY-1DEF" {
		t.Errorf("got %q", got)
	}
}

func TestSecretsAreNotReplaced(t *testing.T) {
	l := &local{path: t.TempDir() + "/config.toml"}
	a, err1 := l.newSecret("pgpass-x", "1")
	b, err2 := l.newSecret("pgpass-x", "2")
	if err1 != nil || err2 != nil || a == b {
		t.Fatal(a, b, err1, err2)
	}
	if got, _ := os.ReadFile(a); string(got) != "1\n" {
		t.Errorf("got %q", got)
	}
}

func TestProgramsFitTheBackup(t *testing.T) {
	native, docker := []program{{binDir: "/x"}}, []program{{image: "postgres:18"}, {image: "other"}}
	if got := inOrder(native, docker, true); got[0].image != "postgres:18" || len(got) != 3 {
		t.Errorf("got %v", got)
	}
	if got := inOrder(native, docker, false); got[0].binDir != "/x" || len(got) != 3 {
		t.Errorf("got %v", got)
	}
}

func TestClean(t *testing.T) {
	if got := clean("a\x1b]0;evil\x07b\x1b[31mc\u202ed\ne\x00"); got != "abcd e" {
		t.Errorf("got %q", got)
	}
}

func TestSmallWindow(t *testing.T) {
	d := drive(t, newFake())
	d.a.width, d.a.height = 30, 5
	d.see("larger window")
}
