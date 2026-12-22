package pg

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"time"
)

// guardArg makes the pgstash binary act as a guard, see GuardMain.
const guardArg = "__guard"

// guardGrace is how long a program gets to stop before it is killed.
const guardGrace = 10 * time.Second

// GuardMain must be called first in main. In a guard process it runs a program
// and does not return.
//
// pg_basebackup forks a second process that receives WAL. If the first one is
// terminated, the second keeps running, and its replication slot makes the
// server keep WAL until the disk is full. The guard puts both in a process
// group and stops the whole group when the program ends or when pgstash goes
// away, even if pgstash was killed: that closes the pipe the guard listens to.
func GuardMain() {
	if len(os.Args) < 3 || os.Args[1] != guardArg {
		return
	}
	os.Exit(guard(os.Args[2], os.Args[3:]))
}

func guard(name string, args []string) int {
	renameProcess("pg-guard") // so that "pkill pgstash" doesn't hit the guard
	// Catch the signals sent to our own group. They must not be ignored,
	// because an ignored signal stays ignored in the program we start.
	signal.Notify(make(chan os.Signal, 8), syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	parent := os.NewFile(3, "parent")
	syscall.CloseOnExec(3)
	gone := make(chan struct{})
	go func() {
		io.Copy(io.Discard, parent)
		close(gone)
	}()
	cmd := exec.Command(name, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Start(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 127
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err == nil {
			return 0
		}
		stopGroup(nil)
		var ee *exec.ExitError
		if errors.As(err, &ee) && ee.ExitCode() > 0 {
			return ee.ExitCode()
		}
		return 128
	case <-gone:
		stopGroup(done)
		return 128
	}
}

// stopGroup ends every process in the guard's group. The final SIGKILL also
// ends the guard itself, which is fine: there is nothing left to report.
func stopGroup(done <-chan error) {
	syscall.Kill(0, syscall.SIGTERM)
	if done == nil {
		time.Sleep(time.Second)
	} else {
		select {
		case <-done:
			time.Sleep(time.Second)
		case <-time.After(guardGrace):
		}
	}
	if othersInGroup() {
		syscall.Kill(0, syscall.SIGKILL)
	}
}

// guarded prepares a command that runs under a guard. Call release after the
// command has finished.
func guarded(ctx context.Context, name string, args ...string) (cmd *exec.Cmd, release func(), err error) {
	self, err := os.Executable()
	if err != nil {
		return nil, nil, err
	}
	r, w, err := os.Pipe()
	if err != nil {
		return nil, nil, err
	}
	cmd = exec.CommandContext(ctx, self, append([]string{guardArg, name}, args...)...)
	cmd.ExtraFiles = []*os.File{r}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = w.Close
	cmd.WaitDelay = guardGrace + 10*time.Second
	return cmd, func() { r.Close(); w.Close() }, nil
}
