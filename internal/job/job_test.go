package job

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The test binary stands in for pgstash.
func TestMain(m *testing.M) {
	if len(os.Args) == 3 && os.Args[1] == "job" {
		Dir = filepath.Dir(os.Args[2])
		if err := Main(context.Background(), os.Args[2], fakeRun); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func fakeRun(ctx context.Context, args []string) error {
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	switch args[0] {
	case "ok":
		b, err := os.ReadFile(args[1])
		log.Info("read", "secret", len(b))
		fmt.Println("all done")
		return err
	case "wait":
		<-ctx.Done()
		return ctx.Err()
	case "crash":
		os.Exit(3)
	}
	return errors.New("it broke")
}

func start(t *testing.T, args ...string) string {
	t.Helper()
	Dir = filepath.Join(t.TempDir(), "jobs")
	id, err := Start(t.Context(), Spec{Title: "test", Args: args, Gentle: true}, func(dir string) ([]string, map[string][]byte) {
		return []string{filepath.Join(dir, "key")}, map[string][]byte{"key": []byte("12345")}
	})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func wait(t *testing.T, id, state string) Info {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		i, err := Get(id)
		if err != nil {
			t.Fatal(err)
		}
		if i.State == state {
			return i
		}
		if time.Now().After(end) {
			t.Fatalf("the job is %s, not %s: %s", i.State, state, i.Error)
		}
	}
}

func TestJob(t *testing.T) {
	id := start(t, "ok")
	wait(t, id, Done)
	lines, err := Log(id)
	if err != nil || len(lines) != 2 || lines[0].Text != "read" || lines[0].Attrs["secret"] != 5.0 || lines[1].Text != "all done" {
		t.Errorf("got %v, %v", lines, err)
	}
	if _, err := os.Stat(filepath.Join(Dir, id, secretsDir)); !os.IsNotExist(err) {
		t.Error("the secrets are still there")
	}
	if l := List(); len(l) != 1 || l[0].ID != id {
		t.Errorf("got %v", l)
	}
	if Main(t.Context(), filepath.Join(Dir, id), fakeRun) == nil {
		t.Error("a finished job ran again")
	}
}

func TestFailedJob(t *testing.T) {
	if i := wait(t, start(t, "fail"), Failed); i.Error != "it broke" {
		t.Error(i.Error)
	}
}

func TestCancel(t *testing.T) {
	id := start(t, "wait")
	wait(t, id, Running)
	if err := Cancel(id); err != nil {
		t.Fatal(err)
	}
	wait(t, id, Cancelled)
}

func TestKilledJob(t *testing.T) {
	id := start(t, "crash")
	wait(t, id, Died)
	f := filepath.Join(Dir, id, specFile)
	b, _ := os.ReadFile(f)
	year := time.Now().Format("2006-")
	os.WriteFile(f, []byte(strings.Replace(string(b), `"created":"`+year, `"created":"2020-`, 1)), 0o600)
	Clean()
	if len(List()) != 0 {
		t.Error("old jobs are kept")
	}
}

func TestOnlyOwnDirectories(t *testing.T) {
	Dir = t.TempDir()
	for _, d := range []string{"/tmp/x", filepath.Join(Dir, "x"), Dir} {
		if Main(t.Context(), d, fakeRun) == nil {
			t.Errorf("%s was accepted", d)
		}
	}
}
