package pg

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// Conn says how to reach a running server.
type Conn struct {
	Host, User, Database string
	Port                 int
	PasswordFile         string
}

// Env returns libpq settings. The password stays in its file.
func (c Conn) Env() []string {
	e := []string{"PGHOST=" + c.Host, "PGPORT=" + strconv.Itoa(c.Port), "PGUSER=" + c.User, "PGCONNECT_TIMEOUT=15", "PGAPPNAME=pgstash"}
	if c.PasswordFile != "" {
		e = append(e, "PGPASSFILE="+c.PasswordFile)
	}
	return e
}

// Mounts returns the files a containerized client needs.
func (c Conn) Mounts() []Mount {
	if c.PasswordFile == "" {
		return nil
	}
	return []Mount{{Path: c.PasswordFile, ReadOnly: true}}
}

// Info describes a running server.
type Info struct {
	VersionNum     int      `json:"version_num"`
	Version        string   `json:"version"`
	InRecovery     bool     `json:"in_recovery"`
	Tablespaces    []string `json:"tablespaces"`
	DataChecksums  bool     `json:"data_checksums"`
	Superuser      string   `json:"superuser"`
	CanReplicate   bool     `json:"can_replicate"`
	WALLevel       string   `json:"wal_level"`
	UnloggedTables int      `json:"unlogged_tables"` // in the connected database only
}

const probeSQL = `select json_build_object(
 'version_num', current_setting('server_version_num')::int,
 'version', split_part(current_setting('server_version'), ' ', 1),
 'in_recovery', pg_is_in_recovery(),
 'tablespaces', (select coalesce(json_agg(spcname order by spcname), '[]') from pg_tablespace where spcname not in ('pg_default','pg_global')),
 'data_checksums', current_setting('data_checksums') = 'on',
 'superuser', (select rolname from pg_roles where oid = 10),
 'can_replicate', (select rolsuper or rolreplication from pg_roles where rolname = current_user),
 'wal_level', current_setting('wal_level'),
 'unlogged_tables', (select count(*) from pg_class where relkind = 'r' and relpersistence = 'u'))`

// Probe asks a running server about itself.
func Probe(ctx context.Context, r Runner, c Conn) (*Info, error) {
	var out bytes.Buffer
	err := r.Run(ctx, Tool{Name: "psql", Args: append(append([]string{}, psqlArgs...), "-d", c.Database, "-c", probeSQL), Env: c.Env(), Mounts: c.Mounts(), Stdout: &out})
	if err != nil {
		return nil, err
	}
	var i Info
	if err := json.Unmarshal(out.Bytes(), &i); err != nil {
		return nil, fmt.Errorf("unexpected answer from the server: %w", err)
	}
	return &i, nil
}

// Supported explains why a server can't be backed up, or returns nil.
func (i *Info) Supported() error {
	switch major := i.VersionNum / 10000; {
	case major < 17 || major > 19:
		return fmt.Errorf("PostgreSQL %d is not supported; pgstash works with 17, 18 and 19", major)
	case i.InRecovery:
		return errors.New("this server is a standby; back up the primary instead")
	case len(i.Tablespaces) > 0:
		return fmt.Errorf("this server has extra tablespaces (%s), which are not supported yet because restoring them can touch their original location", strings.Join(i.Tablespaces, ", "))
	case !i.CanReplicate:
		return errors.New("the backup user needs the REPLICATION attribute")
	case i.WALLevel == "minimal":
		return errors.New("wal_level is minimal; it must be replica or logical")
	}
	return nil
}

// BackupManifest is the part of PostgreSQL's backup_manifest pgstash uses.
type BackupManifest struct {
	SystemIdentifier string
	Timeline         int
	StartLSN, EndLSN string
	FileCount        int
	TotalBytes       int64
}

// ReadBackupManifest reads a backup_manifest without holding its file list in
// memory.
func ReadBackupManifest(r io.Reader) (*BackupManifest, error) {
	d := json.NewDecoder(r)
	d.UseNumber()
	m := &BackupManifest{}
	fail := func(err error) (*BackupManifest, error) {
		return nil, fmt.Errorf("backup_manifest is not valid: %w", err)
	}
	if t, err := d.Token(); err != nil || t != json.Delim('{') {
		return fail(errors.Join(err, errors.New("expected an object")))
	}
	checksum := false
	for d.More() {
		k, err := d.Token()
		if err != nil {
			return fail(err)
		}
		switch k {
		case "System-Identifier":
			var n json.Number
			if err := d.Decode(&n); err != nil {
				return fail(err)
			}
			m.SystemIdentifier = n.String()
		case "Files":
			if _, err := d.Token(); err != nil {
				return fail(err)
			}
			for d.More() {
				var f struct{ Size int64 }
				if err := d.Decode(&f); err != nil {
					return fail(err)
				}
				m.FileCount++
				m.TotalBytes += f.Size
			}
			if _, err := d.Token(); err != nil {
				return fail(err)
			}
		case "WAL-Ranges":
			var w []struct {
				Timeline int
				Start    string `json:"Start-LSN"`
				End      string `json:"End-LSN"`
			}
			if err := d.Decode(&w); err != nil {
				return fail(err)
			}
			if len(w) != 1 {
				return fail(fmt.Errorf("it covers %d WAL ranges, expected 1", len(w)))
			}
			m.Timeline, m.StartLSN, m.EndLSN = w[0].Timeline, w[0].Start, w[0].End
		case "Manifest-Checksum":
			checksum = true
			fallthrough
		default:
			var skip json.RawMessage
			if err := d.Decode(&skip); err != nil {
				return fail(err)
			}
		}
	}
	if _, err := d.Token(); err != nil {
		return fail(err)
	}
	if !checksum || m.SystemIdentifier == "" || m.StartLSN == "" || m.FileCount == 0 {
		return fail(errors.New("it is incomplete"))
	}
	return m, nil
}

// CheckVersion makes sure the available programs match a backup. PostgreSQL
// can only open a data directory of its own major version.
func CheckVersion(ctx context.Context, r Runner, major int) error {
	var out bytes.Buffer
	if err := r.Run(ctx, Tool{Name: "pg_verifybackup", Args: []string{"--version"}, Stdout: &out}); err != nil {
		return err
	}
	f := strings.Fields(out.String()) // pg_verifybackup (PostgreSQL) 18.1 (Debian ...)
	if len(f) < 3 {
		return fmt.Errorf("unexpected version output %q", out.String())
	}
	digits := strings.IndexFunc(f[2], func(r rune) bool { return r < '0' || r > '9' })
	if digits < 0 {
		digits = len(f[2])
	}
	if got := f[2][:digits]; got != strconv.Itoa(major) {
		return fmt.Errorf("this backup needs the programs of PostgreSQL %d, but these are version %s", major, f[2])
	}
	return nil
}
