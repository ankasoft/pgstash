// Package fsutil has small file system helpers.
package fsutil

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// Free returns the bytes an unprivileged process can still write.
func Free(path string) (int64, error) {
	var s unix.Statfs_t
	if err := unix.Statfs(path, &s); err != nil {
		return 0, fmt.Errorf("check free space of %s: %w", path, err)
	}
	return int64(s.Bavail) * int64(s.Bsize), nil
}

// CheckFree returns an error if less than floor bytes are free.
func CheckFree(path string, floor int64) error {
	free, err := Free(path)
	if err != nil {
		return err
	}
	if free < floor {
		return fmt.Errorf("only %s free on the disk of %s, below the configured minimum of %s", Size(free), path, Size(floor))
	}
	return nil
}

// WatchFree returns a context that is cancelled when the disk of path has less
// than floor bytes left. The reason is available through context.Cause.
func WatchFree(ctx context.Context, path string, floor int64) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancelCause(ctx)
	go func() {
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				if err := CheckFree(path, floor); err != nil {
					cancel(err)
				}
			}
		}
	}()
	return ctx, func() { cancel(nil) }
}

// ErrLocked means another process holds the lock.
var ErrLocked = errors.New("locked by another process")

// Lock takes an exclusive lock on f. It is released when f is closed, also
// when the process is killed.
func Lock(f *os.File) error { return lock(f, unix.LOCK_EX) }

// LockShared only finds out whether someone has an exclusive lock. Several
// processes can do that at the same time.
func LockShared(f *os.File) error { return lock(f, unix.LOCK_SH) }

func lock(f *os.File, how int) error {
	err := unix.Flock(int(f.Fd()), how|unix.LOCK_NB)
	if errors.Is(err, unix.EWOULDBLOCK) {
		return ErrLocked
	}
	return err
}

// Size formats a byte count for people.
func Size(n int64) string {
	const k = 1024
	switch f := float64(n); {
	case n < k:
		return fmt.Sprintf("%d B", n)
	case n < k*k:
		return fmt.Sprintf("%.1f KB", f/k)
	case n < k*k*k:
		return fmt.Sprintf("%.1f MB", f/k/k)
	default:
		return fmt.Sprintf("%.1f GB", f/k/k/k)
	}
}
