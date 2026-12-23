// Package job runs a pgstash command that has to go on when the terminal it was
// started from is gone.
//
// A job is a directory with everything about it. The process that works on it
// holds a lock while it lives, so anyone can see at any time how it is doing.
package job

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/ankasoft/pgstash/internal/fsutil"
	"github.com/ankasoft/pgstash/internal/repo"
	"github.com/ankasoft/pgstash/internal/systemd"
)

// Spec says what to do.
type Spec struct {
	Title   string            `json:"title"`
	Args    []string          `json:"args"` // of pgstash. Never put secrets here
	Env     map[string]string `json:"env"`
	Created time.Time         `json:"created"`
	// Gentle jobs give way to everything else on this machine.
	Gentle bool `json:"gentle"`
}

// States of a job.
const (
	Starting  = "starting"
	Running   = "running"
	Done      = "done"
	Failed    = "failed"
	Cancelled = "cancelled"
	Died      = "died" // it was killed, or the machine was restarted
)

// Info is a job and how it is doing.
type Info struct {
	Spec
	ID    string
	State string
	Ended time.Time
	Error string
}

// Active reports whether the job may still do something.
func (i Info) Active() bool { return i.State == Starting || i.State == Running }

type result struct {
	State string    `json:"state"`
	Error string    `json:"error,omitempty"`
	Ended time.Time `json:"ended"`
}

const (
	specFile   = "spec.json"
	resultFile = "result.json"
	logFile    = "log"
	lockFile   = "lock"
	cancelFile = "cancel"
	secretsDir = "secrets"

	startLimit = 30 * time.Second
	keep       = 7 * 24 * time.Hour
)

// Dir is where jobs are kept. It doesn't depend on the configuration, because
// a restore may have to work without one.
var Dir = defaultDir()

func defaultDir() string {
	if os.Geteuid() == 0 {
		return "/var/lib/pgstash/.jobs" // no server can have this name
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local/state/pgstash/jobs")
}

// passed on to the job, which may be started by systemd.
var environment = []string{"PATH", "HOME", "LANG", "DOCKER_HOST", "DOCKER_CONFIG", "DOCKER_CONTEXT"}

// Start starts a job. files may return files that exist only while it runs, and
// arguments that name them. It is told their directory.
func Start(ctx context.Context, s Spec, files func(dir string) (args []string, content map[string][]byte)) (id string, err error) {
	Clean()
	id = repo.NewID(time.Now())
	dir := filepath.Join(Dir, id)
	if err := os.MkdirAll(filepath.Join(dir, secretsDir), 0o700); err != nil {
		return "", err
	}
	defer func() {
		if err != nil {
			os.RemoveAll(dir)
		}
	}()
	if files != nil {
		more, content := files(filepath.Join(dir, secretsDir))
		for name, b := range content {
			if err := os.WriteFile(filepath.Join(dir, secretsDir, name), b, 0o600); err != nil {
				return "", err
			}
		}
		s.Args = append(slices.Clone(s.Args), more...)
	}
	s.Created, s.Env = time.Now(), map[string]string{}
	for _, k := range environment {
		if v, ok := os.LookupEnv(k); ok {
			s.Env[k] = v
		}
	}
	b, err := json.Marshal(s)
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(dir, specFile), b, 0o600); err != nil {
		return "", err
	}
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	return id, launch(ctx, exe, id, dir, s.Gentle)
}

// launch starts a process that survives the end of this session.
func launch(ctx context.Context, exe, id, dir string, gentle bool) error {
	if os.Geteuid() == 0 && systemd.Available() {
		return systemd.Launch(ctx, "pgstash-job-"+strings.ToLower(id), gentle, exe, "job", dir)
	}
	cmd := exec.Command(exe, "job", dir)
	cmd.Dir = "/"
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	go cmd.Wait()
	return nil
}

// Main works on a job. run is what pgstash does with command line arguments.
func Main(ctx context.Context, dir string, run func(context.Context, []string) error) error {
	if filepath.Dir(dir) != Dir || !repo.ValidID(filepath.Base(dir)) {
		return errors.New("this command is only for pgstash itself")
	}
	lock, err := os.OpenFile(filepath.Join(dir, lockFile), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := fsutil.Lock(lock); err != nil {
		return err
	}
	if _, err := os.Lstat(filepath.Join(dir, resultFile)); err == nil {
		return errors.New("this job is over")
	}
	s, err := readSpec(dir)
	if err != nil {
		return err
	}
	defer os.RemoveAll(filepath.Join(dir, secretsDir))
	log, err := os.OpenFile(filepath.Join(dir, logFile), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer log.Close()
	for k, v := range s.Env {
		os.Setenv(k, v)
	}
	os.Setenv(EnvLog, "json")
	os.Stdout, os.Stderr = log, log
	if s.Gentle {
		syscall.Setpriority(syscall.PRIO_PROCESS, 0, 10)
	}

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	go func() {
		for ctx.Err() == nil {
			if _, err := os.Lstat(filepath.Join(dir, cancelFile)); err == nil {
				cancel(errCancelled)
			}
			time.Sleep(500 * time.Millisecond)
		}
	}()
	r := result{State: Done}
	if err := run(ctx, s.Args); err != nil {
		r.State, r.Error = Failed, err.Error()
		if errors.Is(context.Cause(ctx), errCancelled) {
			r.State = Cancelled
		} else if ctx.Err() != nil {
			r.State = Died
		}
	}
	r.Ended = time.Now()
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	f := filepath.Join(dir, resultFile)
	if err := os.WriteFile(f+".tmp", b, 0o600); err != nil {
		return err
	}
	return os.Rename(f+".tmp", f)
}

var errCancelled = errors.New("cancelled")

// EnvLog makes pgstash write its log as JSON.
const EnvLog = "PGSTASH_LOG"

func readSpec(dir string) (s Spec, err error) {
	b, err := os.ReadFile(filepath.Join(dir, specFile))
	if err != nil {
		return s, err
	}
	return s, json.Unmarshal(b, &s)
}

// List returns all jobs, the newest first.
func List() []Info {
	es, _ := os.ReadDir(Dir)
	var out []Info
	for _, e := range es {
		if i, err := Get(e.Name()); err == nil {
			out = append(out, i)
		}
	}
	slices.SortFunc(out, func(a, b Info) int { return b.Created.Compare(a.Created) })
	return out
}

// Get returns one job.
func Get(id string) (Info, error) {
	if !repo.ValidID(id) {
		return Info{}, fmt.Errorf("invalid job %q", id)
	}
	dir := filepath.Join(Dir, id)
	s, err := readSpec(dir)
	if err != nil {
		return Info{}, err
	}
	i := Info{Spec: s, ID: id}
	limit := startLimit
	if _, err := os.Lstat(filepath.Join(dir, lockFile)); err == nil {
		limit = 2 * time.Second // it did start
	}
	// The lock first: the result is written while it is held.
	locked := held(filepath.Join(dir, lockFile))
	var r result
	b, err := os.ReadFile(filepath.Join(dir, resultFile))
	switch {
	case err == nil && json.Unmarshal(b, &r) == nil:
		i.State, i.Error, i.Ended = r.State, r.Error, r.Ended
	case locked:
		i.State = Running
	case time.Since(s.Created) < limit:
		i.State = Starting
	default:
		i.State = Died
	}
	return i, nil
}

func held(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	return errors.Is(fsutil.LockShared(f), fsutil.ErrLocked)
}

// Cancel asks a job to stop. It does so within a second or a few.
func Cancel(id string) error {
	if !repo.ValidID(id) {
		return fmt.Errorf("invalid job %q", id)
	}
	return os.WriteFile(filepath.Join(Dir, id, cancelFile), nil, 0o600)
}

// Line is one line of a job's log.
type Line struct {
	Time  time.Time
	Level slog.Level
	Text  string
	Attrs map[string]any // nil for plain output
}

// Log returns the last part of what a job wrote.
func Log(id string) ([]Line, error) {
	if !repo.ValidID(id) {
		return nil, fmt.Errorf("invalid job %q", id)
	}
	f, err := os.Open(filepath.Join(Dir, id, logFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	const most = 256 << 10
	cut := false
	if fi, err := f.Stat(); err == nil && fi.Size() > most {
		f.Seek(-most, io.SeekEnd)
		cut = true
	}
	var out []Line
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, most+1)
	for sc.Scan() {
		if cut { // most likely not a whole line
			cut = false
			continue
		}
		out = append(out, parseLine(sc.Text()))
	}
	return out, sc.Err()
}

func parseLine(s string) Line {
	var a map[string]any
	if !strings.HasPrefix(s, "{") || json.Unmarshal([]byte(s), &a) != nil {
		return Line{Text: s}
	}
	l := Line{Attrs: a}
	l.Text, _ = a["msg"].(string)
	if t, ok := a["time"].(string); ok {
		l.Time, _ = time.Parse(time.RFC3339Nano, t)
	}
	if v, ok := a["level"].(string); ok {
		l.Level.UnmarshalText([]byte(v))
	}
	for _, k := range []string{"msg", "time", "level"} {
		delete(a, k)
	}
	return l
}

// Clean removes old jobs, and secrets that a killed one left behind.
func Clean() {
	for _, i := range List() {
		if i.Active() {
			continue
		}
		dir := filepath.Join(Dir, i.ID)
		os.RemoveAll(filepath.Join(dir, secretsDir))
		if time.Since(i.Created) > keep {
			os.RemoveAll(dir)
		}
	}
}
