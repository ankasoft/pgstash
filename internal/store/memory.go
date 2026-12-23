package store

import (
	"bytes"
	"context"
	"io"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

// Memory is an in-memory Store for tests.
type Memory struct {
	mu      sync.Mutex
	objects map[string][]byte
	stored  map[string]time.Time

	// Now is the clock of the store.
	Now func() time.Time

	// FailWrite, if set, is called before each write and can inject an error.
	FailWrite func(key string) error
	// FailRead, if set, limits how many bytes one Open returns before it
	// fails with the returned error.
	FailRead func(key string, offset int64) (after int64, err error)
}

func NewMemory() *Memory {
	return &Memory{objects: map[string][]byte{}, stored: map[string]time.Time{}, Now: time.Now}
}

type memWriter struct {
	m    *Memory
	key  string
	buf  bytes.Buffer
	done bool
}

func (m *Memory) Create(_ context.Context, key string) (Writer, error) {
	return &memWriter{m: m, key: key}, nil
}

func (w *memWriter) Write(p []byte) (int, error) {
	if w.m.FailWrite != nil {
		if err := w.m.FailWrite(w.key); err != nil {
			return 0, err
		}
	}
	return w.buf.Write(p)
}

func (w *memWriter) Commit() error {
	w.m.mu.Lock()
	defer w.m.mu.Unlock()
	w.m.objects[w.key] = bytes.Clone(w.buf.Bytes())
	w.m.stored[w.key] = w.m.Now()
	w.done = true
	return nil
}

func (w *memWriter) Abort() error { return nil }

type failingReader struct {
	r   io.Reader
	err error
}

func (f failingReader) Read(p []byte) (int, error) {
	n, err := f.r.Read(p)
	if err == io.EOF {
		err = f.err
	}
	return n, err
}

func (m *Memory) Open(_ context.Context, key string, offset int64) (io.ReadCloser, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.objects[key]
	if !ok {
		return nil, ErrNotFound
	}
	b = b[min(offset, int64(len(b))):]
	if m.FailRead != nil {
		if after, err := m.FailRead(key, offset); err != nil {
			return io.NopCloser(failingReader{bytes.NewReader(b[:min(after, int64(len(b)))]), err}), nil
		}
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}

func (m *Memory) Stat(_ context.Context, key string) (Object, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.objects[key]
	if !ok {
		return Object{}, ErrNotFound
	}
	return Object{key, int64(len(b)), m.stored[key]}, nil
}

func (m *Memory) List(_ context.Context, prefix string) ([]Object, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Object
	for k, b := range m.objects {
		if strings.HasPrefix(k, prefix) {
			out = append(out, Object{k, int64(len(b)), m.stored[k]})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, nil
}

func (m *Memory) Folders(ctx context.Context, prefix string) ([]string, error) {
	objs, err := m.List(ctx, prefix)
	var out []string
	for _, o := range objs {
		dir, _, ok := strings.Cut(strings.TrimPrefix(o.Key, prefix), "/")
		if ok && !slices.Contains(out, dir) {
			out = append(out, dir)
		}
	}
	return out, err
}

func (m *Memory) Delete(_ context.Context, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.objects, key)
	return nil
}

// Change replaces the content of an object, for tests that damage a backup.
func (m *Memory) Change(key string, f func([]byte) []byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.objects[key] = f(bytes.Clone(m.objects[key]))
}
