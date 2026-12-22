//go:build integration

package integration

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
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
