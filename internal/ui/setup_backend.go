package ui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/ankasoft/pgstash/internal/check"
	"github.com/ankasoft/pgstash/internal/config"
	"github.com/ankasoft/pgstash/internal/fsutil"
	"github.com/ankasoft/pgstash/internal/job"
	"github.com/ankasoft/pgstash/internal/schedule"
	pgsetup "github.com/ankasoft/pgstash/internal/setup"
	"github.com/ankasoft/pgstash/internal/systemd"
)

// setup is the part of the backend that only the setup needs.
type setup interface {
	find(ctx context.Context) []pgsetup.Server
	look(ctx context.Context, s *pgsetup.Server) (*pgsetup.Info, error)
	// tryStorage tests storage and returns the servers that have backups there.
	tryStorage(ctx context.Context, c *config.Config) (names []string, err error)
	// apply does what the plan says. If it fails, it can be called again and goes on
	// where it stopped.
	apply(ctx context.Context, p *setupPlan, report func(check.Result)) error
}

// setupPlan is what the user chose, and how far it was carried out.
type setupPlan struct {
	server         pgsetup.Server
	info           *pgsetup.Info // nil if we can't get in as the superuser
	role, password string
	cfg            *config.Config // with everything but the secrets' files
	name           string         // of the server that is added
	fresh          bool           // there is no configuration yet

	created, saved, written bool              // the role, the secrets, the configuration
	files                   map[string]string // secrets that this setup wrote, by name
}

const spoolDir = "/var/lib/pgstash"

func (p *setupPlan) entry() *config.Server { return &p.cfg.Servers[len(p.cfg.Servers)-1] }

func (p *setupPlan) dumps() bool { return p.entry().Dump != schedule.DumpOff }

func (l *local) find(ctx context.Context) []pgsetup.Server { return pgsetup.Find(ctx) }

func (l *local) look(ctx context.Context, s *pgsetup.Server) (*pgsetup.Info, error) {
	return s.Look(ctx)
}

func (l *local) tryStorage(ctx context.Context, c *config.Config) ([]string, error) {
	r, err := c.Repo()
	if err != nil {
		return nil, err
	}
	if note, err := check.Storage(ctx, r); err != nil {
		return nil, err
	} else if note != "" {
		return nil, errors.New(note)
	}
	return r.Servers(ctx)
}

func (l *local) apply(ctx context.Context, p *setupPlan, report func(check.Result)) error {
	step := func(what string, f func() (string, error)) error {
		note, err := f()
		report(check.Result{What: what, Err: err, Note: note})
		return err
	}
	if err := os.MkdirAll(filepath.Dir(l.path), 0o700); err != nil {
		return err
	}
	// The same place for every configuration, because they share the timer.
	if err := os.MkdirAll(job.Dir, 0o700); err != nil {
		return err
	}
	d, err := os.Open(job.Dir)
	if err != nil {
		return err
	}
	defer d.Close()
	if err := fsutil.Lock(d); errors.Is(err, fsutil.ErrLocked) {
		return errors.New("another setup is running on this machine")
	} else if err != nil {
		return err
	}
	if systemd.Available() {
		// Find out now what would only fail at the end.
		if err := l.canSchedule(); err != nil {
			report(check.Result{What: "switch on scheduled backups", Err: err})
			return err
		}
	}
	secret := func(name, value string) (string, error) {
		if f := p.files[name]; f != "" { // from an earlier try
			return l.saveSecret(filepath.Base(f), value)
		}
		f, err := l.newSecret(name, value)
		if err == nil {
			p.files[name] = f
		}
		return f, err
	}
	if p.info != nil && !p.created {
		err := step("create the role "+p.role, func() (string, error) {
			st, err := pgsetup.CreateRole(p.role, p.password)
			if err != nil {
				return "", err
			}
			return "", p.server.Prepare(ctx, st)
		})
		if err != nil {
			return err
		}
		p.created = true
	}
	if p.info != nil {
		if st := pgsetup.Settings(p.role, p.info.Summaries, p.dumps()); len(st) > 0 {
			if err := step("prepare PostgreSQL", func() (string, error) { return "", p.server.Prepare(ctx, st...) }); err != nil {
				return err
			}
		}
	}
	s := p.entry()
	if !p.saved {
		err := step("save the passwords", func() (string, error) {
			if p.fresh {
				f, err := secret("secret-access-key", p.cfg.Storage.SecretAccessKey)
				if err != nil {
					return "", err
				}
				p.cfg.Storage.SecretAccessKeyFile = f
			}
			pass := strings.NewReplacer(`\`, `\\`, ":", `\:`).Replace(p.password)
			f, err := secret("pgpass-"+s.Name, "*:*:*:"+p.role+":"+pass)
			s.PasswordFile = f
			return "in " + filepath.Dir(l.path) + ", only for this account", err
		})
		if err != nil {
			return err
		}
		p.saved = true
	}
	if err := p.cfg.Check(); err != nil {
		return err
	}
	if err := step("connect as "+p.role, func() (string, error) { return check.Server(ctx, p.cfg, s) }); err != nil {
		return err
	}
	if p.info != nil && p.info.SystemID != "" {
		// Two clusters can share a port if only one of them listens on TCP.
		id, err := check.Identity(ctx, p.cfg, s)
		if err == nil && id != p.info.SystemID {
			err = fmt.Errorf("%s:%d is another PostgreSQL server than the one you chose. Let that one listen on its own port at %s, then run the setup again", s.Host, s.Port, s.Host)
		}
		if err != nil {
			report(check.Result{What: "compare the servers", Err: err})
			return err
		}
	}
	if !p.written {
		err := step("write "+l.path, func() (string, error) {
			if !p.fresh {
				return "", config.AddServer(l.path, s)
			}
			if c, err := config.Load(l.path); err == nil && !config.Unfinished(c) {
				return "", errors.New("someone else has just written it. Leave the setup and start again")
			}
			return "", config.Create(l.path, p.cfg)
		})
		if err != nil {
			return err
		}
		p.written = true
		for name, f := range p.files { // of an earlier try under another name
			if f != s.PasswordFile && f != p.cfg.Storage.SecretAccessKeyFile {
				os.Remove(f)
				delete(p.files, name)
			}
		}
	}
	return step("switch on scheduled backups", func() (string, error) {
		if !systemd.Available() {
			return "this machine has no systemd. Let cron run this every 15 minutes: pgstash run", nil
		}
		return "", l.schedule(ctx, true)
	})
}

// spoolNote warns if a full backup may not fit on the disk.
func spoolNote(be backend, dir string, bytes int64) string {
	free, err := be.free(parentOf(filepath.Join(dir, "x")))
	if err != nil || free-reserve > bytes {
		return ""
	}
	return fmt.Sprintf("A full backup is first written to %s. That needs up to %s before compression, but only %s is free there.", dir, fsutil.Size(bytes), fsutil.Size(free))
}
