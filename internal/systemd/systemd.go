// Package systemd installs the timer that starts scheduled backups.
package systemd

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ankasoft/pgstash/internal/fsutil"
)

const (
	service = "pgstash.service"
	timer   = "pgstash.timer"
)

// Dir is where the units go.
var Dir = "/etc/systemd/system"

var (
	stopping = []string{"KillMode=mixed", "TimeoutStopSec=60"}
	gentle   = []string{"Nice=10", "CPUWeight=20", "IOWeight=20", "IOSchedulingClass=best-effort", "IOSchedulingPriority=7", "OOMScoreAdjust=500"}
)

// Launch starts a program as a temporary service, so that it doesn't end with
// the session it was started from.
func Launch(ctx context.Context, unit string, giveWay bool, command ...string) error {
	args := []string{"--quiet", "--collect", "--unit=" + unit, "--property=Type=exec"}
	set := slices.Clone(stopping)
	if giveWay {
		set = append(set, gentle...)
	}
	for _, p := range set {
		args = append(args, "--property="+p)
	}
	args = append(append(args, "--"), command...)
	out, err := exec.CommandContext(ctx, "systemd-run", args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("systemd-run: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// StartNow starts what the timer starts, without waiting for the result. It does
// nothing if that is running already.
func StartNow(ctx context.Context) error { return systemctl(ctx, "start", "--no-block", service) }

// Units returns the content of both files. The service gives way to everything
// else on the machine: it only gets processor time and disk access that others
// leave over.
func Units(exe, config string) (map[string]string, error) {
	for _, p := range []string{exe, config} {
		if !filepath.IsAbs(p) || strings.ContainsAny(p, "%$\"'\\ \t\n") {
			return nil, fmt.Errorf("%q can't be used in a systemd unit; use an absolute path without spaces and special characters", p)
		}
	}
	return map[string]string{
		service: `# Written by "pgstash schedule on". Changes are lost when it runs again;
# use "systemctl edit pgstash.service" instead.
[Unit]
Description=pgstash PostgreSQL backups
Documentation=https://github.com/ankasoft/pgstash
Wants=network-online.target
After=network-online.target docker.service postgresql.service

[Service]
Type=oneshot
ExecStart=` + exe + ` run --config ` + config + `
# Only pgstash gets the signal, and stops its programs in order.
` + strings.Join(append(slices.Clone(stopping), gentle...), "\n") + `
ProtectSystem=full
`,
		timer: `# Written by "pgstash schedule on".
[Unit]
Description=Start pgstash every 15 minutes

[Timer]
OnCalendar=*:0/15
AccuracySec=30s
Persistent=true

[Install]
WantedBy=timers.target
`,
	}, nil
}

func systemctl(ctx context.Context, args ...string) error {
	out, err := exec.CommandContext(ctx, "systemctl", args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("systemctl %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

// Available reports whether this machine was started by systemd.
func Available() bool {
	_, err := os.Stat("/run/systemd/system")
	return err == nil
}

// Install writes the units and starts the timer.
func Install(ctx context.Context, exe, config string) error {
	units, err := Units(exe, config)
	if err != nil {
		return err
	}
	d, err := os.Open(Dir)
	if err != nil {
		return err
	}
	defer d.Close()
	if err := fsutil.Lock(d); err != nil { // against another pgstash that does the same
		return fmt.Errorf("lock %s: %w", Dir, err)
	}
	if err := Conflict(config); err != nil {
		return err
	}
	for name, text := range units {
		p := filepath.Join(Dir, name)
		if err := os.WriteFile(p+".tmp", []byte(text), 0o644); err != nil {
			return err
		}
		if err := os.Rename(p+".tmp", p); err != nil {
			return err
		}
	}
	if err := systemctl(ctx, "daemon-reload"); err != nil {
		return err
	}
	return systemctl(ctx, "enable", "--now", timer)
}

// Conflict returns an error if the timer serves another configuration.
func Conflict(config string) error {
	if other := Config(); other != "" && other != config {
		return fmt.Errorf("scheduled backups on this machine use %s. There can be only one configuration. To change it, run \"pgstash schedule off\" first", other)
	}
	return nil
}

// Config returns the configuration that scheduled backups use, or an empty string.
func Config() string {
	b, _ := os.ReadFile(filepath.Join(Dir, service))
	for l := range strings.Lines(string(b)) {
		if cmd, ok := strings.CutPrefix(l, "ExecStart="); ok {
			_, path, _ := strings.Cut(strings.TrimSpace(cmd), " --config ")
			return path
		}
	}
	return ""
}

// Remove stops the timer and removes the units. A backup that is running goes on.
func Remove(ctx context.Context) error {
	if _, err := os.Stat(filepath.Join(Dir, timer)); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err := systemctl(ctx, "disable", "--now", timer); err != nil {
		return err
	}
	for _, name := range []string{timer, service} {
		if err := os.Remove(filepath.Join(Dir, name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return systemctl(ctx, "daemon-reload")
}

// Serves reports whether the timer is running with this configuration file.
func Serves(ctx context.Context, config string) bool {
	path, err := filepath.Abs(config)
	return err == nil && Available() && Config() == path && Active(ctx)
}

// Active reports whether the timer is running.
func Active(ctx context.Context) bool {
	return exec.CommandContext(ctx, "systemctl", "is-active", "--quiet", timer).Run() == nil
}
