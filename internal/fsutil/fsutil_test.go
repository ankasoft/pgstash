package fsutil

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestWatchFree(t *testing.T) {
	ctx, cancel := WatchFree(t.Context(), t.TempDir(), 1<<60)
	defer cancel()
	select {
	case <-ctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("a full disk was not noticed")
	}
	if err := context.Cause(ctx); !strings.Contains(err.Error(), "configured minimum") {
		t.Errorf("cause: %v", err)
	}
	ctx, cancel = WatchFree(t.Context(), t.TempDir(), 0)
	time.Sleep(1200 * time.Millisecond)
	if ctx.Err() != nil {
		t.Errorf("stopped with enough space: %v", context.Cause(ctx))
	}
	cancel()
}

func TestLock(t *testing.T) {
	p := filepath.Join(t.TempDir(), "lock")
	a, _ := os.Create(p)
	b, _ := os.Open(p)
	defer b.Close()
	if err := Lock(a); err != nil {
		t.Fatal(err)
	}
	if err := Lock(b); err != ErrLocked {
		t.Errorf("got %v", err)
	}
	a.Close()
	if err := Lock(b); err != nil {
		t.Errorf("after release: %v", err)
	}
}
