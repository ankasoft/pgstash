// Package check tests a configuration: storage, servers, notifications and bucket
// locks.
package check

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/ankasoft/pgstash/internal/backup"
	"github.com/ankasoft/pgstash/internal/config"
	"github.com/ankasoft/pgstash/internal/crypt"
	"github.com/ankasoft/pgstash/internal/drill"
	"github.com/ankasoft/pgstash/internal/notify"
	"github.com/ankasoft/pgstash/internal/pg"
	"github.com/ankasoft/pgstash/internal/repo"
	"github.com/ankasoft/pgstash/internal/schedule"
	"github.com/ankasoft/pgstash/internal/state"
	"github.com/ankasoft/pgstash/internal/store"
)

// Result is the outcome of one test.
type Result struct {
	What string
	Err  error
	Note string // worth knowing although the test passed
}

// Options selects additional tests.
type Options struct {
	Server string // only this one, or all if empty
	Locks  bool   // try to delete a small object below each class
	Notify bool   // send a test message
}

// Run tests everything and reports each result as soon as it is known. It returns
// the number of failures.
func Run(ctx context.Context, c *config.Config, o Options, report func(Result)) (failed int) {
	add := func(what string, err error, note string) {
		if err != nil {
			failed++
		}
		report(Result{what, err, note})
	}
	note := ""
	if len(c.Drills) == 0 {
		_, err := crypt.ParseRecipients(c.Encryption.PublicKeys)
		if len(c.Encryption.PublicKeys) == 1 {
			note = "only one key; add a recovery key in case you lose it"
		}
		add("encryption keys", err, note)
	}

	r, err := c.Repo()
	note = ""
	switch {
	case err != nil:
	case len(c.Drills) > 0:
		note, err = drill.Access(ctx, r)
	default:
		note, err = Storage(ctx, r)
	}
	add("storage", err, note)
	reachable := err == nil

	note = ""
	n, err := c.Notifier()
	switch {
	case err != nil:
	case o.Notify:
		err = Notify(ctx, n)
		note = "sent a test message"
	case len(n.Channels()) == 0:
		note = "none configured: nobody will hear about problems"
	default:
		note = strings.Join(n.Channels(), ", ")
	}
	add("notifications", err, note)

	for i := range c.Drills {
		d := &c.Drills[i]
		if o.Server != "" && d.Server != o.Server {
			continue
		}
		note, err := drill.Check(ctx, c, d, slog.New(slog.DiscardHandler))
		add("restore test of "+d.Server, err, note)
	}
	for i := range c.Servers {
		s := &c.Servers[i]
		if o.Server != "" && s.Name != o.Server {
			continue
		}
		note, err := Server(ctx, c, s)
		add("server "+s.Name, err, note)
		if o.Locks && reachable {
			locked, open, err := Locks(ctx, r, s.Name)
			add("bucket locks of "+s.Name, err, LockNote(locked, open))
		}
	}
	return failed
}

// Server asks a server about itself and explains why it can't be backed up.
func Server(ctx context.Context, c *config.Config, s *config.Server) (note string, err error) {
	t, err := backup.NewTarget(ctx, c, s)
	if err != nil {
		return "", err
	}
	i, err := pg.Probe(ctx, t.Runner, t.Conn)
	if err != nil {
		return "", err
	}
	if err := i.Supported(); err != nil {
		return "", err
	}
	if i.FreeSlots < 2 && !backup.HasMarker(i.Slots, s.Name) {
		return "", errors.New("only one replication slot is free, but incremental backups need two: one that stays and one while a backup runs. Raise max_replication_slots")
	}
	if _, err := t.Conn.Identify(ctx, t.Runner); err != nil {
		return "", fmt.Errorf("queries work, but the replication connection that backups need does not. Check the lines for \"replication\" in pg_hba.conf: %w", err)
	}
	note = "PostgreSQL " + i.Version
	if !i.DataChecksums {
		note += ", page checksums are off: damage in the live data can go unnoticed"
	}
	if !i.SummarizeWAL {
		note += ", summarize_wal is off: only full backups are possible"
	}
	if !backup.HasMarker(i.Slots, s.Name) {
		i.FreeSlots-- // it will take one
	}
	i.FreeSlots, i.FreeSenders = i.FreeSlots-1, i.FreeSenders-2 // for the full one
	if i.Beside() != nil {
		note += ", too few replication slots or connections are free for small backups during a full one (max_replication_slots, max_wal_senders)"
	}
	conf := backup.ReadSettings(ctx, t, i, nil)
	if len(conf.Files) > 0 {
		note += ", backups include " + strings.Join(conf.Files, ", ")
	}
	if conf.Problem != "" {
		note += ", " + conf.Problem
	}
	for _, n := range state.Load(backup.Dir(c, s)).Notes {
		if strings.HasPrefix(n, "UNLOGGED") { // the other one may be solved by now
			note += ", " + n
		}
	}
	if s.Dump != schedule.DumpOff {
		conn := t.Conn
		conn.User = s.DumpUser
		out, err := conn.SQL(ctx, t.Runner, "select rolsuper or pg_has_role(current_user, 'pg_read_all_data', 'usage') from pg_roles where rolname = current_user;")
		if err != nil {
			return "", fmt.Errorf("pg_dump: %w", err)
		}
		if strings.TrimSpace(out) != "t" {
			return "", fmt.Errorf("pg_dump: %s may not read everything. Run this as a superuser: grant pg_read_all_data to %s", s.DumpUser, s.DumpUser)
		}
	}
	return note, nil
}

// Identity returns the system identifier of the server that backups are taken from.
func Identity(ctx context.Context, c *config.Config, s *config.Server) (string, error) {
	t, err := backup.NewTarget(ctx, c, s)
	if err != nil {
		return "", err
	}
	return t.Conn.Identify(ctx, t.Runner)
}

// Storage writes, reads, lists and deletes a small object.
func Storage(ctx context.Context, r *repo.Repo) (note string, err error) {
	key := r.Prefix + "check/" + repo.NewID(time.Now())
	const text = "pgstash storage check\n"
	w, err := r.Store.Create(ctx, key)
	if err != nil {
		return "", err
	}
	if _, err = w.Write([]byte(text)); err == nil {
		err = w.Commit()
	}
	if err != nil {
		w.Abort()
		return "", err
	}
	rc, err := r.Store.Open(ctx, key, 0)
	if err != nil {
		return "", err
	}
	got, err := io.ReadAll(rc)
	rc.Close()
	if err != nil {
		return "", err
	}
	if string(got) != text {
		return "", errors.New("the test object came back changed")
	}
	if _, err := r.Store.List(ctx, r.Prefix+"check/"); err != nil {
		return "", err
	}
	if err := r.Store.Delete(ctx, key); err != nil {
		return fmt.Sprintf("could not delete the test object %s: %v", key, err), nil
	}
	return "", nil
}

// Locks finds out which classes a bucket lock protects, by trying to delete a
// small object from each.
func Locks(ctx context.Context, r *repo.Repo, server string) (locked, open []string, err error) {
	for _, class := range append(append([]string{}, repo.Classes...), repo.ClassDump) {
		key := r.Prefix + class + "/" + server + "/" + repo.NewID(time.Now()) + "/lock-test"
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
		if err := r.Store.Delete(ctx, key); err != nil && !store.Refused(err) {
			return nil, nil, err // a network problem is no protection
		}
		switch _, err := r.Store.Stat(ctx, key); {
		case err == nil:
			locked = append(locked, class)
		case errors.Is(err, store.ErrNotFound):
			open = append(open, class)
		default:
			return nil, nil, err
		}
	}
	return locked, open, nil
}

// LockNote says what the result of Locks means.
func LockNote(locked, open []string) string {
	switch {
	case len(locked) == 0:
		return "none: whoever gets into this machine can delete its backups"
	case len(open) > 0:
		return "protected: " + strings.Join(locked, ", ") + "; not protected: " + strings.Join(open, ", ")
	}
	return "protected: " + strings.Join(locked, ", ") + ". The test can't see for how long"
}

// Notify sends a test message.
func Notify(ctx context.Context, n *notify.Notifier) error {
	if len(n.Channels()) == 0 {
		return errors.New("no channel is configured")
	}
	host, _ := os.Hostname()
	return n.Send(ctx, notify.Message{Host: host, Status: "test", Text: "pgstash on " + host + "\nThis is a test. Problems with backups will be reported here.", Time: time.Now()})
}
