//go:build integration

package integration

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"sync"
	"testing"

	"github.com/ankasoft/pgstash/internal/store"
)

// Objects larger than one part take a different path than small ones.
func TestS3Multipart(t *testing.T) {
	t.Parallel()
	st, ctx := testStore(), context.Background()
	const part = 16 << 20
	data := make([]byte, 2*part+12345)
	rand.Read(data)
	for name, size := range map[string]int{"one byte": 1, "exactly one part": part, "one part and a byte": part + 1, "exactly two parts": 2 * part, "three parts": len(data)} {
		key := "multipart/" + name
		w, err := st.Create(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.Copy(w, bytes.NewReader(data[:size])); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if _, err := st.Stat(ctx, key); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("%s: visible before commit: %v", name, err)
		}
		if err := w.Commit(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		off := int64(size / 2)
		rc, err := st.Open(ctx, key, off)
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(rc)
		rc.Close()
		if err != nil || !bytes.Equal(got, data[off:size]) {
			t.Errorf("%s: read back %d bytes from offset %d, %v", name, len(got), off, err)
		}
	}
	w, _ := st.Create(ctx, "multipart/aborted")
	if _, err := w.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := w.Abort(); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Stat(ctx, "multipart/aborted"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("aborted object: %v", err)
	}
}

// The reply to a successful upload gets lost, and the retry is refused, as it
// would be for an object that is locked against changes.
func TestS3LostReply(t *testing.T) {
	t.Parallel()
	target, _ := url.Parse("http://" + s3Addr)
	rp := httputil.NewSingleHostReverseProxy(target)
	var mu sync.Mutex
	seen := map[string]bool{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		finishes := r.Method == "PUT" && !r.URL.Query().Has("partNumber") || r.Method == "POST" && r.URL.Query().Has("uploadId")
		if !finishes {
			rp.ServeHTTP(w, r)
			return
		}
		mu.Lock()
		again := seen[r.URL.Path]
		seen[r.URL.Path] = true
		mu.Unlock()
		if again {
			w.WriteHeader(http.StatusConflict)
			return
		}
		rp.ServeHTTP(httptest.NewRecorder(), r)
		c, _, _ := w.(http.Hijacker).Hijack()
		c.Close()
	}))
	defer srv.Close()
	st := store.NewS3(store.S3Config{Endpoint: srv.URL, Region: "auto", Bucket: bucket, PathStyle: true, AccessKeyID: accessKey, SecretAccessKey: secretKey, MaxAttempts: 4})
	for name, size := range map[string]int{"small": 100, "large": 16<<20 + 5} {
		w, _ := st.Create(context.Background(), "lost/"+name)
		if _, err := w.Write(make([]byte, size)); err != nil {
			t.Fatal(err)
		}
		if err := w.Commit(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	// A refusal without an object in storage is still an error.
	seen["/"+bucket+"/lost/never"] = true
	w, _ := st.Create(context.Background(), "lost/never")
	w.Write([]byte("x"))
	if err := w.Commit(); err == nil {
		t.Error("a refused upload reported success")
	}
}
