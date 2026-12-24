// Command pgstash backs up PostgreSQL to S3 compatible storage.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/charmbracelet/x/term"

	verify "github.com/ankasoft/pgstash/internal/check"
	"github.com/ankasoft/pgstash/internal/config"
	"github.com/ankasoft/pgstash/internal/crypt"
	"github.com/ankasoft/pgstash/internal/fsutil"
	"github.com/ankasoft/pgstash/internal/job"
	"github.com/ankasoft/pgstash/internal/pg"
	"github.com/ankasoft/pgstash/internal/repo"
	"github.com/ankasoft/pgstash/internal/restore"
	"github.com/ankasoft/pgstash/internal/runner"
	"github.com/ankasoft/pgstash/internal/store"
	"github.com/ankasoft/pgstash/internal/systemd"
	"github.com/ankasoft/pgstash/internal/ui"
)

// version is set at build time.
var version = "dev"

const defaultConfig = "/etc/pgstash/config.toml"

const usage = `pgstash backs up PostgreSQL to S3 compatible storage.

Usage:
  pgstash                                  open the terminal UI; also "pgstash ui"
  pgstash keygen <file>                    create a private key, print its public key
  pgstash check [server] [--locks] [--notify]
                                           test the configuration, storage and servers;
                                           also bucket locks, or send a test message
  pgstash schedule on|off                  switch scheduled backups on or off
  pgstash status [server]                  show the last and next backups, and problems
  pgstash backup <server> [--class CLASS]  take a full, daily, hourly4 or frequent backup,
                                           or a dump made with pg_dump
  pgstash list <server>                    list the backups of a server
  pgstash restore <server> [flags]         restore a backup into a new directory
  pgstash drill [server] [flags]           on another machine: restore the newest backup, test
                                           it and delete it. Fails with status 1 if the backup
                                           is bad, and 2 if the test could not be done
  pgstash prune <server> [--dry-run]       delete expired backups now; the schedule does
                                           this once a day
  pgstash run                              take the backups, or do the tests, that are due;
                                           for the timer
  pgstash version

Every command except keygen and version accepts --config (default ` + defaultConfig + `).
Run "pgstash restore -h" or "pgstash drill -h" for their flags.
`

type usageError struct{ msg string }

func (e usageError) Error() string { return e.msg }

func main() {
	pg.GuardMain()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, os.Args[1:])
	stop()
	var ue usageError
	var ee exitError
	switch {
	case err == nil, errors.Is(err, flag.ErrHelp):
	case errors.As(err, &ue):
		fmt.Fprintf(os.Stderr, "pgstash: %s\n\n%s", ue.msg, usage)
		os.Exit(2)
	default:
		fmt.Fprintln(os.Stderr, "pgstash:", err)
		if errors.As(err, &ee) {
			os.Exit(ee.code)
		}
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	if len(args) == 0 {
		if !terminal() {
			return usageError{"no command given"}
		}
		args = []string{"ui"}
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	if os.Getenv(job.EnvLog) == "json" {
		log = slog.New(slog.NewJSONHandler(os.Stderr, nil))
	}
	cmd, args := args[0], args[1:]
	switch cmd {
	case "keygen":
		return keygen(args)
	case "check":
		return check(ctx, args)
	case "backup":
		return runBackup(ctx, args, log)
	case "list":
		return list(ctx, args)
	case "restore":
		return runRestore(ctx, args, log)
	case "drill":
		return runDrill(ctx, args, log)
	case "run":
		return runDue(ctx, args, log)
	case "schedule":
		return scheduleCommand(ctx, args)
	case "status":
		return status(ctx, args)
	case "prune":
		return prune(ctx, args, log)
	case "ui":
		fs := flag.NewFlagSet("ui", flag.ContinueOnError)
		cfg := fs.String("config", defaultConfig, "configuration `file`")
		if _, err := parse(fs, args, 0, 0); err != nil {
			return err
		}
		if !terminal() {
			return errors.New("the terminal UI needs a terminal")
		}
		if c, err := config.Load(*cfg); err == nil && len(c.Drills) > 0 {
			return errors.New("this machine tests backups, which has no terminal UI yet. See pgstash status, and pgstash drill")
		}
		return ui.Run(ctx, *cfg, version)
	case "job": // started by the terminal UI
		pos, err := parse(flag.NewFlagSet("job", flag.ContinueOnError), args, 1, 1)
		if err != nil {
			return err
		}
		return job.Main(ctx, pos[0], func(ctx context.Context, args []string) error {
			if len(args) == 0 || args[0] != "restore" && args[0] != "run" {
				return errors.New("this can't be a job")
			}
			return run(ctx, args)
		})
	case "version":
		fmt.Println("pgstash", version)
		return nil
	case "help", "-h", "--help":
		fmt.Print(usage)
		return nil
	}
	return usageError{fmt.Sprintf("unknown command %q", cmd)}
}

// terminal reports whether a person is looking.
func terminal() bool { return term.IsTerminal(os.Stdin.Fd()) && term.IsTerminal(os.Stdout.Fd()) }

// parse accepts flags before and after the positional arguments.
func parse(fs *flag.FlagSet, args []string, minArgs, maxArgs int) ([]string, error) {
	fs.SetOutput(io.Discard)
	fs.Usage = func() {}
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				fs.SetOutput(os.Stdout)
				fmt.Printf("Flags of pgstash %s:\n", fs.Name())
				fs.PrintDefaults()
				return nil, err
			}
			return nil, usageError{err.Error()}
		}
		if fs.NArg() == 0 {
			break
		}
		pos = append(pos, fs.Arg(0))
		args = fs.Args()[1:]
	}
	if len(pos) < minArgs || len(pos) > maxArgs {
		return nil, usageError{fmt.Sprintf("wrong number of arguments for %s", fs.Name())}
	}
	return pos, nil
}

func keygen(args []string) error {
	pos, err := parse(flag.NewFlagSet("keygen", flag.ContinueOnError), args, 1, 1)
	if err != nil {
		return err
	}
	pub, err := crypt.WriteNewKey(pos[0])
	if err != nil {
		return err
	}
	fmt.Println(pub)
	fmt.Fprintf(os.Stderr, "\nThe private key is in %s. Without it, nobody can open your backups.\nKeep it off the database server, and store a copy somewhere safe.\nAdd the public key printed above to encryption.public_keys.\n", pos[0])
	return nil
}

func runBackup(ctx context.Context, args []string, log *slog.Logger) error {
	fs := flag.NewFlagSet("backup", flag.ContinueOnError)
	cfg := fs.String("config", defaultConfig, "configuration `file`")
	class := fs.String("class", repo.ClassFull, "`class` of the backup. full is complete; daily, hourly4 and frequent store what changed since the last full, the last daily, and the last backup of any class. dump uses pg_dump")
	pos, err := parse(fs, args, 1, 1)
	if err != nil {
		return err
	}
	if classes := append(slices.Clone(repo.Classes), repo.ClassDump); !slices.Contains(classes, *class) {
		return usageError{fmt.Sprintf("unknown class %q; use %s", *class, strings.Join(classes, ", "))}
	}
	c, err := config.Load(*cfg)
	if err != nil {
		return err
	}
	s, err := c.Server(pos[0])
	if err != nil {
		return err
	}
	m, err := runner.Backup(ctx, c, s, *class, systemd.Serves(ctx, *cfg), version, log)
	if err != nil {
		return err
	}
	fmt.Println(m.ID)
	return nil
}

func list(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("list", flag.ContinueOnError)
	cfg := fs.String("config", defaultConfig, "configuration `file`")
	pos, err := parse(fs, args, 1, 1)
	if err != nil {
		return err
	}
	c, err := config.Load(*cfg)
	if err != nil {
		return err
	}
	answerSoon(c, 8)
	r, err := c.Repo()
	if err != nil {
		return err
	}
	ms, bad, err := r.List(ctx, pos[0])
	if err != nil {
		return err
	}
	if len(ms) == 0 {
		fmt.Printf("No backups of %s.\n", pos[0])
	} else {
		w := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
		fmt.Fprintln(w, "ID\tRESTORES TO\tCLASS\tPARTS\tPOSTGRES\tSTORED")
		for _, m := range ms {
			at := m.EndedAt
			if m.Class == repo.ClassDump {
				at = m.StartedAt // each database is dumped as of the moment its turn came
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%d\t%s\t%s\n", m.ID, at.Local().Format("2006-01-02 15:04:05"), m.Class, len(m.Ancestors)+1, m.Postgres.Version, fsutil.Size(m.StoredBytes()))
		}
		w.Flush()
	}
	for _, b := range bad {
		fmt.Fprintf(os.Stderr, "warning: skipped %s: %v\n", b.Key, b.Err)
	}
	if len(bad) > 0 {
		return fmt.Errorf("%d backup(s) can't be used", len(bad))
	}
	return nil
}

func runRestore(ctx context.Context, args []string, log *slog.Logger) error {
	fs := flag.NewFlagSet("restore", flag.ContinueOnError)
	cfg := fs.String("config", defaultConfig, "configuration `file`; only its [storage] section is needed")
	to := fs.String("to", "", "new `directory` for the restored data (required)")
	key := fs.String("key", "", "private key `file` (required)")
	id := fs.String("backup", "latest", "backup `ID`, latest, or latest-dump. A dump is only downloaded and checked")
	image := fs.String("docker-image", "", "use the PostgreSQL programs of this Docker `image`. It is downloaded if it is missing")
	bin := fs.String("bin-dir", "", "use the PostgreSQL programs in this `directory`")
	cpus := fs.Float64("cpus", 0, "how many CPUs the PostgreSQL programs in Docker may use, as a `number`; 0 means all")
	minFree := fs.Float64("min-free-gb", 5, "free disk space to leave, in `GB`")
	noStart := fs.Bool("no-start", false, "verify the files, but don't start the restored server or read its tables")
	pos, err := parse(fs, args, 1, 1)
	if err != nil {
		return err
	}
	if *to == "" || *key == "" {
		return usageError{"restore needs --to and --key"}
	}
	if *image != "" && *bin != "" {
		return usageError{"use either --docker-image or --bin-dir"}
	}
	c, err := config.Load(*cfg)
	if err != nil {
		return err
	}
	// The list should answer soon, but a long download has to ride out an
	// outage just like a backup.
	quick := *c
	answerSoon(&quick, 8)
	lister, err := quick.Repo()
	if err != nil {
		return err
	}
	r, err := c.Repo()
	if err != nil {
		return err
	}
	ids, err := crypt.LoadIdentities(*key)
	if err != nil {
		return err
	}
	ms, bad, err := lister.List(ctx, pos[0])
	if err != nil {
		return err
	}
	for _, b := range bad {
		log.Warn("skipped a damaged backup", "key", b.Key, "error", b.Err)
	}
	m, err := pick(ms, bad, *id)
	if err != nil {
		return err
	}
	chain, err := repo.Chain(ms, m)
	if err != nil {
		return err
	}
	abs, err := filepath.Abs(*to)
	if err != nil {
		return err
	}
	var runner pg.Runner = &pg.Native{BinDir: *bin}
	if *image != "" {
		if m.Class != repo.ClassDump {
			if err := pg.CheckTarget(abs); err != nil {
				return err
			}
		}
		d := &pg.Docker{Image: *image, Scope: "restore:" + abs, CPUs: *cpus}
		if err := d.Fetch(ctx, func() { log.Info("downloading the Docker image", "image", *image) }); err != nil {
			return err
		}
		runner = d
	}
	if err := pg.CheckVersion(ctx, runner, m.Postgres.Major(), m.Class == repo.ClassDump); err != nil {
		return err
	}
	release, err := lister.Pin(ctx, m)
	if errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("backup %s has just been deleted, because it was too old", m.ID)
	}
	if err != nil {
		log.Warn("could not mark the backup as being restored. If it is about to expire, it may be deleted before the download ends", "error", err)
	} else {
		defer release()
	}
	start := time.Now()
	if m.Class == repo.ClassDump {
		res, err := restore.FetchDump(ctx, r, m, restore.Options{Target: abs, Identities: ids, Runner: runner, MinFree: int64(*minFree * (1 << 30))}, log)
		if err != nil {
			return err
		}
		fmt.Printf("Downloaded %s from %s to %s in %s.\n\n", m.ID, m.Server, res.Dir, time.Since(start).Round(time.Second))
		for _, d := range res.Databases {
			fmt.Printf("%s  %s\n", d.File, d.Name)
		}
		fmt.Printf("\nNo server was changed. To load everything into a NEW, empty server, put its address\nand superuser into these commands. Never use the address of a live server: the\ncommands replace its postgres database. An error about the superuser's own role is\nnormal.\n\n")
		for _, c := range res.Commands() {
			fmt.Printf("  %s\n", c)
		}
		return nil
	}
	res, err := restore.Run(ctx, r, chain, restore.Options{Target: abs, Identities: ids, Runner: runner, MinFree: int64(*minFree * (1 << 30)), NoStart: *noStart}, log)
	if err != nil {
		return err
	}
	fmt.Printf("Restored %s from %s in %s.\n", m.ID, m.Server, time.Since(start).Round(time.Second))
	if res.Report == nil {
		fmt.Printf("Every file is intact. The server was not started.\n\nData directory:  %s\n", res.Dir)
		if len(res.Files) > 0 {
			fmt.Printf("Not used:        %s\n", strings.Join(res.Files, ", "))
		}
		fmt.Println("Its configuration comes from the original server and may point to that server's\ndata directory, archive or primary. Review it before you start PostgreSQL.")
		return nil
	}
	fmt.Printf("Read %d rows in %d tables of %d databases without errors.\n\n", res.Report.Rows, res.Report.Relations, res.Report.Databases)
	for _, w := range append(res.Report.Warnings, res.Report.Said...) {
		fmt.Printf("PostgreSQL warned:\n%s\n\n", w)
	}
	fmt.Printf("Data directory:  %s\n", res.Dir)
	if len(res.Files) > 0 {
		fmt.Printf("Set aside:       %s\n", strings.Join(res.Files, ", "))
	}
	fmt.Printf("\nTo look at the data, start the server and connect to it:\n\n  %s\n  %s\n\n", res.Commands[0], res.Commands[1])
	fmt.Println("It accepts connections only through a socket in /tmp. Review the original\nconfiguration before you let it replace a live server.")
	return nil
}

// answerSoon limits retries where someone is waiting for the answer. A
// scheduled backup rides out much longer outages.
func answerSoon(c *config.Config, attempts int) {
	if c.Storage.MaxAttempts == 0 {
		c.Storage.MaxAttempts = attempts
	}
}

func pick(ms []*repo.Manifest, bad []repo.BadBackup, id string) (*repo.Manifest, error) {
	for _, b := range bad {
		if strings.Contains(b.Key, "/"+id+"/") {
			return nil, fmt.Errorf("backup %s can't be restored: %w", id, b.Err)
		}
	}
	if len(ms) == 0 {
		return nil, errors.New("there are no usable backups of this server")
	}
	if id == "latest" || id == "latest-dump" {
		for _, m := range slices.Backward(ms) {
			if (m.Class == repo.ClassDump) == (id == "latest-dump") {
				return m, nil
			}
		}
		return nil, errors.New("there is no such backup of this server; see pgstash list")
	}
	for _, m := range ms {
		if m.ID == id {
			return m, nil
		}
	}
	return nil, fmt.Errorf("no backup with ID %s", id)
}

// known returns an error if the configuration doesn't name the server.
func known(c *config.Config, name string) error {
	if slices.ContainsFunc(c.Drills, func(d config.Drill) bool { return d.Server == name }) {
		return nil
	}
	_, err := c.Server(name)
	return err
}

func check(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("check", flag.ContinueOnError)
	cfg := fs.String("config", defaultConfig, "configuration `file`")
	locks := fs.Bool("locks", false, "find out whether a bucket lock protects the backups, by trying to delete a small test object")
	message := fs.Bool("notify", false, "send a test message")
	pos, err := parse(fs, args, 0, 1)
	if err != nil {
		return err
	}
	c, err := config.Load(*cfg)
	if err != nil {
		return err
	}
	if len(pos) == 1 {
		if err := known(c, pos[0]); err != nil {
			return err
		}
	}
	answerSoon(c, 3)
	o := verify.Options{Locks: *locks, Notify: *message}
	if len(pos) == 1 {
		o.Server = pos[0]
	}
	failed := verify.Run(ctx, c, o, func(r verify.Result) {
		switch {
		case r.Err != nil:
			fmt.Printf("FAIL  %s: %v\n", r.What, r.Err)
		case r.Note != "":
			fmt.Printf("ok    %s (%s)\n", r.What, r.Note)
		default:
			fmt.Printf("ok    %s\n", r.What)
		}
	})
	if failed > 0 {
		return fmt.Errorf("%d check(s) failed", failed)
	}
	return nil
}
