package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/ankasoft/pgstash/internal/config"
	"github.com/ankasoft/pgstash/internal/drill"
	"github.com/ankasoft/pgstash/internal/repo"
	"github.com/ankasoft/pgstash/internal/state"
)

// noResult is the exit status if a test could not be done. If a backup is bad, it is 1.
const noResult = 2

type exitError struct {
	code int
	err  error
}

func (e exitError) Error() string { return e.err.Error() }
func (e exitError) Unwrap() error { return e.err }

// runDrill tests backups now.
func runDrill(ctx context.Context, args []string, log *slog.Logger) error {
	fs := flag.NewFlagSet("drill", flag.ContinueOnError)
	cfg := fs.String("config", defaultConfig, "configuration `file`; without a [[drill]] section for the server, give --key as well")
	key := fs.String("key", "", "private key `file`")
	dir := fs.String("work-dir", "", "`directory` with enough space for the restored data, which is deleted afterwards (default /var/lib/pgstash-drill)")
	image := fs.String("docker-image", "", "Docker `image` to test with (default postgres:VERSION)")
	pos, err := parse(fs, args, 0, 1)
	if err != nil {
		return err
	}
	c, err := config.Load(*cfg)
	if err != nil {
		return exitError{noResult, err}
	}
	var drills []config.Drill
	for _, d := range c.Drills {
		if len(pos) == 0 || d.Server == pos[0] {
			drills = append(drills, d)
		}
	}
	if len(drills) == 0 {
		if len(pos) == 0 || *key == "" {
			return usageError{"give a server and --key, or add a [[drill]] section to the configuration"}
		}
		drills = []config.Drill{{Server: pos[0]}}
	}
	for i := range drills {
		d := &drills[i]
		if err := overwrite(d, *key, *dir, *image); err != nil {
			return exitError{noResult, err}
		}
	}
	return drillAll(ctx, c, drills, false, log)
}

func overwrite(d *config.Drill, key, dir, image string) (err error) {
	for _, f := range []struct {
		from string
		to   *string
	}{{key, &d.KeyFile}, {dir, &d.WorkDir}} {
		if f.from != "" {
			if *f.to, err = filepath.Abs(f.from); err != nil {
				return err
			}
		}
	}
	if image != "" {
		d.DockerImage = image
	}
	return d.Check()
}

func drillAll(ctx context.Context, c *config.Config, drills []config.Drill, onlyIfDue bool, log *slog.Logger) error {
	var errs []error
	code := noResult
	for i := range drills {
		t, err := drill.New(c, &drills[i], log)
		var text string
		if err == nil {
			text, err = t.Run(ctx, onlyIfDue)
		} else if cerr := drill.Clean(ctx, &drills[i]); cerr != nil {
			err = fmt.Errorf("%w. What an interrupted test left behind could not be removed: %w", err, cerr)
		}
		if ctx.Err() != nil {
			return exitError{noResult, errors.New("the test was stopped")}
		}
		if text != "" {
			fmt.Println(text)
		}
		var bad *repo.DamagedError
		if errors.As(err, &bad) {
			code = 1
			err = fmt.Errorf("%s: THE RESTORE TEST FAILED: %w", drills[i].Server, err)
		} else if err != nil {
			err = fmt.Errorf("%s: the test could not be done: %w", drills[i].Server, err)
		}
		errs = append(errs, err)
	}
	if err := errors.Join(errs...); err != nil {
		return exitError{code, err}
	}
	return nil
}

// drillStatus prints the last results and reports how many need attention.
func drillStatus(c *config.Config, only string, now time.Time) (bad int, err error) {
	for i := range c.Drills {
		d := &c.Drills[i]
		if only != "" && d.Server != only {
			continue
		}
		dir := drill.Dir(d)
		if f, err := os.Open(dir); err == nil {
			f.Close()
		} else if errors.Is(err, os.ErrPermission) {
			return 0, fmt.Errorf("%w; try sudo", err)
		}
		st := state.Load(dir)
		fmt.Printf("%s, restore tests\n", d.Server)
		last := st.Drill
		switch {
		case last == nil || last.Finished.IsZero():
			fmt.Println("  no result yet")
			bad++
		case last.Good:
			fmt.Printf("  passed %s ago: %s\n", ago(now.Sub(last.Finished)), last.Text)
		default:
			fmt.Printf("  FAILED %s ago: %s\n", ago(now.Sub(last.Finished)), last.Text)
			if !last.LastGood.IsZero() {
				fmt.Printf("  last passed %s ago\n", ago(now.Sub(last.LastGood)))
			}
			bad++
		}
		if p := st.Problems[drill.KindNoTest]; p != nil {
			fmt.Printf("  PROBLEM: the last attempt could not be done: %s\n", p.Message)
			bad++
		}
		if next := drill.Next(d, last, now); next.After(now) {
			fmt.Printf("  next test at %s\n", next.Local().Format("2006-01-02 15:04"))
		} else {
			fmt.Println("  the next test is due now")
		}
		fmt.Println()
	}
	return bad, nil
}
