package backup

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ankasoft/pgstash/internal/pg"
	"github.com/ankasoft/pgstash/internal/repo"
)

// maxParentAge matches PostgreSQL's default for keeping WAL summaries.
const maxParentAge = 10 * 24 * time.Hour

// parentsDir holds PostgreSQL's manifests of the backups that may become
// parents. The server can't read them back from storage, because it has no
// private key.
const parentsDir = "parents"

const parentSuffix = ".backup_manifest"

func parentFile(dir, id string) string { return filepath.Join(dir, parentsDir, id+parentSuffix) }

// parentClasses lists what an incremental backup of a class may build on.
var parentClasses = map[string][]string{
	repo.ClassDaily:    {repo.ClassFull},
	repo.ClassHourly4:  {repo.ClassFull, repo.ClassDaily},
	repo.ClassFrequent: repo.Classes,
}

// NoParentError means that an incremental backup is impossible for now.
type NoParentError struct {
	Class, Reason string
}

func (e *NoParentError) Error() string {
	return fmt.Sprintf("a %s backup is not possible, a full backup is needed first: %s", e.Class, e.Reason)
}

// root returns the ID of the full backup that m builds on.
func root(m *repo.Manifest) string {
	if len(m.Ancestors) > 0 {
		return m.Ancestors[0].ID
	}
	return m.ID
}

// chooseParent picks the newest published backup that a new one can build on. A
// new full backup comes first, even if smaller ones on top of the old one were
// taken while it was being uploaded.
func chooseParent(dir, class string, ms []*repo.Manifest, i *pg.Info, server string, keys []string, now time.Time) (*repo.Manifest, error) {
	if !i.SummarizeWAL {
		return nil, errors.New("incremental backups need summarize_wal = on in postgresql.conf; no restart is needed. Then take a full backup")
	}
	marks := marked(i.Slots, server)
	ms = slices.Clone(ms)
	order := map[string]int{}
	for i, m := range ms {
		order[m.ID] = i
	}
	slices.SortStableFunc(ms, func(a, b *repo.Manifest) int { return order[root(a)] - order[root(b)] })
	reason := "there is none yet"
	first := true
	for _, m := range slices.Backward(ms) {
		if !slices.Contains(parentClasses[class], m.Class) {
			continue
		}
		err := usableParent(dir, m, i, marks, now)
		if err == nil && !oneKeyOpens(m, ms, keys) {
			err = errors.New("the public keys were replaced since then, so nobody could open both with one private key")
		}
		if err == nil {
			return m, nil
		}
		if first { // the newest one is what the user expects to be used
			reason, first = fmt.Sprintf("%s backup %s can't be used, %v", m.Class, m.ID, err), false
		}
	}
	return nil, &NoParentError{class, reason}
}

// oneKeyOpens reports whether the private key of one of the current public keys is
// enough for m and everything it builds on.
func oneKeyOpens(m *repo.Manifest, all []*repo.Manifest, keys []string) bool {
	needed := map[string]bool{m.ID: true}
	for _, a := range m.Ancestors {
		needed[a.ID] = true
	}
	return slices.ContainsFunc(keys, func(k string) bool {
		same := func(r string) bool { return strings.TrimSpace(r) == strings.TrimSpace(k) }
		return !slices.ContainsFunc(all, func(x *repo.Manifest) bool {
			return needed[x.ID] && !slices.ContainsFunc(x.Encryption.Recipients, same)
		})
	})
}

func usableParent(dir string, m *repo.Manifest, i *pg.Info, marks map[string]bool, now time.Time) error {
	p := m.Postgres
	switch {
	case p.SystemIdentifier != i.SystemIdentifier:
		return errors.New("it is from another database cluster")
	case p.Major() != i.VersionNum/10000:
		return errors.New("it is from another PostgreSQL version")
	case p.Timeline != i.Timeline:
		return errors.New("the server is on a new timeline since then")
	case p.DataChecksums != i.DataChecksums:
		return errors.New("page checksums were switched on or off since then")
	case !marks[markOf(m.ID)]:
		return errors.New("the server has no record of it. It may have been restored or rolled back since then")
	case now.Sub(m.StartedAt) > maxParentAge:
		return errors.New("it is more than 10 days old")
	case len(m.Ancestors)+2 > repo.MaxChain:
		return errors.New("its chain has reached the maximum length")
	}
	if i.SummariesFrom != "" {
		from, err1 := repo.ParseLSN(i.SummariesFrom)
		start, err2 := repo.ParseLSN(p.StartLSN)
		if err := errors.Join(err1, err2); err != nil {
			return err
		}
		if from > start {
			return errors.New("the server no longer has all WAL summaries since then")
		}
	}
	current, err1 := repo.ParseLSN(i.CurrentLSN)
	end, err2 := repo.ParseLSN(p.EndLSN)
	if err := errors.Join(err1, err2); err != nil {
		return err
	}
	if current < end {
		return errors.New("the server has been rolled back since then")
	}
	sum, err := hashFile(parentFile(dir, m.ID))
	if errors.Is(err, fs.ErrNotExist) {
		return errors.New("its backup_manifest is not on this machine")
	}
	if err != nil {
		return err
	}
	if sum != p.ManifestSHA256 {
		return errors.New("the local copy of its backup_manifest is damaged")
	}
	return nil
}

func hashFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// pruneParents removes the local manifests of backups that can no longer be
// chosen.
func pruneParents(dir string, keep []*repo.Manifest) error {
	es, err := os.ReadDir(filepath.Join(dir, parentsDir))
	if err != nil {
		return err
	}
	for _, e := range es {
		id, ok := strings.CutSuffix(e.Name(), parentSuffix)
		if !ok || !repo.ValidID(id) || slices.ContainsFunc(keep, func(m *repo.Manifest) bool { return m.ID == id }) {
			continue
		}
		if err := os.Remove(parentFile(dir, id)); err != nil {
			return err
		}
	}
	return nil
}
