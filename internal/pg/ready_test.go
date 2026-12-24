package pg

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestWaitReady(t *testing.T) {
	refusedFor = 400 * time.Millisecond
	log := func() *StartError { return &StartError{"PANIC", 1} }
	running := make(chan struct{})
	n := 0
	db, err := waitReady(t.Context(), running, func(_ context.Context, db string) error {
		if n++; n < 9 {
			return errors.New("FATAL:  the database system is starting up")
		}
		if db == "postgres" {
			return errors.New(`FATAL:  database "postgres" does not exist`)
		}
		return nil
	}, log)
	if db != "template1" || err != nil {
		t.Error(db, err)
	}
	if _, err = waitReady(t.Context(), running, func(context.Context, string) error {
		return errors.New(`FATAL:  role "recovery" is not permitted to log in`)
	}, log); err == nil || !strings.Contains(err.Error(), "doesn't accept connections") {
		t.Error(err)
	}
	// A program that is missing in the image says nothing about the server.
	refusedFor = 40 * time.Millisecond
	if _, err = waitReady(t.Context(), running, func(context.Context, string) error { return errors.New("psql: executable file not found") }, log); err == nil || !strings.Contains(err.Error(), "executable file not found") {
		t.Error(err)
	}
	ended := make(chan struct{})
	close(ended)
	var start *StartError
	if _, err = waitReady(t.Context(), ended, func(context.Context, string) error { return errors.New("no socket") }, log); !errors.As(err, &start) {
		t.Error(err)
	}
}
