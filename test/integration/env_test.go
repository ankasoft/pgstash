//go:build integration

// Package integration runs pgstash against real PostgreSQL servers and an S3
// compatible service in Docker. It creates its own containers and network, all
// named pgstash-it-*, and removes them afterwards.
//
//	go test -tags integration ./test/integration
package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/ankasoft/pgstash/internal/store"
)

const (
	s3Image   = "chrislusf/seaweedfs:latest"
	bucket    = "backups"
	accessKey = "testkey"
	secretKey = "testsecret" // for the throwaway service below, not a real secret

	readerKey, readerSecret = "readerkey", "readersecret" // may only read
)

var (
	runID    = fmt.Sprintf("pgstash-it-%d", os.Getpid())
	hostBin  string // pgstash for this machine
	linuxBin string // pgstash for the containers
	s3Addr   string
	s3Name   = runID + "-s3"
)

func TestMain(m *testing.M) { os.Exit(setup(m)) }

func setup(m *testing.M) int {
	dir, err := os.MkdirTemp("", "pgstash-it-")
	if err != nil {
		panic(err)
	}
	defer os.RemoveAll(dir)
	defer func() {
		if ids, _ := docker("ps", "-aq", "--filter", "name=^"+runID); ids != "" {
			docker(append([]string{"rm", "-f", "-v"}, strings.Fields(ids)...)...)
		}
		docker("network", "rm", runID)
	}()
	fail := func(what string, err error) int { fmt.Fprintf(os.Stderr, "setup: %s: %v\n", what, err); return 1 }

	hostBin, linuxBin = filepath.Join(dir, "pgstash"), filepath.Join(dir, "pgstash-linux")
	arch, err := docker("version", "--format", "{{.Server.Arch}}")
	if err != nil {
		return fail("docker", err)
	}
	for out, env := range map[string][]string{hostBin: nil, linuxBin: {"GOOS=linux", "GOARCH=" + arch, "CGO_ENABLED=0"}} {
		cmd := exec.Command("go", "build", "-o", out, "../../cmd/pgstash")
		cmd.Env = append(os.Environ(), env...)
		if b, err := cmd.CombinedOutput(); err != nil {
			return fail("build", fmt.Errorf("%w\n%s", err, b))
		}
	}
	if _, err := docker("network", "create", runID); err != nil {
		return fail("network", err)
	}
	cfg, _ := json.Marshal(map[string]any{"identities": []any{map[string]any{
		"name": "test", "credentials": []any{map[string]string{"accessKey": accessKey, "secretKey": secretKey}}, "actions": []string{"Admin", "Read", "Write", "List", "Tagging"},
	}, map[string]any{
		"name": "reader", "credentials": []any{map[string]string{"accessKey": readerKey, "secretKey": readerSecret}}, "actions": []string{"Read", "List"},
	}}})
	cfgFile := filepath.Join(dir, "s3.json")
	os.WriteFile(cfgFile, cfg, 0o644)
	if _, err := docker("run", "-d", "--name", s3Name, "--network", runID, "--memory", "500m", "-p", "127.0.0.1::8333",
		"-v", cfgFile+":/s3.json:ro", s3Image, "server", "-dir=/data", "-s3", "-s3.config=/s3.json", "-volume.max=20", "-master.volumeSizeLimitMB=256"); err != nil {
		return fail("s3", err)
	}
	if s3Addr, err = docker("port", s3Name, "8333/tcp"); err != nil {
		return fail("s3 port", err)
	}
	cl := s3.New(s3.Options{Region: "auto", UsePathStyle: true, BaseEndpoint: aws.String("http://" + s3Addr), Credentials: credentials.NewStaticCredentialsProvider(accessKey, secretKey, "")})
	for i := 0; ; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, err = cl.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(bucket)})
		cancel()
		if err == nil {
			break
		}
		if i > 40 {
			logs, _ := docker("logs", "--tail", "20", s3Name)
			return fail("create bucket", fmt.Errorf("%w\n%s", err, logs))
		}
		time.Sleep(500 * time.Millisecond)
	}
	return m.Run()
}

func command(timeout time.Duration, name string, args ...string) (string, string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	var out, errs bytes.Buffer
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdout, cmd.Stderr = &out, &errs
	cmd.WaitDelay = 5 * time.Second
	err := cmd.Run()
	return strings.TrimSpace(out.String()), strings.TrimSpace(errs.String()), err
}

func docker(args ...string) (string, error) {
	out, errs, err := command(2*time.Minute, "docker", args...)
	if err != nil {
		err = fmt.Errorf("docker %s: %w\n%s", args[0], err, errs)
	}
	return out, err
}

func mustDocker(t *testing.T, args ...string) string {
	t.Helper()
	out, err := docker(args...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// eventually waits for a condition.
func eventually(t *testing.T, what string, f func() bool) {
	t.Helper()
	for end := time.Now().Add(40 * time.Second); time.Now().Before(end); time.Sleep(150 * time.Millisecond) {
		if f() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

// server is a PostgreSQL container with pgbench data and a configuration that
// backs it up.
type server struct {
	t         *testing.T
	name      string // also the server name in the configuration
	container string
	image     string
	dir       string
	config    string
	keys      []string // private key files
	pub       []string
}

const password = "it-password" // for the throwaway servers below

// newServer starts a server. It uses --init because PostgreSQL as process 1
// mistakes orphaned processes for its own children, which matters only to the
// native test, where pgstash runs in the same container.
func newServer(t *testing.T, image string, scale int) *server {
	t.Helper()
	name := strings.ToLower(strings.NewReplacer("/", "-", ".", "-", ":", "-").Replace(t.Name()))
	s := &server{t: t, name: name, container: runID + "-" + name, image: image, dir: t.TempDir()}
	mustDocker(t, "run", "-d", "--init", "--name", s.container, "--network", runID, "--memory", "500m", "-e", "POSTGRES_PASSWORD="+password,
		"-e", "POSTGRES_HOST_AUTH_METHOD=scram-sha-256", "-e", "POSTGRES_INITDB_ARGS=--auth-host=scram-sha-256", image, "-c", "shared_buffers=64MB", "-c", "max_wal_size=2GB", "-c", "summarize_wal=on")
	t.Cleanup(func() { docker("rm", "-f", "-v", s.container) })
	eventually(t, "PostgreSQL", func() bool {
		_, err := docker("exec", s.container, "sh", "-c", "PGPASSWORD="+password+" psql -h 127.0.0.1 -U postgres -c 'select 1'")
		return err == nil
	})
	// A dedicated user without superuser rights.
	s.sql("create role backup login replication password '" + password + "'")
	mustDocker(t, "exec", s.container, "sh", "-c", `echo "host replication backup 127.0.0.1/32 scram-sha-256" >> "$PGDATA/pg_hba.conf"`)
	s.sql("select pg_reload_conf()")
	mustDocker(t, "exec", s.container, "pgbench", "-q", "-i", "-s", fmt.Sprint(scale), "-U", "postgres", "postgres")
	for i := range 2 {
		f := filepath.Join(s.dir, fmt.Sprintf("key%d.txt", i))
		s.keys = append(s.keys, f)
		s.pub = append(s.pub, s.pgstash("keygen", f))
	}
	pass := filepath.Join(s.dir, "pgpass")
	os.WriteFile(pass, []byte("*:*:*:backup:"+password+"\n"), 0o600)
	s.writeConfig(s3Addr, "")
	return s
}

func (s *server) writeConfig(endpoint, extra string) {
	s.t.Helper()
	secret := filepath.Join(s.dir, "secret")
	os.WriteFile(secret, []byte(secretKey+"\n"), 0o600)
	s.config = filepath.Join(s.dir, "config.toml")
	text := fmt.Sprintf(`spool_dir = %q

[storage]
endpoint = "http://%s"
bucket = %q
prefix = "it"
path_style = true
access_key_id = %q
secret_access_key_file = %q
object_size_mb = 1
max_attempts = 4

[encryption]
public_keys = [%q, %q]

[[server]]
name = %q
docker_container = %q
user = "backup"
password_file = %q
checkpoint = "fast"
min_free_gb = 0.5
%s
`, filepath.Join(s.dir, "spool"), endpoint, bucket, accessKey, secret, s.pub[0], s.pub[1], s.name, s.container, filepath.Join(s.dir, "pgpass"), extra)
	if err := os.WriteFile(s.config, []byte(text), 0o600); err != nil {
		s.t.Fatal(err)
	}
}

func (s *server) sql(q string) string {
	s.t.Helper()
	return mustDocker(s.t, "exec", s.container, "psql", "-XAt", "-v", "ON_ERROR_STOP=1", "-U", "postgres", "-c", q)
}

func (s *server) try(args ...string) (string, error) {
	out, errs, err := command(3*time.Minute, hostBin, args...)
	if err != nil {
		err = fmt.Errorf("pgstash %s: %w\n%s", args[0], err, errs)
	}
	return out, err
}

func (s *server) pgstash(args ...string) string {
	s.t.Helper()
	out, err := s.try(args...)
	if err != nil {
		s.t.Fatal(err)
	}
	return out
}

func (s *server) backup() string {
	s.t.Helper()
	return s.backupClass("full")
}

func (s *server) backupClass(class string) string {
	s.t.Helper()
	return s.pgstash("backup", s.name, "--config", s.config, "--class", class)
}

// notMarker leaves out the slot pgstash keeps as a marker. It holds no WAL.
const notMarker = " where slot_name not like 'pgstash%'"

// expectClean checks that no trace of a backup is left on the server.
func (s *server) expectClean() {
	s.t.Helper()
	eventually(s.t, "replication slots to disappear", func() bool { return s.sql("select count(*) from pg_replication_slots"+notMarker) == "0" })
	if n := s.sql("select count(*) from pg_replication_slots where restart_lsn is not null"); n != "0" {
		s.t.Errorf("%s slot(s) keep WAL", n)
	}
	if ids := s.clients(); len(ids) > 0 {
		s.t.Errorf("%d client container(s) left", len(ids))
	}
	es, _ := os.ReadDir(filepath.Join(s.dir, "spool", s.name))
	for _, e := range es {
		if !slices.Contains([]string{"lock", "parents", "cache", "state.json"}, e.Name()) {
			s.t.Errorf("left in the spool directory: %s", e.Name())
		}
	}
}

// clients returns the client containers attached to this server.
func (s *server) clients() []string {
	s.t.Helper()
	id := mustDocker(s.t, "inspect", "-f", "{{.Id}}", s.container)
	var out []string
	for _, c := range strings.Fields(mustDocker(s.t, "ps", "-aq", "--filter", "label=com.ankasoft.pgstash.scope")) {
		if mode, err := docker("inspect", "-f", "{{.HostConfig.NetworkMode}}", c); err == nil && mode == "container:"+id {
			out = append(out, c)
		}
	}
	return out
}

func testStore() *store.S3 {
	return store.NewS3(store.S3Config{Endpoint: "http://" + s3Addr, Region: "auto", Bucket: bucket, PathStyle: true, AccessKeyID: accessKey, SecretAccessKey: secretKey})
}

// machine is an empty computer: it has the PostgreSQL programs and pgstash, but
// shares nothing with the original server.
type machine struct {
	s    *server
	name string
	user string
}

func (s *server) newMachine(user string) *machine {
	s.t.Helper()
	m := &machine{s: s, name: s.container + "-new-" + user, user: user}
	mustDocker(s.t, "run", "-d", "--init", "--name", m.name, "--network", runID, "--memory", "500m", "--entrypoint", "sleep", s.image, "1000")
	s.t.Cleanup(func() { docker("rm", "-f", "-v", m.name) })
	conf := fmt.Sprintf("[storage]\nendpoint = \"http://%s:8333\"\nbucket = %q\nprefix = \"it\"\npath_style = true\n", s3Name, bucket)
	f := filepath.Join(s.t.TempDir(), "restore.toml")
	os.WriteFile(f, []byte(conf), 0o644)
	mustDocker(s.t, "cp", linuxBin, m.name+":/usr/local/bin/pgstash")
	mustDocker(s.t, "cp", f, m.name+":/restore.toml")
	mustDocker(s.t, "exec", m.name, "sh", "-c", "mkdir -m 777 /restore")
	return m
}

func (m *machine) sh(script string) (string, error) {
	return docker("exec", "--user", m.user, "-e", "PGSTASH_ACCESS_KEY_ID="+accessKey, "-e", "PGSTASH_SECRET_ACCESS_KEY="+secretKey, m.name, "bash", "-c", script)
}

func (m *machine) restore(key, id string) (string, error) {
	m.s.t.Helper()
	mustDocker(m.s.t, "cp", key, m.name+":/key.txt")
	mustDocker(m.s.t, "exec", "--user", "0", m.name, "chown", m.user, "/key.txt")
	return m.sh("pgstash restore " + m.s.name + " --config /restore.toml --key /key.txt --to /restore/data --min-free-gb 0.5 --backup " + id)
}

// invariant is true in every consistent state of a pgbench database, also in
// the middle of a run.
const invariant = `select (select sum(abalance) from pgbench_accounts) = (select sum(bbalance) from pgbench_branches)
 and (select sum(bbalance) from pgbench_branches) = (select sum(tbalance) from pgbench_tellers)
 and (select sum(tbalance) from pgbench_tellers) = (select coalesce(sum(delta), 0) from pgbench_history)`

// query starts the restored server the way pgstash printed, and runs a query.
func (m *machine) query(q string) string {
	m.s.t.Helper()
	start := "postgres -D /restore/data -c config_file=/restore/data/pgstash.conf"
	out, err := docker("exec", "--user", "postgres", m.name, "bash", "-c",
		start+" >/tmp/pg.log 2>&1 & pid=$!; for i in $(seq 100); do psql -h /tmp -U postgres -c 'select 1' >/dev/null 2>&1 && break; sleep 0.1; done; "+
			"psql -h /tmp -U postgres -XAt -v ON_ERROR_STOP=1 -c \""+q+"\"; rc=$?; kill -INT $pid; wait $pid; [ $rc = 0 ] || cat /tmp/pg.log; exit $rc")
	if err != nil {
		m.s.t.Fatalf("%v\n%s", err, out)
	}
	return out
}

// proxy forwards connections to the S3 service and can cut them.
type proxy struct {
	l    net.Listener
	mu   sync.Mutex
	down bool
	sent int64
	max  int64 // go down after this many uploaded bytes, 0 for never
	back int64 // the same for downloaded bytes, counted down
	open map[net.Conn]bool
}

func newProxy(t *testing.T) *proxy {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &proxy{l: l, open: map[net.Conn]bool{}}
	t.Cleanup(func() { l.Close(); p.setDown(true) })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go p.serve(c)
		}
	}()
	return p
}

func (p *proxy) setDown(v bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.down = v
	if v {
		for c := range p.open {
			c.Close()
		}
	}
}

// recover ends the next outage after d.
func (p *proxy) recover(d time.Duration) {
	go func() {
		for !p.isDown() {
			time.Sleep(10 * time.Millisecond)
		}
		time.Sleep(d)
		p.setDown(false)
	}()
}

func (p *proxy) isDown() bool { p.mu.Lock(); defer p.mu.Unlock(); return p.down }

func (p *proxy) serve(c net.Conn) {
	defer c.Close()
	up, err := net.Dial("tcp", s3Addr)
	if err != nil {
		return
	}
	defer up.Close()
	p.mu.Lock()
	if p.down {
		p.mu.Unlock()
		return
	}
	p.open[c], p.open[up] = true, true
	p.mu.Unlock()
	defer func() { p.mu.Lock(); delete(p.open, c); delete(p.open, up); p.mu.Unlock() }()
	go func() {
		defer c.Close()
		buf := make([]byte, 32<<10)
		for {
			n, err := up.Read(buf)
			if n > 0 {
				p.mu.Lock()
				cut := p.back > 0 && p.back <= int64(n)
				p.back = max(0, p.back-int64(n))
				p.mu.Unlock()
				if cut {
					p.setDown(true)
					return
				}
				if _, err := c.Write(buf[:n]); err != nil {
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()
	buf := make([]byte, 32<<10)
	for {
		n, err := c.Read(buf)
		if n > 0 {
			p.mu.Lock()
			p.sent += int64(n)
			cut := p.max > 0 && p.sent > p.max
			if cut {
				p.max = 0
			}
			p.mu.Unlock()
			if cut {
				p.setDown(true)
				return
			}
			if _, err := up.Write(buf[:n]); err != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}
