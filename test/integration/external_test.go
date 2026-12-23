//go:build integration

package integration

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ankasoft/pgstash/internal/repo"
	"github.com/ankasoft/pgstash/internal/store"
)

// These tests run against a real service such as Cloudflare R2. They are
// skipped unless these variables are set:
//
//	PGSTASH_TEST_ENDPOINT, PGSTASH_TEST_BUCKET, PGSTASH_TEST_ACCESS_KEY_ID,
//	PGSTASH_TEST_SECRET_ACCESS_KEY
//	PGSTASH_TEST_LOCKED_PREFIX  optional: a prefix with a bucket lock rule
//
// Use a bucket made for testing. Everything outside the locked prefix is
// deleted afterwards.
func external(t *testing.T) store.S3Config {
	t.Helper()
	c := store.S3Config{
		Endpoint: os.Getenv("PGSTASH_TEST_ENDPOINT"), Region: "auto", Bucket: os.Getenv("PGSTASH_TEST_BUCKET"),
		AccessKeyID: os.Getenv("PGSTASH_TEST_ACCESS_KEY_ID"), SecretAccessKey: os.Getenv("PGSTASH_TEST_SECRET_ACCESS_KEY"), MaxAttempts: 5,
	}
	if c.Endpoint == "" || c.Bucket == "" || c.AccessKeyID == "" || c.SecretAccessKey == "" {
		t.Skip("no external storage configured")
	}
	return c
}

func put(t *testing.T, st store.Store, key string, b []byte) error {
	t.Helper()
	w, err := st.Create(context.Background(), key)
	if err != nil {
		return err
	}
	if _, err := w.Write(b); err != nil {
		w.Abort()
		return err
	}
	if err := w.Commit(); err != nil {
		w.Abort()
		return err
	}
	return nil
}

func get(t *testing.T, st store.Store, key string, off int64) []byte {
	t.Helper()
	rc, err := st.Open(context.Background(), key, off)
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	b, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// losingProxy passes requests on, but drops the reply to the first request
// that finishes an object. The SDK then sends the request again.
func losingProxy(t *testing.T, c store.S3Config) *store.S3 {
	t.Helper()
	target, err := url.Parse(c.Endpoint)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	seen := map[string]bool{}
	rp := &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) { r.SetURL(target); r.Out.Host = r.In.Host }}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		finishes := r.Method == "PUT" && !r.URL.Query().Has("partNumber") || r.Method == "POST" && r.URL.Query().Has("uploadId")
		mu.Lock()
		drop := finishes && !seen[r.URL.Path]
		seen[r.URL.Path] = seen[r.URL.Path] || finishes
		mu.Unlock()
		if !drop {
			rp.ServeHTTP(w, r)
			return
		}
		rec := httptest.NewRecorder()
		rp.ServeHTTP(rec, r)
		t.Logf("dropped the reply to %s: status %d", r.Method, rec.Code)
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			conn.Close()
		}
	}))
	srv.Start()
	t.Cleanup(srv.Close)
	// Requests are signed for the real host and sent to the proxy.
	return store.NewS3Via(c, strings.TrimPrefix(srv.URL, "http://"))
}

func TestExternalObjects(t *testing.T) {
	t.Parallel()
	c := external(t)
	st, ctx := store.NewS3(c), context.Background()
	prefix := "objects-" + repo.NewID(time.Now()) + "/"
	t.Cleanup(func() { emptyPrefix(t, st, prefix) })
	data := make([]byte, 33<<20)
	rand.Read(data)
	for name, size := range map[string]int{"small": 10, "one-part": 16 << 20, "multipart": len(data)} {
		if err := put(t, st, prefix+name, data[:size]); err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		off := size / 2
		if got := get(t, st, prefix+name, int64(off)); !bytes.Equal(got, data[off:size]) {
			t.Errorf("%s came back changed", name)
		}
	}
	w, _ := st.Create(ctx, prefix+"aborted")
	if _, err := w.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := w.Abort(); err != nil {
		t.Errorf("abort: %v", err)
	}
	if _, err := st.Stat(ctx, prefix+"aborted"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("aborted upload: %v", err)
	}
	lossy := losingProxy(t, c)
	for name, size := range map[string]int{"lost-small": 100, "lost-large": 17 << 20} {
		if err := put(t, lossy, prefix+name, data[:size]); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	bad := c
	bad.SecretAccessKey, bad.MaxAttempts = strings.Repeat("0", len(c.SecretAccessKey)), 2
	if err := (&repo.Repo{Store: store.NewS3(bad)}).Reachable(ctx); err == nil {
		t.Error("wrong credentials were not noticed")
	}
}

func TestExternalLock(t *testing.T) {
	t.Parallel()
	c := external(t)
	prefix := os.Getenv("PGSTASH_TEST_LOCKED_PREFIX")
	if prefix == "" {
		t.Skip("no locked prefix configured")
	}
	prefix += repo.NewID(time.Now()) + "/"
	st, ctx := store.NewS3(c), context.Background()
	t.Cleanup(func() { // possible only if the lock doesn't work
		for _, k := range []string{"a", "aborted", "lost-small", "lost-large"} {
			st.Delete(ctx, prefix+k)
		}
	})
	first, large := []byte("first"), make([]byte, 16<<20+1)
	if err := put(t, st, prefix+"a", first); err != nil {
		t.Fatal(err)
	}
	if err := st.Delete(ctx, prefix+"a"); err == nil {
		t.Error("a locked object could be deleted")
	} else {
		t.Logf("delete: %v", err)
	}
	for name, b := range map[string][]byte{"overwrite": []byte("other text"), "large overwrite": large} {
		if err := put(t, st, prefix+"a", b); err == nil {
			t.Errorf("%s: a locked object was replaced", name)
		} else {
			t.Logf("%s: %v", name, err)
		}
	}
	if got := get(t, st, prefix+"a", 0); !bytes.Equal(got, first) {
		t.Error("the locked object changed")
	}
	// R2 doesn't let a failed backup give up its unfinished upload here. That
	// leaves at most one object's worth of parts, which R2 expires by itself.
	w, _ := st.Create(ctx, prefix+"aborted")
	if _, err := w.Write(large); err != nil {
		t.Fatal(err)
	}
	if err := w.Abort(); err != nil && !strings.Contains(err.Error(), "ObjectLockedByBucketPolicy") {
		t.Errorf("abort below a locked prefix: %v", err)
	} else {
		t.Logf("abort: %v", err)
	}
	// The retry of a successful upload is refused here.
	lossy := losingProxy(t, c)
	if err := put(t, lossy, prefix+"lost-small", []byte("text")); err != nil {
		t.Errorf("lost reply, small object: %v", err)
	}
	if err := put(t, lossy, prefix+"lost-large", large); err != nil {
		t.Errorf("lost reply, large object: %v", err)
	}
}

func TestExternalRoundTrip(t *testing.T) {
	t.Parallel()
	c := external(t)
	s := newServer(t, "postgres:18", 2)
	// Random data doesn't compress, so the upload needs several parts.
	s.sql("create table noise as select i, gen_random_uuid() a, gen_random_uuid() b from generate_series(1, 1200000) i")
	prefix := "roundtrip-" + repo.NewID(time.Now())
	st := store.NewS3(c)
	t.Cleanup(func() { emptyPrefix(t, st, prefix+"/") })

	secret := filepath.Join(s.dir, "external-secret")
	os.WriteFile(secret, []byte(c.SecretAccessKey), 0o600)
	storage := func(secretFile string) string {
		return fmt.Sprintf("[storage]\nendpoint = %q\nbucket = %q\nprefix = %q\naccess_key_id = %q\nsecret_access_key_file = %q\nobject_size_mb = 20\n",
			c.Endpoint, c.Bucket, prefix, c.AccessKeyID, secretFile)
	}
	b, _ := os.ReadFile(s.config)
	_, rest, _ := strings.Cut(string(b), "[encryption]")
	os.WriteFile(s.config, []byte(fmt.Sprintf("spool_dir = %q\n%s[encryption]%s", filepath.Join(s.dir, "spool"), storage(secret), rest)), 0o600)

	if out := s.pgstash("check", "--config", s.config); strings.Contains(out, "FAIL") || strings.Contains(out, "could not delete") {
		t.Error(out)
	}
	start := time.Now()
	s.backup()
	t.Logf("full backup took %s", time.Since(start).Round(time.Second))
	s.sql("update noise set a = gen_random_uuid() where i % 1000 < 20")
	sum := s.sql("select sum(hashtext(a::text || b::text || i)::bigint) from noise")
	start = time.Now()
	s.backupClass("daily")
	id := s.backupClass("frequent")
	t.Logf("two incremental backups took %s", time.Since(start).Round(time.Second))
	s.expectClean()
	docker("rm", "-f", "-v", s.container)

	m := s.newMachine("postgres")
	conf := filepath.Join(s.dir, "external.toml")
	os.WriteFile(conf, []byte(storage("/external-secret")), 0o600)
	mustDocker(t, "cp", conf, m.name+":/restore.toml")
	mustDocker(t, "cp", secret, m.name+":/external-secret")
	mustDocker(t, "cp", s.keys[1], m.name+":/key.txt")
	mustDocker(t, "exec", "--user", "0", m.name, "chown", "postgres", "/key.txt", "/external-secret", "/restore.toml")
	start = time.Now()
	// The connection decides how long this takes.
	out, errs, err := command(6*time.Minute, "docker", "exec", "--user", "postgres", m.name, "pgstash", "restore", s.name, "--config", "/restore.toml", "--key", "/key.txt", "--to", "/restore/data", "--min-free-gb", "0.5")
	t.Logf("restore took %s\n%s", time.Since(start).Round(time.Second), errs)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "Restored "+id) {
		t.Error(out)
	}
	if got := m.query("select sum(hashtext(a::text || b::text || i)::bigint) from noise"); got != sum {
		t.Errorf("checksum %s, want %s", got, sum)
	}
}

func emptyPrefix(t *testing.T, st store.Store, prefix string) {
	objs, err := st.List(context.Background(), prefix)
	if err != nil {
		t.Errorf("clean up: %v", err)
	}
	for _, o := range objs {
		if err := st.Delete(context.Background(), o.Key); err != nil {
			t.Errorf("clean up %s: %v", o.Key, err)
		}
	}
}
