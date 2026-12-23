// Package setup prepares a PostgreSQL server for backups.
package setup

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ankasoft/pgstash/internal/pg"
)

// Server is a PostgreSQL server that was found on this machine.
type Server struct {
	Container string // the name of its Docker container, or empty
	Image     string
	Superuser string
	SocketDir string // native only
	Port      int
	BinDir    string // native only, empty if the programs are in PATH
}

// Label describes the server for people.
func (s Server) Label() string {
	if s.Container != "" {
		return "Docker container " + s.Container + " (" + s.Image + ")"
	}
	return fmt.Sprintf("installed on this machine, port %d (%s)", s.Port, s.SocketDir)
}

// SocketDirs are where native servers listen.
var SocketDirs = []string{"/var/run/postgresql", "/tmp"}

// Find looks for running servers.
func Find(ctx context.Context) []Server {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	var out []Server
	if ids, err := exec.CommandContext(ctx, "docker", "ps", "-q", "--no-trunc").Output(); err == nil {
		for _, id := range strings.Fields(string(ids)) {
			if s, ok := container(ctx, id); ok {
				out = append(out, s)
			}
		}
	}
	seen := map[string]bool{}
	for _, dir := range SocketDirs {
		if real, err := filepath.EvalSymlinks(dir); err != nil || seen[real] {
			continue
		} else {
			seen[real] = true
		}
		socks, _ := filepath.Glob(filepath.Join(dir, ".s.PGSQL.*"))
		for _, f := range socks {
			port, err := strconv.Atoi(strings.TrimPrefix(filepath.Base(f), ".s.PGSQL."))
			if err != nil { // the .lock file next to it
				continue
			}
			out = append(out, Server{Superuser: "postgres", SocketDir: dir, Port: port})
		}
	}
	return out
}

// container recognises PostgreSQL by what the official image and those built on it
// have in their environment.
func container(ctx context.Context, id string) (Server, bool) {
	b, err := exec.CommandContext(ctx, "docker", "inspect", "--format",
		`{"name":{{json .Name}},"image":{{json .Config.Image}},"env":{{json .Config.Env}},"labels":{{json .Config.Labels}}}`, id).Output()
	var c struct {
		Name, Image string
		Env         []string
		Labels      map[string]string
	}
	if err != nil || json.Unmarshal(b, &c) != nil || c.Labels["com.ankasoft.pgstash.scope"] != "" {
		return Server{}, false
	}
	s := Server{Container: strings.TrimPrefix(c.Name, "/"), Image: c.Image, Superuser: "postgres", Port: 5432}
	found := false
	for _, e := range c.Env {
		k, v, _ := strings.Cut(e, "=")
		switch k {
		case "PG_MAJOR":
			found = true
		case "POSTGRES_USER":
			if v != "" {
				s.Superuser = v
			}
		case "PGPORT":
			if p, err := strconv.Atoi(v); err == nil {
				s.Port = p
			}
		}
	}
	return s, found
}

// sql runs a script as the superuser, through the server's own socket.
func (s Server) sql(ctx context.Context, script string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	psql := []string{"-X", "-A", "-t", "-q", "-w", "-v", "ON_ERROR_STOP=1", "-U", s.Superuser, "-p", strconv.Itoa(s.Port), "-d", "postgres", "-f", "-"}
	var cmd *exec.Cmd
	switch {
	case s.Container != "":
		cmd = exec.CommandContext(ctx, "docker", append([]string{"exec", "-i", "-u", "postgres", s.Container, "psql"}, psql...)...)
	case os.Geteuid() == 0:
		cmd = exec.CommandContext(ctx, "runuser", append([]string{"-u", "postgres", "--", filepath.Join(s.BinDir, "psql"), "-h", s.SocketDir}, psql...)...)
	default:
		cmd = exec.CommandContext(ctx, filepath.Join(s.BinDir, "psql"), append([]string{"-h", s.SocketDir}, psql...)...)
	}
	if s.Container == "" {
		cmd.Dir = "/" // the postgres account may not enter ours
	}
	cmd.Env = pg.Environ()
	var out, errs bytes.Buffer
	cmd.Stdin, cmd.Stdout, cmd.Stderr = strings.NewReader(script), &out, &errs
	if err := cmd.Run(); err != nil {
		if t := strings.TrimSpace(errs.String()); t != "" {
			return "", errors.New(t)
		}
		return "", err
	}
	return strings.TrimSpace(out.String()), nil
}

// Info is what the setup has to know about a server.
type Info struct {
	Version     string   `json:"version"`
	VersionNum  int      `json:"version_num"`
	InRecovery  bool     `json:"in_recovery"`
	Checksums   bool     `json:"checksums"`
	Summaries   bool     `json:"summaries"`
	WALLevel    string   `json:"wal_level"`
	Tablespaces int      `json:"tablespaces"`
	Bytes       int64    `json:"bytes"`
	Roles       []string `json:"roles"` // that begin like ours
	SystemID    string   `json:"system_id"`
}

// Role is the account that pgstash connects as.
const Role = "pgstash"

// Look asks a server about itself, as its superuser.
func (s *Server) Look(ctx context.Context) (*Info, error) {
	out, err := s.sql(ctx, `select json_build_object(
 'version', split_part(current_setting('server_version'), ' ', 1), 'version_num', current_setting('server_version_num')::int,
 'in_recovery', pg_is_in_recovery(), 'checksums', current_setting('data_checksums') = 'on',
 'summaries', coalesce(current_setting('summarize_wal', true), 'off') = 'on', 'wal_level', current_setting('wal_level'),
 'tablespaces', (select count(*) from pg_tablespace where spcname not in ('pg_default','pg_global')),
 'system_id', (select system_identifier::text from pg_control_system()),
 'bytes', (select sum(pg_database_size(oid)) from pg_database),
 'roles', (select coalesce(json_agg(rolname), '[]') from pg_roles where rolname like '`+Role+`%'));`)
	if err != nil {
		return nil, err
	}
	var i Info
	if err := json.Unmarshal([]byte(out), &i); err != nil {
		return nil, fmt.Errorf("unexpected answer from the server: %w", err)
	}
	if s.Container == "" {
		for _, d := range []string{"/usr/lib/postgresql/%d/bin", "/usr/pgsql-%d/bin"} {
			d = fmt.Sprintf(d, i.VersionNum/10000)
			if _, err := os.Stat(filepath.Join(d, "pg_basebackup")); err == nil {
				s.BinDir = d
			}
		}
	}
	return &i, nil
}

// Problem says why this server can't be backed up, or returns nil.
func (i *Info) Problem() error {
	switch major := i.VersionNum / 10000; {
	case major < 17 || major > 19:
		return fmt.Errorf("PostgreSQL %d is not supported; pgstash works with 17, 18 and 19", major)
	case i.InRecovery:
		return errors.New("this server is a standby; back up the primary instead")
	case i.Tablespaces > 0:
		return errors.New("this server has extra tablespaces, which are not supported yet")
	case i.WALLevel == "minimal":
		return errors.New("wal_level is minimal. Set it to replica and restart the server first")
	}
	return nil
}

// NewRole returns a name for the account that doesn't exist yet. An existing one
// is never changed: something else may use it.
func (i *Info) NewRole() string {
	name := Role
	for n := 2; slices.Contains(i.Roles, name); n++ {
		name = fmt.Sprintf("%s_%d", Role, n)
	}
	return name
}

// NewPassword returns a random password.
func NewPassword() string { return rand.Text() }

var roleRE = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`)

// CreateRole returns the statement that creates the account. The password is only in
// it as a verifier, so it can't end up in the server's log.
func CreateRole(role, password string) (string, error) {
	if !roleRE.MatchString(role) {
		return "", fmt.Errorf("%q can't be used as a role name", role)
	}
	v, err := verifier(password)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("create role %s login replication password '%s';", role, v), nil
}

// Settings returns what else a server needs. Running it twice does no harm.
func Settings(role string, summaries, dumps bool) []string {
	// To find configuration files that are not in the data directory.
	out := []string{fmt.Sprintf("grant pg_read_all_settings to %s;", role)}
	if dumps {
		out = append(out, fmt.Sprintf("grant pg_read_all_data to %s;", role))
	}
	if !summaries {
		out = append(out, "alter system set summarize_wal = on;", "select pg_reload_conf();")
	}
	return out
}

// Explain returns all statements for people.
func Explain(role string, summaries, dumps bool) []string {
	return append([]string{"create role " + role + " login replication password '(random)';"}, Settings(role, summaries, dumps)...)
}

// Prepare runs statements as the superuser.
func (s Server) Prepare(ctx context.Context, statements ...string) error {
	_, err := s.sql(ctx, strings.Join(statements, "\n"))
	return err
}

// verifier computes what PostgreSQL stores for a password (RFC 5803).
func verifier(password string) (string, error) {
	const rounds = 4096
	salt := make([]byte, 16)
	rand.Read(salt)
	salted, err := pbkdf2.Key(sha256.New, password, salt, rounds, sha256.Size)
	if err != nil {
		return "", err
	}
	sum := func(key []byte, text string) []byte {
		h := hmac.New(sha256.New, key)
		h.Write([]byte(text))
		return h.Sum(nil)
	}
	stored := sha256.Sum256(sum(salted, "Client Key"))
	b64 := base64.StdEncoding.EncodeToString
	return fmt.Sprintf("SCRAM-SHA-256$%d:%s$%s:%s", rounds, b64(salt), b64(stored[:]), b64(sum(salted, "Server Key"))), nil
}

// HBALines are what pg_hba.conf needs if it doesn't let the new role in.
func HBALines(role string, dumps bool) []string {
	out := []string{"host  replication  " + role + "  127.0.0.1/32  scram-sha-256", "host  postgres     " + role + "  127.0.0.1/32  scram-sha-256"}
	if dumps {
		out[1] = "host  all          " + role + "  127.0.0.1/32  scram-sha-256"
	}
	return out
}
