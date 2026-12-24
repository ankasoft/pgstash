package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/ankasoft/pgstash/internal/backup"
	"github.com/ankasoft/pgstash/internal/config"
	"github.com/ankasoft/pgstash/internal/fsutil"
	"github.com/ankasoft/pgstash/internal/job"
	"github.com/ankasoft/pgstash/internal/repo"
	"github.com/ankasoft/pgstash/internal/runner"
	"github.com/ankasoft/pgstash/internal/systemd"
)

// runDue is what the timer starts.
func runDue(ctx context.Context, args []string, log *slog.Logger) error {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	cfg := fs.String("config", defaultConfig, "configuration `file`")
	asked := fs.String("requested", "", "take only the backup that was requested in the terminal UI with this `ID`")
	if _, err := parse(fs, args, 0, 0); err != nil {
		return err
	}
	c, err := config.Load(*cfg)
	if err != nil {
		return err
	}
	if len(c.Drills) > 0 {
		return drillAll(ctx, c, c.Drills, true, log)
	}
	job.Clean() // a killed one may have left secrets behind
	r, err := runner.New(c, version, log)
	if err != nil {
		return err
	}
	r.Reload = func() (*config.Config, error) { return config.Load(*cfg) }
	if *asked != "" {
		return r.RunAsked(ctx, *asked)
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
		fmt.Println("The schedule is off.")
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
		return fmt.Errorf("%w. The schedule was not switched on", err)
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
	c, err := config.Load(path)
	if err != nil {
		return err
	}
	if len(c.Drills) > 0 {
		fmt.Println("\nScheduled restore tests are on. The first one starts within 15 minutes; see pgstash status.")
		return nil
	}
	fmt.Println("\nScheduled backups are on.")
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
		if err := known(c, pos[0]); err != nil {
			return err
		}
	}
	now := time.Now()
	if systemd.Available() && !systemd.Active(ctx) { // not a problem if cron does it
		fmt.Print("The systemd timer is off. Switch it on with: pgstash schedule on\n\n")
	}
	bad, err := drillStatus(c, strings.Join(pos, ""), now)
	if err != nil {
		return err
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
		for _, n := range r.Notes {
			fmt.Printf("  note: %s\n", n)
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
