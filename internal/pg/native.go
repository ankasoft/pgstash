package pg

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Native runs programs installed on this machine.
type Native struct {
	BinDir string // empty to search PATH
	// WorkDir is where this job's programs write. Reap stops programs that an
	// earlier run left behind there.
	WorkDir string
}

// Environ returns the environment for other programs. It leaves out pgstash's own
// variables: they can hold the storage credentials, and some programs run as
// postgres, whose processes can read each other's environment.
func Environ() []string {
	return slices.DeleteFunc(os.Environ(), func(e string) bool { return strings.HasPrefix(e, "PGSTASH_") })
}

func (n *Native) path(name string) string {
	if n.BinDir == "" {
		return name
	}
	return filepath.Join(n.BinDir, name)
}

// runTied runs a command that dies together with pgstash. The kernel ties a
// child's life to the thread that started it, so that thread must stay.
func runTied(cmd *exec.Cmd) error {
	done := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		done <- cmd.Run()
	}()
	return <-done
}

func (n *Native) Run(ctx context.Context, t Tool) error {
	var errs tail
	cmd, release, err := guarded(ctx, n.path(t.Name), t.Args...)
	if err != nil {
		return err
	}
	defer release()
	cmd.Env = append(Environ(), t.Env...)
	cmd.Env = append(cmd.Env, "LC_MESSAGES=C")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = t.Stdin, t.Stdout, &errs
	err = cmd.Run()
	return t.finish(ctx, err, errs.String())
}

// Reap normally finds nothing: the guard stops programs together with pgstash.
// It covers the case that the guard was killed as well.
func (n *Native) Reap(ctx context.Context) error {
	if n.WorkDir == "" {
		return nil
	}
	for i := 0; ; i++ {
		pids := findPrograms("pg_basebackup", n.WorkDir+string(filepath.Separator))
		if len(pids) == 0 {
			return nil
		}
		sig := syscall.SIGTERM
		if i > 20 {
			sig = syscall.SIGKILL
		}
		if i > 40 {
			return fmt.Errorf("can't stop pg_basebackup processes left by an earlier run: %v", pids)
		}
		for _, p := range pids {
			syscall.Kill(p, sig)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func (n *Native) DefaultOwner(context.Context) (Owner, error) {
	if os.Geteuid() != 0 {
		return Owner{os.Geteuid(), os.Getegid()}, nil
	}
	u, err := user.Lookup("postgres")
	if err != nil {
		return Owner{}, fmt.Errorf("PostgreSQL can't run as root, and there is no postgres account: %w", err)
	}
	uid, err1 := strconv.Atoi(u.Uid)
	gid, err2 := strconv.Atoi(u.Gid)
	if err1 != nil || err2 != nil {
		return Owner{}, fmt.Errorf("the postgres account has no numeric ID")
	}
	return Owner{uid, gid}, nil
}

type nativeInstance struct {
	n         *Native
	cmd       *exec.Cmd
	sock      string
	superuser string
	database  string
	log       *tail
	exited    chan struct{}
	err       error
}

func (n *Native) Start(ctx context.Context, o ServerOptions) (Instance, error) {
	sock, err := os.MkdirTemp("", "pgstash-") // short: socket paths are limited to about 100 bytes
	if err != nil {
		return nil, err
	}
	i := &nativeInstance{n: n, sock: sock, superuser: o.Superuser, log: &tail{}, exited: make(chan struct{})}
	i.cmd = exec.Command(n.path("postgres"), serverArgs(o, sock)...)
	i.cmd.Env = append(Environ(), "LC_MESSAGES=C")
	i.cmd.Stdout, i.cmd.Stderr = i.log, i.log
	i.cmd.Dir = o.DataDir
	i.cmd.SysProcAttr = dieWithParent(syscall.SIGINT)
	i.cmd.WaitDelay = 5 * time.Second
	if os.Geteuid() == 0 {
		i.cmd.SysProcAttr.Credential = &syscall.Credential{Uid: uint32(o.Owner.UID), Gid: uint32(o.Owner.GID)}
		if err := os.Chown(sock, o.Owner.UID, o.Owner.GID); err != nil {
			os.RemoveAll(sock)
			return nil, err
		}
	}
	go func() {
		i.err = runTied(i.cmd)
		close(i.exited)
	}()
	ping := func(ctx context.Context, db string) error { _, _, err := i.SQL(ctx, db, "select 1"); return err }
	if i.database, err = waitReady(ctx, i.exited, ping, func() *StartError { return &StartError{i.log.String(), i.cmd.ProcessState.ExitCode()} }); err != nil {
		i.Kill()
		return nil, err
	}
	return i, nil
}

func (i *nativeInstance) Database() string { return i.database }

func (i *nativeInstance) SQL(ctx context.Context, database, script string) (string, string, error) {
	var out bytes.Buffer
	var errs tail
	cmd := exec.CommandContext(ctx, i.n.path("psql"), append(slices.Clone(psqlArgs), "-h", i.sock, "-p", "5432", "-U", i.superuser, "-d", ConnInfo(database))...)
	cmd.Env = append(Environ(), "LC_MESSAGES=C", sessionOptions)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = bytes.NewBufferString(script), &out, &errs
	cmd.WaitDelay = 10 * time.Second
	err := cmd.Run()
	return out.String(), errs.String(), toolError(ctx, "psql", err, errs.String())
}

func (i *nativeInstance) Program(ctx context.Context, name, database string, args ...string) (string, error) {
	var out bytes.Buffer
	var errs tail
	cmd := exec.CommandContext(ctx, i.n.path(name), append(append([]string{"-h", i.sock, "-p", "5432", "-U", i.superuser}, args...), ConnInfo(database))...)
	cmd.Env = append(Environ(), "LC_MESSAGES=C", sessionOptions)
	cmd.Stdout, cmd.Stderr = &out, &errs
	cmd.WaitDelay = 10 * time.Second
	err := cmd.Run()
	return out.String(), toolError(ctx, name, err, errs.String())
}

func (i *nativeInstance) Stop(ctx context.Context) error {
	defer os.RemoveAll(i.sock)
	select {
	case <-i.exited:
		return fmt.Errorf("the restored server stopped by itself:\n%s", i.log)
	default:
	}
	if err := i.cmd.Process.Signal(syscall.SIGINT); err != nil {
		return err
	}
	select {
	case <-i.exited:
		return toolError(ctx, "server shutdown", i.err, i.log.String())
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (i *nativeInstance) Kill() {
	select {
	case <-i.exited:
	default:
		// Immediate shutdown: the postmaster takes its children with it.
		i.cmd.Process.Signal(syscall.SIGQUIT)
		select {
		case <-i.exited:
		case <-time.After(20 * time.Second):
			i.cmd.Process.Kill()
			<-i.exited
		}
	}
	os.RemoveAll(i.sock)
}
