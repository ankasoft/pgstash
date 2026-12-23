package ui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ankasoft/pgstash/internal/check"
	"github.com/ankasoft/pgstash/internal/config"
	"github.com/ankasoft/pgstash/internal/fsutil"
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

	created, saved bool // the role, the secrets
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
			if err := os.MkdirAll(filepath.Dir(l.path), 0o700); err != nil {
				return "", err
			}
			if p.fresh {
				f, err := l.saveSecret("secret-access-key", p.cfg.Storage.SecretAccessKey)
				if err != nil {
					return "", err
				}
				p.cfg.Storage.SecretAccessKeyFile = f
			}
			pass := strings.NewReplacer(`\`, `\\`, ":", `\:`).Replace(p.password)
			f, err := l.saveSecret("pgpass-"+s.Name, "*:*:*:"+p.role+":"+pass)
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
	err := step("write "+l.path, func() (string, error) {
		if p.fresh {
			return "", config.Create(l.path, p.cfg)
		}
		if c, err := config.Load(l.path); err == nil && slices.ContainsFunc(c.Servers, func(x config.Server) bool { return x.Name == s.Name }) {
			return "", nil // an earlier try got this far
		}
		return "", config.AddServer(l.path, s)
	})
	if err != nil {
		return err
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
