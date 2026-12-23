// Package store defines the object storage that backups are kept in.
package store

import (
	"context"
	"errors"
	"io"
	"time"
)

// ErrNotFound is returned when an object does not exist.
var ErrNotFound = errors.New("object not found")

// Object describes a stored object.
type Object struct {
	Key  string
	Size int64
	// Modified is when it was stored, by the clock of the storage service.
	Modified time.Time
}

// Store is a flat key/value object store.
type Store interface {
	// Create starts writing a new object.
	Create(ctx context.Context, key string) (Writer, error)
	// Open reads an object starting at the given byte offset.
	Open(ctx context.Context, key string, offset int64) (io.ReadCloser, error)
	// Stat returns the size of an object.
	Stat(ctx context.Context, key string) (Object, error)
	// List returns all objects whose key starts with prefix.
	List(ctx context.Context, prefix string) ([]Object, error)
	// Folders returns the distinct parts of keys between prefix and the next
	// slash.
	Folders(ctx context.Context, prefix string) ([]string, error)
	// Delete removes an object.
	Delete(ctx context.Context, key string) error
}

// Writer writes one object. The object becomes visible only after Commit
// succeeds. Abort discards it; calling Abort after Commit does nothing.
type Writer interface {
	io.Writer
	Commit() error
	Abort() error
}
