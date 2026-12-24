package repo

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"filippo.io/age"

	"github.com/ankasoft/pgstash/internal/crypt"
	"github.com/ankasoft/pgstash/internal/store"
)

type fixture struct {
	mem  *store.Memory
	repo *Repo
	m    *Manifest
	ids  []*age.X25519Identity
	data map[string][]byte

	deleted int
}

func newManifest() *Manifest {
	return &Manifest{ID: NewID(time.Now()), Server: "prod", Class: ClassFull, Encryption: Encryption{Scheme: "age"},
		Postgres: Postgres{VersionNum: 180001, SystemIdentifier: "1", Timeline: 1, StartLSN: "0/2000028", EndLSN: "0/2000120"}}
}

// newFixture publishes a backup whose first file spans several objects.
func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{mem: store.NewMemory(), m: newManifest(), data: map[string][]byte{}}
	f.repo = &Repo{Store: f.mem, Prefix: "p/", ObjectSize: 100_000, retryDelay: time.Microsecond}
	var to []age.Recipient
	for range 2 {
		id, err := age.GenerateX25519Identity()
		if err != nil {
			t.Fatal(err)
		}
		f.ids = append(f.ids, id)
		to = append(to, id.Recipient())
	}
	big := make([]byte, 350_000)
	rand.Read(big)
	f.data["base.tar.zst"], f.data["backup_manifest.zst"] = big, []byte("small")
	w := f.repo.NewWriter(f.m, to)
	for _, n := range []string{"base.tar.zst", "backup_manifest.zst"} {
		if err := w.AddFile(t.Context(), n, bytes.NewReader(f.data[n])); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Publish(t.Context()); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *fixture) read(ctx context.Context, name string, id age.Identity) ([]byte, error) {
	var out []byte
	err := f.repo.ReadFile(ctx, f.m, name, []age.Identity{id}, func(r io.Reader) (err error) {
		out, err = io.ReadAll(r)
		return err
	})
	return out, err
}

func (f *fixture) key(name string) string { return f.repo.dir(f.m.Class, f.m.Server, f.m.ID) + name }

func TestRoundTripWithEitherKey(t *testing.T) {
	f := newFixture(t)
	if n := len(f.m.File("base.tar.zst").Objects); n != 4 {
		t.Fatalf("got %d objects, want 4", n)
	}
	for _, id := range f.ids {
		for name, want := range f.data {
			got, err := f.read(t.Context(), name, id)
			if err != nil || !bytes.Equal(got, want) {
				t.Fatalf("%s: %v, equal=%v", name, err, bytes.Equal(got, want))
			}
		}
	}
	if err := f.repo.CheckObjects(t.Context(), f.m); err != nil {
		t.Fatal(err)
	}
	list, bad, err := f.repo.List(t.Context(), "prod")
	if err != nil || len(bad) != 0 || len(list) != 1 || list[0].ID != f.m.ID {
		t.Fatalf("list: %v %v %v", list, bad, err)
	}
	if other, _, _ := f.repo.List(t.Context(), "pro"); len(other) != 0 {
		t.Fatal("a server name that is a prefix of another must not match")
	}
}

func TestDamageIsDetected(t *testing.T) {
	flip := func(at int) func([]byte) []byte {
		return func(b []byte) []byte { b[(at+len(b))%len(b)] ^= 1; return b }
	}
	for name, c := range map[string]struct {
		object string
		change func([]byte) []byte
		want   string
	}{
		"header":        {"base.tar.zst.age.00001", flip(30), "damaged"},
		"middle":        {"base.tar.zst.age.00002", flip(500), "age"},
		"last byte":     {"base.tar.zst.age.00004", flip(-1), "damaged"},
		"short object":  {"base.tar.zst.age.00002", func(b []byte) []byte { return b[:len(b)-1] }, "only"},
		"empty object":  {"base.tar.zst.age.00003", func(b []byte) []byte { return nil }, "only"},
		"foreign bytes": {"base.tar.zst.age.00001", func(b []byte) []byte { return make([]byte, len(b)) }, "damaged"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.mem.Change(f.key(c.object), c.change)
			_, err := f.read(t.Context(), "base.tar.zst", f.ids[0])
			if err == nil {
				t.Fatal("damage was not detected")
			}
			if errors.Is(err, crypt.ErrWrongKey) {
				t.Fatalf("damage reported as a wrong key: %v", err)
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Logf("message: %v", err)
			}
		})
	}
}

func TestMissingObject(t *testing.T) {
	f := newFixture(t)
	f.mem.Delete(t.Context(), f.key("base.tar.zst.age.00003"))
	if _, err := f.read(t.Context(), "base.tar.zst", f.ids[0]); err == nil || !strings.Contains(err.Error(), "00003 is missing") {
		t.Fatalf("got %v", err)
	}
	if err := f.repo.CheckObjects(t.Context(), f.m); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("got %v", err)
	}
}

func TestWrongKey(t *testing.T) {
	f := newFixture(t)
	other, _ := age.GenerateX25519Identity()
	if _, err := f.read(t.Context(), "base.tar.zst", other); !errors.Is(err, crypt.ErrWrongKey) {
		t.Fatalf("got %v", err)
	}
}

// A reader that stops early must not hide damage after that point.
func TestEarlyStopStillVerifies(t *testing.T) {
	f := newFixture(t)
	f.mem.Change(f.key("base.tar.zst.age.00004"), func(b []byte) []byte { b[len(b)-1] ^= 1; return b })
	err := f.repo.ReadFile(t.Context(), f.m, "base.tar.zst", []age.Identity{f.ids[0]}, func(r io.Reader) error {
		_, err := io.ReadFull(r, make([]byte, 10))
		return err
	})
	if err == nil {
		t.Fatal("damage was not detected")
	}
}

func TestBrokenDownloadResumes(t *testing.T) {
	f := newFixture(t)
	opens := 0
	f.mem.FailRead = func(_ string, _ int64) (int64, error) {
		opens++
		if opens%10 == 0 {
			return 0, errors.New("connection reset")
		}
		return 7_000, errors.New("connection reset")
	}
	got, err := f.read(t.Context(), "base.tar.zst", f.ids[0])
	if err != nil || !bytes.Equal(got, f.data["base.tar.zst"]) {
		t.Fatalf("resume failed after %d opens: %v", opens, err)
	}
	f.mem.FailRead = func(string, int64) (int64, error) { return 0, errors.New("connection refused") }
	if _, err := f.read(t.Context(), "base.tar.zst", f.ids[0]); err == nil || !strings.Contains(err.Error(), "connection refused") {
		t.Fatalf("got %v", err)
	}
}

func TestFailedUploadIsNotPublished(t *testing.T) {
	f := newFixture(t)
	f.mem.FailWrite = func(key string) error {
		if strings.HasSuffix(key, "00002") {
			return errors.New("storage is down")
		}
		return nil
	}
	m := newManifest()
	w := f.repo.NewWriter(m, []age.Recipient{f.ids[0].Recipient()})
	if err := w.AddFile(t.Context(), "base.tar.zst", bytes.NewReader(f.data["base.tar.zst"])); err == nil {
		t.Fatal("expected an error")
	}
	if len(m.Files) != 0 {
		t.Fatal("a failed file must not be in the manifest")
	}
	if err := w.Publish(t.Context()); err == nil {
		t.Fatal("a backup without files must not be published")
	}
	if list, _, _ := f.repo.List(t.Context(), "prod"); len(list) != 1 {
		t.Fatalf("got %d backups, want only the earlier one", len(list))
	}
}

// A file that nobody needs can be missing, in every way.
func TestExtras(t *testing.T) {
	f := newFixture(t)
	publish := func() {
		t.Helper()
		f.m = newManifest()
		w := f.repo.NewWriter(f.m, []age.Recipient{f.ids[0].Recipient()})
		if err := w.AddFile(t.Context(), "base.tar.zst", strings.NewReader("data")); err != nil {
			t.Fatal(err)
		}
		w.AddExtra(t.Context(), "config.tar.zst", strings.NewReader("settings"))
		if err := w.Publish(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	usable := func(want int) {
		t.Helper()
		if list, bad, err := f.repo.List(t.Context(), "prod"); len(list) != want || len(bad) != 0 || err != nil {
			t.Errorf("%d backups, %v, %v", len(list), bad, err)
		}
		if err := f.repo.CheckObjects(t.Context(), f.m); err != nil {
			t.Error(err)
		}
	}
	publish()
	if got, err := f.read(t.Context(), "config.tar.zst", f.ids[0]); string(got) != "settings" || err != nil {
		t.Errorf("%q %v", got, err)
	}
	usable(2)
	f.mem.Delete(t.Context(), f.key("config.tar.zst.age.00001"))
	usable(2)
	f.mem.FailWrite = func(key string) error {
		if strings.Contains(key, "config") {
			return errors.New("refused")
		}
		return nil
	}
	publish()
	if f.m.File("config.tar.zst") != nil {
		t.Error("a file that was not stored is in the manifest")
	}
	usable(3)
}

func TestSourceErrorFailsFile(t *testing.T) {
	f := newFixture(t)
	w := f.repo.NewWriter(newManifest(), []age.Recipient{f.ids[0].Recipient()})
	src := io.MultiReader(strings.NewReader("data"), iotestErr{})
	if err := w.AddFile(t.Context(), "base.tar.zst", src); err == nil {
		t.Fatal("expected an error")
	}
}

type iotestErr struct{}

func (iotestErr) Read([]byte) (int, error) { return 0, errors.New("disk error") }

func TestBadManifests(t *testing.T) {
	f := newFixture(t)
	good := f.key(ManifestName)
	b, err := f.repo.readSmall(t.Context(), good)
	if err != nil {
		t.Fatal(err)
	}
	sub := func(old, new string) func([]byte) []byte {
		if !bytes.Contains(b, []byte(old)) {
			t.Fatalf("manifest does not contain %q", old)
		}
		return func(b []byte) []byte { return bytes.Replace(b, []byte(old), []byte(new), 1) }
	}
	for name, change := range map[string]func([]byte) []byte{
		"truncated":      func(b []byte) []byte { return b[:len(b)/2] },
		"newer format":   sub(`"format": 1`, `"format": 2`),
		"other location": sub(f.m.ID, "20200101T000000Z-aaaaaaaa"),
		"path in object": sub("base.tar.zst.age.00002", "../../x"),
		"missing object": sub("base.tar.zst.age.00001", "base.tar.zst.age.00002"),
		"unknown class":  sub(`"class": "full"`, `"class": "daily"`),
	} {
		t.Run(name, func(t *testing.T) {
			f.mem.Change(good, func([]byte) []byte { return change(bytes.Clone(b)) })
			list, bad, err := f.repo.List(t.Context(), "prod")
			if err != nil || len(list) != 0 || len(bad) != 1 {
				t.Fatalf("got %d backups, %d bad, %v", len(list), len(bad), err)
			}
			t.Log(bad[0].Err)
		})
	}
}

// child publishes an incremental backup on top of parent.
func (f *fixture) child(t *testing.T, parent *Manifest, class, lsn string, change func(*Manifest)) *Manifest {
	t.Helper()
	m := newManifest()
	m.Class, m.Ancestors = class, append(slices.Clone(parent.Ancestors), parent.Ref())
	m.Postgres.StartLSN, m.Postgres.EndLSN = lsn, lsn
	if change != nil {
		change(m)
	}
	w := f.repo.NewWriter(m, []age.Recipient{f.ids[0].Recipient()})
	if err := w.AddFile(t.Context(), "base.tar.zst", strings.NewReader("x")); err != nil {
		t.Fatal(err)
	}
	if err := w.Publish(t.Context()); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestChains(t *testing.T) {
	f := newFixture(t)
	d := f.child(t, f.m, ClassDaily, "0/3000028", nil)
	h := f.child(t, d, ClassHourly4, "0/4000028", nil)
	q := f.child(t, h, ClassFrequent, "0/5000028", nil)
	other := f.child(t, f.m, ClassDaily, "0/6000028", nil)
	f.child(t, d, ClassFrequent, "0/2500028", nil) // starts before its parent
	f.child(t, d, ClassFrequent, "0/7000028", func(m *Manifest) { m.Postgres.Timeline = 2 })
	f.child(t, d, ClassFrequent, "0/7000028", func(m *Manifest) { m.Postgres.SystemIdentifier = "2" })
	f.child(t, d, ClassFrequent, "0/7000028", func(m *Manifest) { m.Ancestors = m.Ancestors[:1]; m.Ancestors[0].ID = NewID(time.Now()) })

	ids := func(want ...*Manifest) []*Manifest {
		t.Helper()
		ms, bad, err := f.repo.List(t.Context(), "prod")
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]bool{}
		for _, m := range ms {
			got[m.ID] = true
		}
		for _, w := range want {
			if !got[w.ID] {
				t.Errorf("%s %s is not listed", w.Class, w.ID)
			}
		}
		if len(ms) != len(want) || len(ms)+len(bad) != 9-f.deleted {
			t.Errorf("got %d usable and %d bad backups, want %d usable", len(ms), len(bad), len(want))
		}
		return ms
	}
	ms := ids(f.m, d, h, q, other)
	chain, err := Chain(ms, q)
	if err != nil || len(chain) != 4 || chain[0].ID != f.m.ID || chain[1].ID != d.ID || chain[2].ID != h.ID || chain[3].ID != q.ID {
		t.Errorf("got %v, %v", chain, err)
	}
	// Without the daily backup, everything that builds on it is useless.
	if err := f.mem.Delete(t.Context(), f.repo.dir(d.Class, d.Server, d.ID)+ManifestName); err != nil {
		t.Fatal(err)
	}
	f.deleted++
	ids(f.m, other)
}

func TestInvalidChainsAreRejected(t *testing.T) {
	a := []Ref{{ClassFull, NewID(time.Now())}, {ClassDaily, NewID(time.Now())}}
	long := slices.Clone(a)
	for len(long) < MaxChain {
		long = append(long, Ref{ClassFrequent, NewID(time.Now())})
	}
	for name, c := range map[string]struct {
		class string
		a     []Ref
	}{
		"incremental without parent": {ClassDaily, nil},
		"full with parent":           {ClassFull, a},
		"does not start with full":   {ClassFrequent, a[1:]},
		"two full backups":           {ClassFrequent, []Ref{a[0], {ClassFull, NewID(time.Now())}}},
		"same backup twice":          {ClassFrequent, []Ref{a[0], a[1], a[1]}},
		"unsafe ID":                  {ClassFrequent, []Ref{{ClassFull, "../x"}}},
		"too long":                   {ClassFrequent, long},
	} {
		m := newManifest()
		m.Class, m.Ancestors = c.class, c.a
		if err := m.validateChain(); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	m := newManifest()
	m.Class, m.Ancestors = ClassFrequent, long[:MaxChain-1]
	if err := m.validateChain(); err != nil {
		t.Error(err)
	}
}

// A full backup that began first and ended last has the newest data.
func TestOrder(t *testing.T) {
	f := newFixture(t)
	now := time.Now().UTC().Truncate(time.Second)
	at := func(began, ended time.Duration) func(*Manifest) {
		return func(m *Manifest) {
			m.ID, m.StartedAt, m.EndedAt = NewID(now.Add(-began)), now.Add(-began), now.Add(-ended)
		}
	}
	during := f.child(t, f.m, ClassFrequent, "0/3000028", at(3*time.Hour, 3*time.Hour))
	long := f.child(t, f.m, ClassDaily, "0/3000028", at(4*time.Hour, 2*time.Hour))
	after := f.child(t, f.m, ClassFrequent, "0/4000028", at(time.Hour, time.Hour))
	s, err := f.repo.Scan(t.Context(), "prod")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, m := range s.Usable {
		if m.ID != f.m.ID {
			got = append(got, m.ID)
		}
	}
	if want := []string{during.ID, long.ID, after.ID}; !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	// Nobody knows when an unreadable one ended. It may be the newest.
	unknown := Ref{Class: ClassFull, ID: NewID(now.Add(-5 * time.Hour))}
	s.Stored[unknown] = now.Add(-time.Hour - 20*time.Second) // the clocks differ a bit
	if s.Compare(unknown, after.Ref()) <= 0 {
		t.Error("an unreadable backup may be newer")
	}
}
