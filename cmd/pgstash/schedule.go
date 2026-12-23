package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"text/tabwriter"
	"time"

	"github.com/ankasoft/pgstash/internal/backup"
	"github.com/ankasoft/pgstash/internal/config"
	"github.com/ankasoft/pgstash/internal/fsutil"
	"github.com/ankasoft/pgstash/internal/notify"
	"github.com/ankasoft/pgstash/internal/repo"
	"github.com/ankasoft/pgstash/internal/runner"
	"github.com/ankasoft/pgstash/internal/store"
	"github.com/ankasoft/pgstash/internal/systemd"
)

// runDue is what the timer starts.
func runDue(ctx context.Context, args []string, log *slog.Logger) error {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	cfg := fs.String("config", defaultConfig, "configuration `file`")
	if _, err := parse(fs, args, 0, 0); err != nil {
		return err
	}
	c, err := config.Load(*cfg)
	if err != nil {
		return err
	}
	r, err := runner.New(c, version, log)
	if err != nil {
		return err
	}
	return r.Run(ctx)
}

func scheduleCommand(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("schedule", flag.ContinueOnError)
	cfg := fs.String("config", defaultConfig, "configuration `file`")
	pos, err := parse(fs, args, 1, 1)
	if err != nil {
		return err
	}
	if pos[0] != "on" && pos[0] != "off" {
		return usageError{"use pgstash schedule on, or pgstash schedule off"}
	}
	if !systemd.Available() {
		return errors.New("this machine does not use systemd. Start \"pgstash run\" every 15 minutes in another way, for example with cron")
	}
	if os.Geteuid() != 0 {
		return errors.New("only root can change the schedule; try sudo")
	}
	if pos[0] == "off" {
		if err := systemd.Remove(ctx); err != nil {
			return err
		}
		fmt.Println("Scheduled backups are off.")
		return nil
	}
	path, err := filepath.Abs(*cfg)
	if err != nil {
		return err
	}
	// systemd doesn't pass these on, so the check must not use them either.
	os.Unsetenv(config.EnvAccessKeyID)
	os.Unsetenv(config.EnvSecretAccessKey)
	if err := check(ctx, []string{"--config", path}); err != nil {
		return fmt.Errorf("%w. Scheduled backups were not switched on", err)
	}
	exe, err := os.Executable()
	if err == nil {
		exe, err = filepath.EvalSymlinks(exe)
	}
	if err != nil {
		return err
	}
	if err := systemd.Install(ctx, exe, path); err != nil {
		return err
	}
	fmt.Println("\nScheduled backups are on.")
	c, err := config.Load(path)
	if err != nil {
		return err
	}
	for i := range c.Servers {
		s := &c.Servers[i]
		if len(runner.Status(c, s, time.Now()).Last) == 0 {
			fmt.Printf("%s: the first full backup is taken at %s. To take it now, run: pgstash backup %s\n", s.Name, s.Night, s.Name)
		}
	}
	return nil
}

func status(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	cfg := fs.String("config", defaultConfig, "configuration `file`")
	pos, err := parse(fs, args, 0, 1)
	if err != nil {
		return err
	}
	c, err := config.Load(*cfg)
	if err != nil {
		return err
	}
	if len(pos) == 1 {
		if _, err := c.Server(pos[0]); err != nil {
			return err
		}
	}
	bad, now := 0, time.Now()
	if systemd.Available() && !systemd.Active(ctx) { // not a problem if cron does it
		fmt.Print("The systemd timer is off. Switch it on with: pgstash schedule on\n\n")
	}
	for i := range c.Servers {
		s := &c.Servers[i]
		if len(pos) == 1 && s.Name != pos[0] {
			continue
		}
		dir := backup.Dir(c, s)
		if f, err := os.Open(dir); err == nil {
			f.Close()
		} else if errors.Is(err, os.ErrPermission) {
			return fmt.Errorf("%w; try sudo", err)
		}
		r := runner.Status(c, s, now)
		fmt.Println(s.Name)
		w := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
		for _, class := range append([]string{}, append(repo.Classes, repo.ClassDump)...) {
			if b, ok := r.Last[class]; ok {
				fmt.Fprintf(w, "  %s\t%s\t%s ago\t%s\n", class, b.StartedAt.Local().Format("2006-01-02 15:04"), ago(now.Sub(b.StartedAt)), fsutil.Size(b.Bytes))
			}
		}
		w.Flush()
		if !r.Next.IsZero() {
			fmt.Printf("  next backup at %s\n", r.Next.Local().Format("2006-01-02 15:04"))
		}
		for _, p := range r.Problems {
			fmt.Printf("  PROBLEM: %s\n", p)
		}
		if !r.Healthy {
			bad++
		}
		fmt.Println()
	}
	if bad > 0 {
		return errors.New("something needs attention")
	}
	return nil
}

func ago(d time.Duration) string {
	switch {
	case d < 2*time.Hour:
		return fmt.Sprintf("%d minutes", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%d hours", int(d.Hours()))
	}
	return fmt.Sprintf("%d days", int(d.Hours()/24))
}

func prune(ctx context.Context, args []string, log *slog.Logger) error {
	fs := flag.NewFlagSet("prune", flag.ContinueOnError)
	cfg := fs.String("config", defaultConfig, "configuration `file`")
	dry := fs.Bool("dry-run", false, "only say what would be deleted")
	pos, err := parse(fs, args, 1, 1)
	if err != nil {
		return err
	}
	c, err := config.Load(*cfg)
	if err != nil {
		return err
	}
	answerSoon(c, 8)
	s, err := c.Server(pos[0])
	if err != nil {
		return err
	}
	x, err := backup.Open(c, s, version, log)
	if err != nil {
		return err
	}
	defer x.Close()
	res, err := x.Prune(ctx, *dry)
	if err != nil {
		return err
	}
	verb := "Deleted"
	if *dry {
		verb = "Would delete"
	}
	fmt.Printf("%s %d expired backup(s) with %s and the remains of %d failed upload(s).\n", verb, res.Deleted, fsutil.Size(res.Bytes), res.Unpublished)
	if res.Refused > 0 {
		fmt.Printf("Storage refused to delete %d. That is normal while a bucket lock protects them.\n", res.Refused)
	}
	return nil
}

// checkLocks finds out which classes a bucket lock protects, by trying to delete
// a small object from each.
func checkLocks(ctx context.Context, r *repo.Repo, s *config.Server) (protected, open []string, err error) {
	for _, class := range append(append([]string{}, repo.Classes...), repo.ClassDump) {
		key := r.Prefix + class + "/" + s.Name + "/" + repo.NewID(time.Now()) + "/lock-test"
		w, err := r.Store.Create(ctx, key)
		if err != nil {
			return nil, nil, err
		}
		if _, err = io.WriteString(w, "pgstash lock test\n"); err == nil {
			err = w.Commit()
		}
		if err != nil {
			w.Abort()
			return nil, nil, err
		}
		r.Store.Delete(ctx, key)
		switch _, err := r.Store.Stat(ctx, key); {
		case err == nil:
			protected = append(protected, class)
		case errors.Is(err, store.ErrNotFound):
			open = append(open, class)
		default:
			return nil, nil, err
		}
	}
	return protected, open, nil
}

func checkNotify(ctx context.Context, n *notify.Notifier) (string, error) {
	if len(n.Channels()) == 0 {
		return "", errors.New("no channel is configured")
	}
	host, _ := os.Hostname()
	return " (sent a test message)", n.Send(ctx, notify.Message{Host: host, Status: "test", Text: "pgstash on " + host + "\nThis is a test. Problems with backups will be reported here.", Time: time.Now()})
}
