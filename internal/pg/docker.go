package pg

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Docker runs programs in short-lived containers. They never run inside the
// PostgreSQL container: work done there would escape the limits set here and
// would count against the database.
type Docker struct {
	Image   string
	Network string // for example container:<id>; empty for no network
	CPUs    float64
	Memory  string
	// Scope identifies the job, so that Reap finds only containers that an
	// earlier run of the same job left behind.
	Scope string
}

const scopeLabel = "com.ankasoft.pgstash.scope"

func (d *Docker) label() string {
	h := sha256.Sum256([]byte(d.Scope))
	return scopeLabel + "=" + hex.EncodeToString(h[:12])
}

func containerName() string {
	b := make([]byte, 6)
	rand.Read(b)
	return "pgstash-" + hex.EncodeToString(b)
}

func (d *Docker) common(name string) []string {
	args := []string{"--name", name, "--label", d.label(), "--pull", "never", "--init",
		"--cap-drop", "ALL", "--security-opt", "no-new-privileges", "-e", "LC_MESSAGES=C"}
	if d.CPUs > 0 {
		args = append(args, "--cpus", strconv.FormatFloat(d.CPUs, 'f', -1, 64))
	}
	if d.Memory != "" {
		args = append(args, "--memory", d.Memory, "--memory-swap", d.Memory)
	}
	return args
}

func bind(m Mount) string {
	s := "type=bind,source=" + m.Path + ",target=" + m.Path
	if m.ReadOnly {
		s += ",readonly"
	}
	return s
}

// CheckTarget refuses directories that a restored server in Docker can't use: it
// runs as postgres, and images keep their own /root closed to that account.
func CheckTarget(dir string) error {
	if os.Geteuid() == 0 && strings.HasPrefix(filepath.Clean(dir)+"/", "/root/") {
		return errors.New("a server in Docker can't use a directory below /root. Restore to another place, such as /var/lib/pgstash-restored")
	}
	return checkMount(dir)
}

func checkMount(p string) error {
	if strings.ContainsAny(p, ",\"\n") {
		return fmt.Errorf("path %q contains a character that can't be used with Docker", p)
	}
	return nil
}

func (d *Docker) Run(ctx context.Context, t Tool) error {
	name := containerName()
	as := Owner{os.Geteuid(), os.Getegid()}
	if t.As != nil {
		as = *t.As
	}
	// Without a log driver Docker doesn't write a copy of the output to disk.
	args := append([]string{"run", "--rm", "--log-driver", "none", "--user", fmt.Sprintf("%d:%d", as.UID, as.GID)}, d.common(name)...)
	if d.Network == "" {
		args = append(args, "--network", "none")
	} else {
		args = append(args, "--network", d.Network)
	}
	if t.Stdin != nil {
		args = append(args, "-i")
	}
	for _, e := range t.Env {
		args = append(args, "-e", e)
	}
	for _, m := range t.Mounts {
		if err := checkMount(m.Path); err != nil {
			return err
		}
		args = append(args, "--mount", bind(m))
	}
	args = append(args, "--entrypoint", t.Name, d.Image)
	args = append(args, t.Args...)

	var errs tail
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = t.Stdin, t.Stdout, &errs
	// Stopping the docker command would leave the container running.
	cmd.Cancel = func() error { remove(name); return nil }
	cmd.WaitDelay = 30 * time.Second
	err := cmd.Run()
	if ctx.Err() != nil {
		remove(name) // it may have been created after the first attempt
	}
	return t.finish(ctx, err, errs.String())
}

func remove(name string) {
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	exec.CommandContext(ctx, "docker", "rm", "-f", "-v", name).Run()
}

func (d *Docker) Reap(ctx context.Context) error {
	ids, err := output(ctx, "docker", "ps", "-aq", "--no-trunc", "--filter", "label="+d.label())
	if err != nil {
		return err
	}
	for _, id := range strings.Fields(ids) {
		if _, err := output(ctx, "docker", "rm", "-f", "-v", id); err != nil && !strings.Contains(err.Error(), "No such container") && !strings.Contains(err.Error(), "already in progress") {
			return fmt.Errorf("remove a container left by an earlier run: %w", err)
		}
	}
	return nil
}

// Fetch downloads the image if this machine doesn't have it.
func (d *Docker) Fetch(ctx context.Context, starting func()) error {
	if _, err := output(ctx, "docker", "image", "inspect", "--format", "{{.Id}}", d.Image); err == nil {
		return nil
	} else if !strings.Contains(strings.ToLower(err.Error()), "no such image") {
		return err
	}
	starting()
	_, err := output(ctx, "docker", "pull", "--quiet", d.Image)
	return err
}

func (d *Docker) DefaultOwner(ctx context.Context) (Owner, error) {
	if os.Geteuid() != 0 {
		return Owner{os.Geteuid(), os.Getegid()}, nil
	}
	// The account differs between images: 999 on Debian, 70 on Alpine.
	out, err := output(ctx, "docker", "run", "--rm", "--pull", "never", "--network", "none", "--entrypoint", "sh", d.Image, "-c", "id -u postgres; id -g postgres")
	if err != nil {
		return Owner{}, err
	}
	var o Owner
	if _, err := fmt.Sscan(out, &o.UID, &o.GID); err != nil || o.UID == 0 {
		return Owner{}, fmt.Errorf("can't find the postgres account in image %s", d.Image)
	}
	return o, nil
}

type dockerInstance struct {
	name      string
	superuser string
	database  string
	exited    chan struct{}
	code      int // the exit status, once exited is closed
	cancel    context.CancelFunc
}

func (d *Docker) Start(ctx context.Context, o ServerOptions) (Instance, error) {
	if err := checkMount(o.DataDir); err != nil {
		return nil, err
	}
	i := &dockerInstance{name: containerName(), superuser: o.Superuser, exited: make(chan struct{})}
	args := append([]string{"run", "-d", "--log-driver", "local", "--network", "none", "--read-only", "--tmpfs", "/tmp:mode=1777",
		"--user", fmt.Sprintf("%d:%d", o.Owner.UID, o.Owner.GID), "--mount", bind(Mount{Path: o.DataDir}), "--workdir", "/tmp"}, d.common(i.name)...)
	args = append(args, "--entrypoint", "postgres", d.Image)
	args = append(args, serverArgs(o, "/tmp")...)
	if _, err := output(ctx, "docker", args...); err != nil {
		remove(i.name)
		return nil, err
	}
	var wctx context.Context
	wctx, i.cancel = context.WithCancel(context.Background())
	go func() {
		out, err := exec.CommandContext(wctx, "docker", "wait", i.name).Output()
		if _, serr := fmt.Sscan(string(out), &i.code); err != nil || serr != nil {
			i.code = -1 // Docker itself may have stopped
		}
		close(i.exited)
	}()
	ping := func(ctx context.Context, db string) error { _, _, err := i.SQL(ctx, db, "select 1"); return err }
	var err error
	if i.database, err = waitReady(ctx, i.exited, ping, func() *StartError { return &StartError{i.log(), i.code} }); err != nil {
		i.Kill()
		return nil, err
	}
	return i, nil
}

func (i *dockerInstance) log() string {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var t tail
	cmd := exec.CommandContext(ctx, "docker", "logs", "--tail", "40", i.name)
	cmd.Stdout, cmd.Stderr = &t, &t
	cmd.Run()
	return t.String()
}

func (i *dockerInstance) Database() string { return i.database }

func (i *dockerInstance) SQL(ctx context.Context, database, script string) (string, string, error) {
	var out bytes.Buffer
	var errs tail
	args := append([]string{"exec", "-i", "-e", sessionOptions, i.name, "psql"}, psqlArgs...)
	cmd := exec.CommandContext(ctx, "docker", append(args, "-h", "/tmp", "-p", "5432", "-U", i.superuser, "-d", ConnInfo(database))...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = strings.NewReader(script), &out, &errs
	cmd.WaitDelay = 10 * time.Second
	err := cmd.Run()
	return out.String(), errs.String(), toolError(ctx, "psql", err, errs.String())
}

func (i *dockerInstance) Program(ctx context.Context, name, database string, args ...string) (string, error) {
	var out bytes.Buffer
	var errs tail
	cmd := exec.CommandContext(ctx, "docker", append(append([]string{"exec", "-e", sessionOptions, i.name, name, "-h", "/tmp", "-p", "5432", "-U", i.superuser}, args...), ConnInfo(database))...)
	cmd.Stdout, cmd.Stderr = &out, &errs
	cmd.WaitDelay = 10 * time.Second
	err := cmd.Run()
	return out.String(), toolError(ctx, name, err, errs.String())
}

func (i *dockerInstance) Stop(ctx context.Context) error {
	defer i.Kill()
	if _, err := output(ctx, "docker", "kill", "--signal", "INT", i.name); err != nil {
		return fmt.Errorf("the restored server stopped by itself:\n%s", i.log())
	}
	select {
	case <-i.exited:
	case <-ctx.Done():
		return ctx.Err()
	}
	code, err := output(ctx, "docker", "inspect", "--format", "{{.State.ExitCode}}", i.name)
	if err != nil {
		return err
	}
	if code != "0" {
		return errors.New("the restored server did not shut down cleanly:\n" + i.log())
	}
	return nil
}

func (i *dockerInstance) Kill() {
	remove(i.name)
	i.cancel()
}

// Container is what pgstash needs to know about a PostgreSQL container.
type Container struct {
	ID, ImageID, ImageName, ImageDigest, Arch string
}

// InspectContainer looks up a running container.
func InspectContainer(ctx context.Context, name string) (*Container, error) {
	out, err := output(ctx, "docker", "container", "inspect", "--format", "{{.Id}}|{{.Image}}|{{.Config.Image}}|{{.State.Running}}", name)
	if err != nil {
		return nil, err
	}
	f := strings.Split(out, "|")
	if len(f) != 4 {
		return nil, fmt.Errorf("unexpected answer from docker inspect: %q", out)
	}
	if f[3] != "true" {
		return nil, fmt.Errorf("container %s is not running", name)
	}
	c := &Container{ID: f[0], ImageID: f[1], ImageName: f[2]}
	out, err = output(ctx, "docker", "image", "inspect", "--format", `{{.Architecture}}|{{with .RepoDigests}}{{index . 0}}{{end}}`, c.ImageID)
	if err != nil {
		return nil, err
	}
	c.Arch, c.ImageDigest, _ = strings.Cut(out, "|")
	return c, nil
}
