package pg

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// MaxServerFile is the largest file that ReadServerFile returns.
const MaxServerFile = 1 << 20

// ReadServerFile reads a small file, such as a configuration file, where the server
// runs: in the container with this ID, or on this machine if it is empty.
//
// The name comes from the database server. Reading as root would let whoever
// controls that server put any file of this machine into a backup, so it is read as
// postgres.
func ReadServerFile(ctx context.Context, container, name string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	// A pipe or a device could block forever.
	args := []string{"sh", "-c", `[ -f "$1" ] || { echo "not found, or not a regular file" >&2; exit 1; }; exec head -c "$2" -- "$1"`, "sh", name, strconv.Itoa(MaxServerFile + 1)}
	switch {
	case container != "":
		args = append([]string{"docker", "exec", "-u", "postgres", container}, args...)
	case os.Geteuid() == 0:
		args = append([]string{"runuser", "-u", "postgres", "--"}, args...)
	}
	var out bytes.Buffer
	var errs tail
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.Env = Environ()
	cmd.Stdout, cmd.Stderr, cmd.Dir, cmd.WaitDelay = &out, &errs, "/", 5*time.Second
	if err := cmd.Run(); err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, fmt.Errorf("%s: reading it took too long", name)
		}
		if t := strings.TrimSpace(errs.String()); t != "" {
			return nil, fmt.Errorf("%s: %s", name, t)
		}
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	if out.Len() > MaxServerFile {
		return nil, fmt.Errorf("%s: larger than 1 MiB", name)
	}
	return out.Bytes(), nil
}
