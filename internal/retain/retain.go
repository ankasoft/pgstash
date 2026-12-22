// Package retain decides which backups are no longer needed, and deletes them.
package retain

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"time"

	"github.com/ankasoft/pgstash/internal/repo"
)

// Policy says how long the backups of each class are kept.
type Policy map[string]time.Duration

const day = 24 * time.Hour

// Grace is added to every retention time, because bucket locks may last a little
// longer than the rule says.
const Grace = day

// Nothing is deleted while no new backups arrive: the old ones are then the only
// ones. It also takes a while after a long break. The server may have been set up
// again in between, and the first backups may be of an empty database.
const (
	quietPhysical = 3 * day
	quietDumps    = 10 * day // they may be weekly
	longBreak     = 10 * day
	settle        = 7 * day
)

// orphanAge is how long nothing must have arrived at a location without a
// manifest before it is removed. It has to be longer than one object takes.
const orphanAge = 3 * day

// lockSlack is how much longer than the retention time storage may refuse to
// delete something before that needs attention.
const lockSlack = 3 * day

// Plan returns the backups to delete. A backup is always deleted before those it
// depends on. Pinned backups are being restored.
//
// All ages come from the storage service's clock. Its time is taken from the
// newest object, so nothing expires while nothing arrives. held says why some
// backups are kept although they expired.
func Plan(s *repo.Scan, p Policy, pinned map[string]bool) (out []*repo.Manifest, held []string, err error) {
	if s.Unread {
		return nil, nil, unread(s)
	}
	all := append(slices.Clone(s.Usable), s.Broken...)
	byID := map[string]*repo.Manifest{}
	for _, m := range all {
		byID[m.ID] = m
	}
	needed := map[string]bool{}
	var need func(m *repo.Manifest)
	need = func(m *repo.Manifest) {
		if needed[m.ID] {
			return
		}
		needed[m.ID] = true
		for _, a := range m.Ancestors {
			if byID[a.ID] != nil { // a broken manifest may name only some of them
				need(byID[a.ID])
			}
		}
	}
	// Whatever the age, the newest of each class stays.
	newest := map[string]*repo.Manifest{}
	for _, m := range s.Usable {
		newest[m.Class] = m
	}
	for _, m := range newest {
		need(m)
	}
	hold := map[bool]bool{} // by whether it is a dump
	for _, dump := range []bool{false, true} {
		if why := unsettled(s, dump); why != "" {
			hold[dump] = true
			held = append(held, why)
		}
	}
	for _, m := range all {
		if hold[m.Class == repo.ClassDump] || pinned[m.ID] || !expired(s, p, m.Ref(), Grace) {
			need(m)
		}
	}
	out = slices.DeleteFunc(all, func(m *repo.Manifest) bool { return needed[m.ID] })
	// Whatever depends on a backup has a longer chain than the backup itself.
	sort.Slice(out, func(i, j int) bool {
		if a, b := len(out[i].Ancestors), len(out[j].Ancestors); a != b {
			return a > b
		}
		return out[i].ID < out[j].ID
	})
	return out, held, nil
}

// unsettled says why no physical backups, or no dumps, can be deleted for now.
func unsettled(s *repo.Scan, dump bool) string {
	what, quiet := "backups", quietPhysical
	if dump {
		what, quiet = "dumps", quietDumps
	}
	var times []time.Time
	for _, m := range s.Usable {
		if (m.Class == repo.ClassDump) == dump {
			times = append(times, s.Stored[m.Ref()])
		}
	}
	if len(times) == 0 {
		return ""
	}
	slices.SortFunc(times, func(a, b time.Time) int { return b.Compare(a) }) // newest first
	if s.Clock.Sub(times[0]) > quiet {
		return "old " + what + " are kept, because no new one arrived lately"
	}
	for i, t := range times[1:] {
		if s.Clock.Sub(times[i]) >= settle {
			break
		}
		if times[i].Sub(t) > longBreak {
			return "old " + what + " are kept for some days, because new ones arrive again only since " + times[i].Local().Format("2006-01-02 15:04")
		}
	}
	return ""
}

func expired(s *repo.Scan, p Policy, ref repo.Ref, extra time.Duration) bool {
	keep := p[ref.Class]
	return keep > 0 && s.Clock.Sub(s.Stored[ref]) > keep+extra
}

func unread(s *repo.Scan) error {
	err := errors.New("old backups were not deleted, because a manifest can't be read. It may need any of the other backups")
	for _, b := range s.Bad {
		err = fmt.Errorf("%w; %s: %w", err, b.Key, b.Err)
	}
	return err
}

// Result counts what Apply did.
type Result struct {
	Deleted, Refused, Unpublished int
	Bytes                         int64
}

// Apply deletes expired backups and the remains of failed uploads. The caller
// holds the server's lock; active are the uploads in progress.
//
// Storage refuses to delete locked objects. That is what the lock is for, so it
// is not an error unless it goes on for too long: the next run tries again.
func Apply(ctx context.Context, r *repo.Repo, server string, p Policy, active []string, dryRun bool, log *slog.Logger) (res Result, err error) {
	s, err := r.Scan(ctx, server)
	if err != nil {
		return res, err
	}
	if s.Clock.IsZero() && len(s.Stored)+len(s.Usable)+len(s.Bad)+len(s.Unpublished()) > 0 {
		return res, errors.New("old backups can't be deleted, because storage doesn't say when its objects were stored")
	}
	pinned, oldPins, err := r.Pinned(ctx, server, s.Clock)
	if err != nil {
		return res, err
	}
	overdue := 0
	// remove returns false if the location may still hold something.
	remove := func(ref repo.Ref, what string) (bool, error) {
		if !dryRun {
			if err := r.Delete(ctx, s, ref); err != nil {
				if ctx.Err() != nil {
					return false, ctx.Err()
				}
				res.Refused++
				if expired(s, p, ref, Grace+lockSlack) {
					overdue++
				}
				log.Info("storage did not delete "+what+", probably because of a lock", "class", ref.Class, "id", ref.ID, "error", err)
				return false, nil
			}
		}
		log.Info(verb(dryRun)+" "+what, "class", ref.Class, "id", ref.ID)
		return true, nil
	}

	// Also when nothing else may be deleted, or failing uploads would fill up
	// storage.
	for _, ref := range s.Unpublished() {
		if s.Clock.Sub(s.Stored[ref]) <= orphanAge || slices.Contains(active, ref.ID) {
			continue
		}
		ok, err := remove(ref, "the remains of a failed upload")
		if err != nil {
			return res, err
		}
		if ok {
			res.Unpublished++
		}
	}
	if !dryRun {
		for _, o := range oldPins {
			r.Store.Delete(ctx, o.Key)
		}
	}

	out, held, err := Plan(s, p, pinned)
	if err != nil {
		return res, err
	}
	for _, why := range held {
		log.Warn(why)
	}
	blocked := map[string]bool{}
	for _, m := range out {
		if blocked[m.ID] {
			continue
		}
		// A restore may have started in the meantime.
		if !dryRun {
			if pinned, _, err = r.Pinned(ctx, server, s.Clock); err != nil {
				return res, err
			}
		}
		for _, x := range s.Usable {
			if pinned[x.ID] {
				blocked[x.ID] = true
				for _, a := range x.Ancestors {
					blocked[a.ID] = true
				}
			}
		}
		if blocked[m.ID] {
			continue
		}
		ok, err := remove(m.Ref(), "an expired backup")
		if err != nil {
			return res, err
		}
		if !ok {
			// It may still be there, so it still needs its chain.
			for _, a := range m.Ancestors {
				blocked[a.ID] = true
			}
			continue
		}
		res.Deleted++
		res.Bytes += m.StoredBytes()
	}
	if overdue > 0 {
		return res, fmt.Errorf("storage still refuses to delete %d backup(s) that expired days ago. Check that the access key may delete, and that no bucket lock lasts longer than the backups are kept", overdue)
	}
	return res, nil
}

func verb(dryRun bool) string {
	if dryRun {
		return "would delete"
	}
	return "deleted"
}
