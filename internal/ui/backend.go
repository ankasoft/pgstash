package ui

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"filippo.io/age"
	"github.com/BurntSushi/toml"

	"github.com/ankasoft/pgstash/internal/backup"
	"github.com/ankasoft/pgstash/internal/check"
	"github.com/ankasoft/pgstash/internal/config"
	"github.com/ankasoft/pgstash/internal/crypt"
	"github.com/ankasoft/pgstash/internal/fsutil"
	"github.com/ankasoft/pgstash/internal/job"
	"github.com/ankasoft/pgstash/internal/repo"
	"github.com/ankasoft/pgstash/internal/retain"
	"github.com/ankasoft/pgstash/internal/runner"
	"github.com/ankasoft/pgstash/internal/state"
	"github.com/ankasoft/pgstash/internal/systemd"
)

// backend is everything the screens need from the rest of pgstash. Tests replace
// it.
type backend interface {
	// overview reads only local files, so it can be called all the time.
	overview() overview

	servers(ctx context.Context, c *config.Config) ([]string, error)
	list(ctx context.Context, c *config.Config, server string) (*listing, error)

	ask(ctx context.Context, server, class string) error
	withdraw(server string)

	programs(ctx context.Context, m *repo.Manifest) []program
	keyFits(key string, chain []*repo.Manifest) error
	free(dir string) (int64, error)
	startRestore(ctx context.Context, c *config.Config, p restorePlan) (id string, err error)
	job(id string) (job.Info, []job.Line, error)
	cancel(id string) error

	check(ctx context.Context, o check.Options, report func(check.Result)) error
	testAlert(ctx context.Context) error
	edit(changes []config.Change) error
	saveSecret(name, value string) (path string, err error)
	schedule(ctx context.Context, on bool) error

	setup
}

// Switches of the timer.
const (
	timerOn      = "on"
	timerOff     = "off"
	timerUnknown = "unknown" // no systemd: something else may start pgstash
)

type overview struct {
	host, path string
	cfg        *config.Config
	// missing is true if there is no configuration, or nobody has filled it in.
	missing bool
	err     error
	timer   string
	servers []serverInfo
	jobs    []job.Info
}

type serverInfo struct {
	name, where string
	checkpoint  string
	runner.Report
}

// lastPoint returns the moment the newest physical backup restores to.
func (s serverInfo) lastPoint() (t time.Time) {
	for class, b := range s.Last {
		if class != repo.ClassDump && b.EndedAt.After(t) {
			t = b.EndedAt
		}
	}
	return t
}

// listing is what storage holds for one server.
type listing struct {
	at     time.Time
	usable []*repo.Manifest // oldest first
	bad    []repo.BadBackup
	scan   *repo.Scan
}

func (l *listing) bytes() (n int64) {
	for _, m := range l.usable {
		n += m.StoredBytes()
	}
	return n
}

// program is a way to run the PostgreSQL programs.
type program struct {
	image, binDir string
	label         string
}

type restorePlan struct {
	m       *repo.Manifest
	key     string // a file, or the private key itself
	dir     string
	program program
	noStart bool
}

// local is the real backend.
type local struct {
	path, version string

	mu      sync.Mutex
	timer   string
	checked time.Time
}

const quick = 5 // attempts per request while someone is waiting

func (l *local) load() (*config.Config, error) {
	c, err := config.Load(l.path)
	if err != nil {
		return nil, err
	}
	if c.Storage.MaxAttempts == 0 {
		c.Storage.MaxAttempts = quick
	}
	return c, nil
}

func (l *local) timerState() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !systemd.Available() {
		return timerUnknown
	}
	if time.Since(l.checked) > 30*time.Second { // it starts a process
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		l.timer, l.checked = timerOff, time.Now()
		if l.scheduled(ctx) {
			l.timer = timerOn
		}
	}
	return l.timer
}

// scheduled reports whether the timer is on and serves our configuration.
func (l *local) scheduled(ctx context.Context) bool {
	path, err := filepath.Abs(l.path)
	return err == nil && systemd.Available() && systemd.Config() == path && systemd.Active(ctx)
}

func (l *local) overview() overview {
	host, _ := os.Hostname()
	o := overview{host: host, path: l.path, timer: l.timerState(), jobs: job.List()}
	o.cfg, o.err = l.load()
	if errors.Is(o.err, os.ErrNotExist) || o.cfg != nil && config.Unfinished(o.cfg) {
		o.missing, o.err, o.cfg = true, nil, nil
	}
	if errors.Is(o.err, os.ErrPermission) {
		o.err = fmt.Errorf("%w. Run pgstash with sudo", o.err)
	}
	if o.cfg == nil {
		return o
	}
	for i := range o.cfg.Servers {
		s := &o.cfg.Servers[i]
		dir := backup.Dir(o.cfg, s)
		if f, err := os.Open(dir); err == nil {
			f.Close()
		} else if errors.Is(err, os.ErrPermission) {
			o.err = fmt.Errorf("%w. Run pgstash with sudo", err)
			return o
		}
		where := "native"
		if s.DockerContainer != "" {
			where = "Docker"
		}
		o.servers = append(o.servers, serverInfo{name: s.Name, where: where, checkpoint: s.Checkpoint, Report: runner.Status(o.cfg, s, time.Now())})
	}
	return o
}

func (l *local) servers(ctx context.Context, c *config.Config) ([]string, error) {
	r, err := c.Repo()
	if err != nil {
		return nil, err
	}
	return r.Servers(ctx)
}

func (l *local) list(ctx context.Context, c *config.Config, server string) (*listing, error) {
	r, err := c.Repo()
	if err != nil {
		return nil, err
	}
	if s, err := c.Server(server); err == nil {
		if fi, err := os.Stat(backup.Dir(c, s)); err == nil && fi.IsDir() {
			r.CacheDir = c.SpoolDir // manifests never change
		}
	}
	at := time.Now()
	s, err := r.Scan(ctx, server)
	if err != nil {
		return nil, err
	}
	return &listing{at: at, usable: s.Usable, bad: s.Bad, scan: s}, nil
}

func (l *local) ask(ctx context.Context, server, class string) error {
	c, err := l.load()
	if err != nil {
		return err
	}
	s, err := c.Server(server)
	if err != nil {
		return err
	}
	dir := backup.Dir(c, s)
	id, err := state.Ask(dir, class, time.Now())
	if err != nil {
		return err
	}
	// If the timer is on, its pgstash must do it: during the hours a full backup
	// uploads, only that one can go on with the scheduled ones.
	if l.scheduled(ctx) {
		err = systemd.StartNow(ctx)
	} else {
		_, err = job.Start(ctx, job.Spec{Title: "Back up " + server, Args: []string{"run", "--requested", id, "--config", l.path}, Gentle: true}, nil)
	}
	if err != nil {
		state.Answered(dir, id)
	}
	return err
}

func (l *local) withdraw(server string) {
	if c, err := l.load(); err == nil {
		if s, err := c.Server(server); err == nil {
			dir := backup.Dir(c, s)
			_, id := state.Asked(dir, time.Now())
			state.Answered(dir, id)
		}
	}
}

// binDirs are where packages put the programs. %d is the major version.
var binDirs = []string{"/usr/lib/postgresql/%d/bin", "/usr/pgsql-%d/bin", "/opt/homebrew/opt/postgresql@%d/bin", "/usr/local/opt/postgresql@%d/bin"}

func (l *local) programs(ctx context.Context, m *repo.Manifest) []program {
	var out []program
	major := m.Postgres.Major()
	for _, d := range binDirs {
		d = fmt.Sprintf(d, major)
		if _, err := os.Stat(filepath.Join(d, "pg_restore")); err == nil {
			out = append(out, program{binDir: d, label: "installed on this machine, in " + d})
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if exec.CommandContext(ctx, "docker", "version", "--format", "{{.Server.Version}}").Run() != nil {
		return out
	}
	images := []string{fmt.Sprintf("postgres:%d", major)}
	if i := m.Postgres.Image; i != "" && i != images[0] {
		images = append([]string{i}, images...)
	}
	var docker []program
	for _, i := range images {
		p := program{image: i, label: "Docker image " + i}
		if exec.CommandContext(ctx, "docker", "image", "inspect", i).Run() != nil {
			p.label += " (will be downloaded)"
		}
		docker = append(docker, p)
	}
	return inOrder(out, docker, m.Postgres.Image != "")
}

// inOrder puts the kind of programs first that the backup was taken from. With
// another C library, text can sort in another way, and indexes on it are wrong.
func inOrder(native, docker []program, fromDocker bool) []program {
	if fromDocker {
		return append(docker, native...)
	}
	return append(native, docker...)
}

const keyPrefix = "AGE-SECRET-KEY-"

var keyRE = regexp.MustCompile(`(?i)AGE-SECRET-KEY-(PQ-)?1[0-9A-Z]+`)

// onlyKeys drops the comments around the private keys in a pasted key file.
func onlyKeys(s string) string {
	if ks := keyRE.FindAllString(s, -1); len(ks) > 0 {
		return strings.Join(ks, "\n")
	}
	return s
}

func isKey(s string) bool { return strings.HasPrefix(strings.ToUpper(strings.TrimSpace(s)), keyPrefix) }

// keyFits checks a private key without downloading anything.
func (l *local) keyFits(key string, chain []*repo.Manifest) error {
	var ids []age.Identity
	var err error
	if isKey(key) {
		if ids, err = age.ParseIdentities(strings.NewReader(onlyKeys(key))); err != nil {
			return errors.New("this is not a complete private key")
		}
	} else if ids, err = crypt.LoadIdentities(key); err != nil {
		return err
	}
	for _, m := range chain {
		if !slices.ContainsFunc(ids, func(id age.Identity) bool {
			x, ok := id.(*age.X25519Identity)
			return !ok || slices.Contains(m.Encryption.Recipients, x.Recipient().String()) // we can't tell in advance for other kinds
		}) {
			return fmt.Errorf("this key does not open the backup from %s. It was encrypted for %s", pointOf(m).Local().Format("2006-01-02 15:04"), strings.Join(m.Encryption.Recipients, " and "))
		}
	}
	return nil
}

func (l *local) free(dir string) (int64, error) { return fsutil.Free(dir) }

func (l *local) startRestore(ctx context.Context, c *config.Config, p restorePlan) (string, error) {
	// The job gets its own copy of what it needs. It works the same if the
	// storage was typed in on an empty machine.
	id, secret, err := c.Credentials()
	if err != nil {
		return "", err
	}
	st := c.Storage
	args := []string{"restore", p.m.Server, "--backup", p.m.ID, "--to", p.dir}
	if p.program.image != "" {
		args = append(args, "--docker-image", p.program.image)
	} else if p.program.binDir != "" {
		args = append(args, "--bin-dir", p.program.binDir)
	}
	live := len(c.Servers) > 0
	if live && p.program.image != "" {
		args = append(args, "--cpus", "1") // systemd's limits don't reach into Docker
	}
	if p.noStart {
		args = append(args, "--no-start")
	}
	var encodeErr error
	files := func(dir string) ([]string, map[string][]byte) {
		conf, sec, key := filepath.Join(dir, "config.toml"), filepath.Join(dir, "storage"), p.key
		content := map[string][]byte{"storage": []byte(secret)}
		if isKey(key) {
			content["key"] = []byte(onlyKeys(key) + "\n")
			key = filepath.Join(dir, "key")
		}
		st.AccessKeyID, st.SecretAccessKeyFile, st.MaxAttempts = id, sec, 0 // a long download rides out outages
		var b bytes.Buffer
		encodeErr = toml.NewEncoder(&b).Encode(map[string]any{"storage": st})
		content["config.toml"] = b.Bytes()
		return []string{"--config", conf, "--key", key}, content
	}
	at := pointOf(p.m)
	jid, err := job.Start(ctx, job.Spec{
		Title: fmt.Sprintf("Restore %s to %s", p.m.Server, at.Local().Format("2006-01-02 15:04")),
		Args:  args, Gentle: live,
	}, files)
	return jid, errors.Join(err, encodeErr)
}

func (l *local) job(id string) (job.Info, []job.Line, error) {
	i, err := job.Get(id)
	if err != nil {
		return i, nil, err
	}
	lines, err := job.Log(id)
	return i, lines, err
}

func (l *local) cancel(id string) error { return job.Cancel(id) }

func (l *local) check(ctx context.Context, o check.Options, report func(check.Result)) error {
	c, err := l.load()
	if err != nil {
		return err
	}
	check.Run(ctx, c, o, report)
	return nil
}

func (l *local) testAlert(ctx context.Context) error {
	c, err := l.load()
	if err != nil {
		return err
	}
	n, err := c.Notifier()
	if err != nil {
		return err
	}
	return check.Notify(ctx, n)
}

func (l *local) edit(changes []config.Change) error { return config.Edit(l.path, changes) }

// newSecret writes a new file next to the configuration. It never replaces one,
// which may belong to a server that works.
func (l *local) newSecret(name, value string) (string, error) {
	dir, err := filepath.Abs(filepath.Dir(l.path))
	if err != nil {
		return "", err
	}
	for n := 1; ; n++ {
		p := filepath.Join(dir, name)
		if n > 1 {
			p = fmt.Sprintf("%s-%d", p, n)
		}
		f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if errors.Is(err, os.ErrExist) && n < 1000 {
			continue
		}
		if err != nil {
			return "", err
		}
		_, err = f.WriteString(value + "\n")
		if err = errors.Join(err, f.Close()); err != nil {
			os.Remove(p)
			return "", err
		}
		return p, nil
	}
}

// saveSecret writes a file next to the configuration that only we can read.
func (l *local) saveSecret(name, value string) (string, error) {
	dir, err := filepath.Abs(filepath.Dir(l.path))
	if err != nil {
		return "", err
	}
	p := filepath.Join(dir, name)
	return p, config.WriteFile(p, []byte(value+"\n"), 0o600, nil)
}

func (l *local) schedule(ctx context.Context, on bool) error {
	l.mu.Lock()
	l.checked = time.Time{}
	l.mu.Unlock()
	if !on {
		return systemd.Remove(ctx)
	}
	exe, path, err := l.unit()
	if err != nil {
		return err
	}
	return systemd.Install(ctx, exe, path)
}

// unit returns the program and the configuration for the timer.
func (l *local) unit() (exe, path string, err error) {
	if exe, err = os.Executable(); err == nil {
		exe, err = filepath.EvalSymlinks(exe)
	}
	if err != nil {
		return "", "", err
	}
	path, err = filepath.Abs(l.path)
	return exe, path, err
}

// canSchedule returns why the timer can't be switched on.
func (l *local) canSchedule() error {
	exe, path, err := l.unit()
	if err != nil {
		return err
	}
	if _, err := systemd.Units(exe, path); err != nil {
		return err
	}
	return systemd.Conflict(path)
}

// pointOf returns the moment a backup restores to.
func pointOf(m *repo.Manifest) time.Time {
	if m.Class == repo.ClassDump {
		return m.StartedAt // each database is dumped as of the moment its turn came
	}
	return m.EndedAt
}

// expiring returns how much would be deleted with another retention policy.
func expiring(l *listing, p retain.Policy) (n int, bytes int64) {
	if l == nil {
		return 0, 0
	}
	out, _, err := retain.Plan(l.scan, p, nil)
	if err != nil {
		return 0, 0
	}
	for _, m := range out {
		bytes += m.StoredBytes()
	}
	return len(out), bytes
}
