package fsutil

import (
	"errors"
	"os"
	"sync"
)

// LockFile is a lock that all pgstash processes on this machine share. Within a
// process, it also works between goroutines.
type LockFile struct {
	Path string

	mu sync.Mutex
	f  *os.File
}

// TryLock returns false if someone else has the lock.
func (l *LockFile) TryLock() (bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f != nil {
		return false, nil
	}
	f, err := os.OpenFile(l.Path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return false, err
	}
	if err := Lock(f); err != nil {
		f.Close()
		if errors.Is(err, ErrLocked) {
			err = nil
		}
		return false, err
	}
	l.f = f
	return true, nil
}

// Unlock releases the lock.
func (l *LockFile) Unlock() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.f.Close()
	l.f = nil
}
