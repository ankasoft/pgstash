package retain

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"filippo.io/age"

	"github.com/ankasoft/pgstash/internal/repo"
	"github.com/ankasoft/pgstash/internal/store"
)

var (
	policy = Policy{repo.ClassFull: 40 * day, repo.ClassDaily: 28 * day, repo.ClassHourly4: 7 * day, repo.ClassFrequent: 2 * day, repo.ClassDump: 7 * day}
	epoch  = time.Date(2026, 1, 4, 3, 0, 0, 0, time.UTC) // a Sunday
	quiet  = slog.New(slog.DiscardHandler)
)

func backup(class string, at time.Time, parent *repo.Manifest) *repo.Manifest {
	m := &repo.Manifest{ID: repo.NewID(at), Server: "prod", Class: class, StartedAt: at, EndedAt: at, UploadedAt: at}
	if parent != nil {
		m.Ancestors = append(slices.Clone(parent.Ancestors), parent.Ref())
	}
	return m
}

// simulate takes backups on the normal schedule. fail says which ones fail.
func simulate(days int, fail func(class string) bool) []*repo.Manifest {
	var ms []*repo.Manifest
	last := map[string]*repo.Manifest{}
	newest := func(classes ...string) (out *repo.Manifest) {
		for _, c := range classes {
			if m := last[c]; m != nil && (out == nil || m.ID > out.ID) {
				out = m
			}
		}
		return out
	}
	for i := range days * 48 {
		at := epoch.Add(time.Duration(i) * 30 * time.Minute)
		class, parent := repo.ClassFrequent, newest(repo.Classes...)
		switch {
		case i%(7*48) == 0:
			class, parent = repo.ClassFull, nil
		case i%48 == 0:
			class, parent = repo.ClassDaily, newest(repo.ClassFull)
		case i%8 == 0:
			class, parent = repo.ClassHourly4, newest(repo.ClassFull, repo.ClassDaily)
		}
		if class != repo.ClassFull && (parent == nil || len(parent.Ancestors)+2 > repo.MaxChain) || fail(class) {
			continue
		}
		m := backup(class, at, parent)
		last[class] = m
		ms = append(ms, m)
	}
	return ms
}

// scan pretends that storage received every backup at the time it was uploaded.
func scan(now time.Time, ms []*repo.Manifest) *repo.Scan {
	s := &repo.Scan{Usable: ms, Clock: now, Stored: map[repo.Ref]time.Time{}}
	for _, m := range ms {
		s.Stored[m.Ref()] = m.UploadedAt
	}
	return s
}

func check(t *testing.T, ms, deleted []*repo.Manifest) []*repo.Manifest {
	t.Helper()
	gone := map[string]bool{}
	for i, d := range deleted {
		gone[d.ID] = true
		for _, later := range deleted[i+1:] { // dependents go first
			if slices.Contains(later.Ancestors, d.Ref()) {
				t.Fatalf("%s is deleted before %s, which needs it", d.ID, later.ID)
			}
		}
	}
	var left []*repo.Manifest
	for _, m := range ms {
		if gone[m.ID] {
			continue
		}
		left = append(left, m)
		for _, a := range m.Ancestors {
			if gone[a.ID] {
				t.Fatalf("%s %s survives without %s %s", m.Class, m.ID, a.Class, a.ID)
			}
		}
	}
	return left
}

func TestPlan(t *testing.T) {
	never := func(string) bool { return false }
	ms := simulate(100, never)
	now := epoch.Add(100 * day)
	del, _, err := Plan(scan(now, ms), policy, nil)
	if err != nil {
		t.Fatal(err)
	}
	left := check(t, ms, del)
	count := map[string]int{}
	for _, m := range left {
		count[m.Class]++
	}
	t.Log(count)
	// One day of grace each, and what others still need.
	if count[repo.ClassFull] < 6 || count[repo.ClassFull] > 7 || count[repo.ClassDaily] < 24 || count[repo.ClassDaily] > 27 ||
		count[repo.ClassHourly4] < 40 || count[repo.ClassHourly4] > 41 || count[repo.ClassFrequent] < 124 || count[repo.ClassFrequent] > 127 {
		t.Errorf("unexpected number of backups: %v", count)
	}
	for _, m := range del {
		if age := now.Sub(m.EndedAt); age <= policy[m.Class]+Grace {
			t.Errorf("%s deleted after %s", m.Class, age)
		}
	}
	// It is stable: nothing more to delete right away.
	if again, _, err := Plan(scan(now, left), policy, nil); err != nil || len(again) > 0 {
		t.Errorf("the second run deletes %d more, %v", len(again), err)
	}
}

func TestPlanWithRandomFailures(t *testing.T) {
	for seed := range uint64(40) {
		rnd := rand.New(rand.NewPCG(seed, 1))
		rate := rnd.Float64() * 0.9
		ms := simulate(70, func(string) bool { return rnd.Float64() < rate })
		if len(ms) == 0 {
			continue
		}
		left := ms
		for now := epoch.Add(60 * day); now.Before(epoch.Add(70 * day)); now = now.Add(7 * time.Hour) {
			var known []*repo.Manifest
			for _, m := range left {
				if m.EndedAt.Before(now) {
					known = append(known, m)
				}
			}
			del, _, err := Plan(scan(now, known), policy, nil)
			if err != nil {
				continue
			}
			left = check(t, left, del)
		}
	}
}

func TestPlanNeverEmptiesStorage(t *testing.T) {
	ms := simulate(10, func(string) bool { return false })
	last := ms[len(ms)-1]
	// Nothing has arrived for years but failed uploads.
	if del, held, err := Plan(scan(epoch.Add(5000*day), ms), policy, nil); len(held) != 1 || len(del) > 0 || err != nil {
		t.Errorf("deleted %d backups although none arrived lately: %v, %v", len(del), held, err)
	}
	// The server was set up again, and is empty so far. Its first backups must
	// not push out the old ones before someone had time to restore them.
	all := slices.Clone(ms)
	for i := range 10 {
		now := epoch.Add(time.Duration(60+i) * day)
		all = append(all, backup(repo.ClassFull, now, nil))
		del, held, err := Plan(scan(now, all), policy, nil)
		if err != nil || (len(del) == 0) != (i < 7) || (len(held) == 1) != (i < 7) {
			t.Errorf("day %d after a long break: deletes %d, %v, %v", i, len(del), held, err)
		}
		check(t, all, del)
	}
	soon := scan(epoch.Add(12*day), ms)
	del, _, err := Plan(soon, policy, nil)
	if err != nil || len(del) == 0 {
		t.Fatalf("this test needs something to delete: %v", err)
	}
	// Someone is restoring one of them.
	again, _, err := Plan(soon, policy, map[string]bool{del[0].ID: true})
	if err != nil || len(again) >= len(del) || !slices.Contains(check(t, ms, again), del[0]) {
		t.Errorf("a backup that is being restored would be deleted: %v", err)
	}
	// A manifest from a newer version may need any backup.
	soon.Unread, soon.Bad = true, []repo.BadBackup{{Key: "the/key", Err: errors.New("the reason")}}
	if del, _, err := Plan(soon, policy, nil); err == nil || len(del) > 0 || !strings.Contains(err.Error(), "the/key: the reason") {
		t.Errorf("deleted backups without knowing all manifests: %v", err)
	}
	// Physical backups have failed for two months while dumps went on.
	dumps := append(slices.Clone(ms), backup(repo.ClassDump, epoch.Add(70*day), nil))
	del, _, err = Plan(scan(epoch.Add(70*day), dumps), policy, nil)
	if err != nil {
		t.Fatal(err)
	}
	if left := check(t, dumps, del); !slices.Contains(left, last) || len(del) > 0 {
		t.Errorf("%d physical backups are gone", len(del))
	}
	// A broken manifest that names only part of a chain.
	broken := backup(repo.ClassFrequent, epoch.Add(12*day), nil)
	i := slices.IndexFunc(ms, func(m *repo.Manifest) bool { return m.Class == repo.ClassFrequent && len(m.Ancestors) > 3 })
	broken.Ancestors = []repo.Ref{ms[i].Ancestors[0], ms[i].Ref()}
	odd := scan(epoch.Add(12*day), ms)
	odd.Broken = []*repo.Manifest{broken}
	odd.Stored[broken.Ref()] = odd.Clock
	if del, _, err = Plan(odd, policy, nil); err != nil || !slices.Contains(check(t, ms, del), ms[i]) {
		t.Errorf("broken manifest: %v", err)
	}
}

func TestWeeklyDumps(t *testing.T) {
	var ms []*repo.Manifest
	for i := range 10 {
		ms = append(ms, backup(repo.ClassDump, epoch.Add(time.Duration(i)*7*day), nil))
	}
	for d := range 6 {
		del, held, err := Plan(scan(epoch.Add(time.Duration(63+d)*day), ms), policy, nil)
		if err != nil || len(held) > 0 || len(del) < 8 || len(del) > 9 {
			t.Errorf("day %d: deletes %d, %v, %v", d, len(del), held, err)
		}
	}
}

// lockedStore refuses to delete some keys, like a bucket lock.
type lockedStore struct {
	store.Store
	locked func(key string) bool
	log    []string
}

func (l *lockedStore) Delete(ctx context.Context, key string) error {
	if l.locked(key) {
		return errors.New("locked")
	}
	l.log = append(l.log, key)
	return l.Store.Delete(ctx, key)
}

type bucket struct {
	*testing.T
	lockedStore
	mem *store.Memory
	r   *repo.Repo
	p   Policy
	key *age.X25519Identity
}

func newBucket(t *testing.T) *bucket {
	b := &bucket{T: t, mem: store.NewMemory(), p: policy}
	b.lockedStore = lockedStore{Store: b.mem, locked: func(string) bool { return false }}
	b.r = &repo.Repo{Store: &b.lockedStore, Prefix: "p/", CacheDir: t.TempDir()}
	b.key, _ = age.GenerateX25519Identity()
	return b
}

// publish stores a backup. The store's clock says that it is as old as the
// backup claims, the machine's clock may be off.
func (b *bucket) publish(m *repo.Manifest) *repo.Manifest {
	b.Helper()
	b.mem.Now = func() time.Time { return m.EndedAt }
	m.Encryption.Scheme = "age"
	m.Postgres = repo.Postgres{VersionNum: 180001, SystemIdentifier: "1", Timeline: 1, StartLSN: "0/1", EndLSN: "0/1"}
	w := b.r.NewWriter(m, []age.Recipient{b.key.Recipient()})
	if err := w.AddFile(b.Context(), "base.tar", strings.NewReader("x")); err != nil {
		b.Fatal(err)
	}
	if err := w.Publish(b.Context()); err != nil {
		b.Fatal(err)
	}
	return m
}

// steady publishes backups that are not expired, so that there is no long break.
func (b *bucket) steady(now time.Time) {
	b.Helper()
	for d := 35; d > 0; d -= 9 {
		b.publish(backup(repo.ClassFull, now.Add(-time.Duration(d)*day), nil))
	}
}

func (b *bucket) put(at time.Time, key string) {
	b.mem.Now = func() time.Time { return at }
	w, _ := b.mem.Create(b.Context(), key)
	io.WriteString(w, "x")
	w.Commit()
}

func (b *bucket) count() int { l, _ := b.mem.List(b.Context(), ""); return len(l) }

func (b *bucket) apply(dry bool, active ...string) (Result, error) {
	return Apply(b.Context(), b.r, "prod", b.p, active, dry, quiet)
}

func (b *bucket) mustApply(dry bool, active ...string) Result {
	b.Helper()
	res, err := b.apply(dry, active...)
	if err != nil {
		b.Fatal(err)
	}
	return res
}

func TestApply(t *testing.T) {
	b := newBucket(t)
	now := time.Now().UTC().Truncate(time.Second)
	old := b.publish(backup(repo.ClassFull, now.Add(-42*day), nil))
	oldDaily := b.publish(backup(repo.ClassDaily, now.Add(-41*day), old))
	b.steady(now)
	full := b.publish(backup(repo.ClassFull, now.Add(-5*day), nil))
	daily := b.publish(backup(repo.ClassDaily, now.Add(-day), full))
	b.publish(backup(repo.ClassFrequent, now, daily))
	failed, running, recent := repo.NewID(now.Add(-4*day)), repo.NewID(now.Add(-4*day)), repo.NewID(now.Add(-9*day))
	b.put(now.Add(-4*day), "p/full/prod/"+failed+"/base.tar.age.00001")
	b.put(now.Add(-4*day), "p/full/prod/"+running+"/base.tar.age.00001")
	b.put(now.Add(-9*day), "p/full/prod/"+recent+"/base.tar.age.00001")
	b.put(now.Add(-day), "p/full/prod/"+recent+"/base.tar.age.00002") // still growing
	b.put(now.Add(-9*day), "p/full/prod/notes.txt")
	b.put(now.Add(-9*day), "p/full/other/"+failed+"/base.tar.age.00001")
	before := b.count()
	if res := b.mustApply(true, running); res.Deleted != 2 || res.Unpublished != 1 || b.count() != before {
		t.Errorf("dry run: %+v, %d objects left of %d", res, b.count(), before)
	}
	// A locked child keeps its parent.
	b.locked = func(k string) bool { return strings.Contains(k, oldDaily.ID) }
	if res, err := b.apply(false, running); err == nil || !strings.Contains(err.Error(), "refuses") || res.Deleted != 0 || res.Refused != 1 || res.Unpublished != 1 || b.count() != before-1 {
		t.Errorf("locked long after it expired: %+v, %d objects, %v", res, b.count(), err)
	}
	b.locked, b.log = func(string) bool { return false }, nil
	if res := b.mustApply(false, running); res.Deleted != 2 || res.Refused != 0 || b.count() != before-5 {
		t.Errorf("%+v, %d objects", res, b.count())
	}
	if !strings.HasSuffix(b.log[0], oldDaily.ID+"/manifest.json") || !strings.HasSuffix(b.log[2], old.ID+"/manifest.json") {
		t.Errorf("wrong order: %v", b.log)
	}
	if ms, bad, err := b.r.List(t.Context(), "prod"); err != nil || len(ms) != 7 || len(bad) != 0 {
		t.Errorf("%d backups, bad %v, %v", len(ms), bad, err)
	}
}

func TestLocksMayLastALittleLonger(t *testing.T) {
	b := newBucket(t)
	now := time.Now().UTC()
	b.publish(backup(repo.ClassFull, now.Add(-42*day), nil))
	b.steady(now)
	b.publish(backup(repo.ClassFull, now, nil))
	b.locked = func(string) bool { return true }
	if res := b.mustApply(false); res.Refused != 1 || res.Deleted != 0 {
		t.Errorf("%+v", res)
	}
}

func TestWrongClockOnThisMachine(t *testing.T) {
	b := newBucket(t)
	now := time.Now().UTC()
	b.publish(backup(repo.ClassFull, now.Add(-8*day), nil))
	b.publish(backup(repo.ClassFull, now.Add(-day), nil))
	// The machine believes that it is 50 days later, storage does not.
	m := backup(repo.ClassFull, now.Add(50*day), nil)
	m.EndedAt = now
	b.publish(m)
	if res := b.mustApply(false); res.Deleted != 0 {
		t.Errorf("%+v", res)
	}
	// After the clock was put right, that backup must not count as the newest.
	last := b.publish(backup(repo.ClassFull, now.Add(time.Hour), nil))
	if ms, _, err := b.r.List(t.Context(), "prod"); err != nil || ms[len(ms)-1].ID != last.ID {
		t.Errorf("%s is not the newest one, %v", last.ID, err)
	}
}

func TestIncompleteBackupDoesNotReplaceAGoodOne(t *testing.T) {
	b := newBucket(t)
	now := time.Now().UTC()
	b.p = Policy{repo.ClassFull: day, repo.ClassDaily: day}
	good := b.publish(backup(repo.ClassFull, now.Add(-60*time.Hour), nil))
	bad := b.publish(backup(repo.ClassFull, now.Add(-day), nil))
	b.publish(backup(repo.ClassDaily, now, bad))
	b.publish(backup(repo.ClassDump, now, nil))
	b.mem.Delete(t.Context(), "p/full/prod/"+bad.ID+"/base.tar.age.00001")
	if res := b.mustApply(false); res.Deleted != 0 {
		t.Errorf("%+v", res)
	}
	ms, broken, err := b.r.List(t.Context(), "prod")
	if err != nil || len(ms) != 2 || ms[0].ID != good.ID || len(broken) != 2 || !strings.Contains(broken[0].Err.Error(), "missing from storage") {
		t.Errorf("%d backups, bad %v, %v", len(ms), broken, err)
	}
}

func TestRestoreAndPruneAtTheSameTime(t *testing.T) {
	b := newBucket(t)
	now := time.Now().UTC()
	full := b.publish(backup(repo.ClassFull, now.Add(-50*day), nil))
	daily := b.publish(backup(repo.ClassDaily, now.Add(-50*day), full))
	other := b.publish(backup(repo.ClassFull, now.Add(-49*day), nil))
	b.steady(now)
	b.publish(backup(repo.ClassFull, now, nil))
	b.publish(backup(repo.ClassDaily, now, full)) // so that daily is not the newest
	release, err := b.r.Pin(t.Context(), daily)
	if err != nil {
		t.Fatal(err)
	}
	if res := b.mustApply(false); res.Deleted != 1 || slices.ContainsFunc(b.log, func(k string) bool { return !strings.Contains(k, other.ID) }) {
		t.Errorf("%+v, deleted %v", res, b.log)
	}
	release()
	if res := b.mustApply(false); res.Deleted != 1 {
		t.Errorf("after the restore: %+v", res)
	}
	// The pin of a restore that died does not count forever.
	other = b.publish(backup(repo.ClassFull, now.Add(-49*day), nil))
	b.mem.Now = func() time.Time { return now.Add(-4 * day) }
	if _, err := b.r.Pin(t.Context(), other); err != nil {
		t.Fatal(err)
	}
	if res := b.mustApply(false); res.Deleted != 1 {
		t.Errorf("old pin: %+v", res)
	}
	if _, err := b.r.Pin(t.Context(), other); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("pinned a backup that is gone: %v", err)
	}
	if l, _ := b.mem.List(t.Context(), "p/restoring/"); len(l) != 0 {
		t.Errorf("pins are left: %v", l)
	}
}

// A restore that starts while old backups are being deleted.
func TestPinDuringPrune(t *testing.T) {
	b := newBucket(t)
	now := time.Now().UTC()
	first := b.publish(backup(repo.ClassFull, now.Add(-50*day), nil))
	second := b.publish(backup(repo.ClassFull, now.Add(-49*day), nil))
	b.steady(now)
	b.publish(backup(repo.ClassFull, now, nil))
	b.locked = func(k string) bool {
		if strings.Contains(k, first.ID+"/manifest") {
			if _, err := b.r.Pin(t.Context(), second); err != nil {
				t.Error(err)
			}
		}
		return false
	}
	if res := b.mustApply(false); res.Deleted != 1 {
		t.Errorf("%+v", res)
	}
}

func TestFailedUploadsDoNotPileUp(t *testing.T) {
	b := newBucket(t)
	now := time.Now().UTC()
	b.publish(backup(repo.ClassFull, now.Add(-60*day), nil))
	b.publish(backup(repo.ClassFull, now.Add(-30*day), nil))
	for i := range 10 {
		at := now.Add(-time.Duration(i) * day)
		b.put(at, "p/full/prod/"+repo.NewID(at)+"/base.tar.age.00001")
	}
	if res := b.mustApply(false); res.Unpublished != 6 || res.Deleted != 0 {
		t.Errorf("%+v", res)
	}
}

func TestStorageWithoutTimes(t *testing.T) {
	b := newBucket(t)
	b.mem.Now = func() time.Time { return time.Time{} }
	w, _ := b.mem.Create(t.Context(), "p/full/prod/"+repo.NewID(time.Now())+"/base.tar.age.00001")
	w.Commit()
	if _, err := b.apply(false); err == nil {
		t.Error("nothing would ever be deleted, and nobody would know")
	}
	if _, err := newBucket(t).apply(false); err != nil {
		t.Errorf("empty storage: %v", err)
	}
}
