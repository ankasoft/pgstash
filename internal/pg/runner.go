// Package pg runs PostgreSQL's own programs, either from a native install or
// in a short-lived container.
package pg

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"time"
)

// Mount makes a host directory or file available to a tool, at the same path.
type Mount struct {
	Path     string
	ReadOnly bool
}

// Tool is one invocation of a PostgreSQL program.
type Tool struct {
	Name   string
	Args   []string
	Env    []string // never put secrets here
	Mounts []Mount
	Stdin  io.Reader
	Stdout io.Writer
	// As is the account that owns the mounted files, if it isn't ours. Root in
	// a container without capabilities can't read other accounts' files.
	As *Owner
	// Warn receives what a successful program wrote to its error output.
	Warn func(string)
}

func (t Tool) finish(ctx context.Context, err error, stderr string) error {
	if err == nil && stderr != "" && t.Warn != nil {
		t.Warn(stderr)
	}
	return toolError(ctx, t.Name, err, stderr)
}

// ServerOptions describes a restored data directory to start.
type ServerOptions struct {
	DataDir    string
	ConfigFile string
	HBAFile    string
	IdentFile  string
	Superuser  string
	Owner      Owner
}

// Owner is the account that owns a restored data directory. PostgreSQL refuses
// to run as root.
type Owner struct{ UID, GID int }

// Instance is a running, isolated PostgreSQL server.
type Instance interface {
	// SQL runs a psql script and returns its output and any warnings.
	SQL(ctx context.Context, database, script string) (out, warnings string, err error)
	// Program runs another client program of PostgreSQL. Its output is returned
	// even if it fails.
	Program(ctx context.Context, name, database string, args ...string) (out string, err error)
	// Database returns the name of one that accepts connections.
	Database() string
	// Stop shuts the server down cleanly. Kill is safe to call afterwards.
	Stop(ctx context.Context) error
	Kill()
}

// Runner runs PostgreSQL programs of one version.
type Runner interface {
	Run(ctx context.Context, t Tool) error
	// Reap stops programs left behind by an earlier pgstash that was killed.
	Reap(ctx context.Context) error
	// Start starts a server on a restored data directory, without network.
	Start(ctx context.Context, o ServerOptions) (Instance, error)
	// DefaultOwner is the account PostgreSQL normally runs as.
	DefaultOwner(ctx context.Context) (Owner, error)
}

// tail keeps the last part of a program's error output.
type tail struct{ b []byte }

const tailSize = 8 << 10

func (t *tail) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	if len(t.b) > tailSize {
		t.b = append(t.b[:0:0], t.b[len(t.b)-tailSize:]...)
	}
	return len(p), nil
}

func (t *tail) String() string { return strings.TrimSpace(string(t.b)) }

func toolError(ctx context.Context, name string, err error, stderr string) error {
	if err == nil {
		return nil
	}
	if cause := context.Cause(ctx); cause != nil {
		return fmt.Errorf("%s was stopped: %w", name, cause)
	}
	if stderr != "" {
		return fmt.Errorf("%s failed: %w\n%s", name, err, stderr)
	}
	return fmt.Errorf("%s failed: %w", name, err)
}

// output runs a helper command and returns its trimmed standard output.
func output(ctx context.Context, name string, args ...string) (string, error) {
	var out bytes.Buffer
	var errs tail
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdout, cmd.Stderr = &out, &errs
	cmd.WaitDelay = 10 * time.Second
	err := cmd.Run()
	return strings.TrimSpace(out.String()), toolError(ctx, name+" "+args[0], err, errs.String())
}

// ConnInfo names a database safely. Programs take a plain name that contains "=" for a
// connection string, and could end up in another database.
func ConnInfo(database string) string {
	return "dbname='" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(database) + "'"
}

// maintenance databases exist on nearly every server, but one of them may have been
// removed or closed.
var maintenance = []string{"postgres", "template1"}

// sessionOptions win over settings that the backup has for a database or a role. A
// time limit would end a long read, and code from the backup must not run just because
// someone connects.
const sessionOptions = "PGOPTIONS=-c event_triggers=off -c session_preload_libraries= -c local_preload_libraries=" +
	" -c statement_timeout=0 -c transaction_timeout=0 -c lock_timeout=0 -c idle_in_transaction_session_timeout=0 -c idle_session_timeout=0" +
	" -c default_transaction_read_only=off -c lc_messages=C" +
	" -c client_encoding=SQL_ASCII" // which means unchanged: some values may not exist in another encoding

// StartError means that a restored server ended before it accepted connections.
type StartError struct {
	Log  string
	Code int // the exit status, or -1 if it is unknown
}

// ByItself reports whether the server gave up, and nobody stopped or killed it. If
// memory runs out, Linux may kill only the process that replays the WAL.
func (e *StartError) ByItself() bool {
	return e.Code > 0 && e.Code < 125 && !strings.Contains(e.Log, "shutdown request") && !strings.Contains(e.Log, "terminated by signal 9")
}

func (e *StartError) Error() string { return "the restored server did not start:\n" + e.Log }

var psqlArgs = []string{"-X", "-A", "-t", "-q", "-w", "-v", "ON_ERROR_STOP=1"}

func serverArgs(o ServerOptions, socketDir string) []string {
	args := []string{"-D", o.DataDir}
	// Command line settings win over every file in the backup.
	for _, kv := range [][2]string{
		{"config_file", o.ConfigFile},
		{"data_directory", o.DataDir},
		{"hba_file", o.HBAFile},
		{"ident_file", o.IdentFile},
		{"external_pid_file", ""},
		{"listen_addresses", ""},
		{"unix_socket_directories", socketDir},
		{"port", "5432"},
	} {
		args = append(args, "-c", kv[0]+"="+kv[1])
	}
	return args
}

// refusedFor is how long a running server may refuse connections. Recovery can take
// hours, but then it says that it isn't ready yet. Anything else than a clear refusal,
// such as no answer at all, may take ten times as long.
var refusedFor = time.Minute

// waitReady polls until the server accepts connections or exits, and returns the
// database that did.
func waitReady(ctx context.Context, exited <-chan struct{}, ping func(ctx context.Context, database string) error, ended func() *StartError) (string, error) {
	var refused time.Time
	for {
		var errs []error
		starting, clear := false, true
		for _, db := range maintenance {
			ctx, cancel := context.WithTimeout(ctx, time.Minute)
			err := ping(ctx, db)
			cancel()
			if err == nil {
				return db, nil
			}
			errs = append(errs, err)
			s := err.Error()
			clear = clear && strings.Contains(s, "FATAL:")
			starting = starting || strings.Contains(s, "FATAL:  the database system is ")
		}
		limit := refusedFor
		if !clear {
			limit *= 10
		}
		if starting {
			refused = time.Time{}
		} else if refused.IsZero() {
			refused = time.Now()
		} else if time.Since(refused) > limit {
			return "", fmt.Errorf("the restored server runs, but doesn't accept connections: %w", errors.Join(errs...))
		}
		select {
		case <-ctx.Done():
			return "", context.Cause(ctx)
		case <-exited:
			return "", ended()
		case <-time.After(300 * time.Millisecond):
		}
	}
}
