package pg

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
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
	VersionNum    int               `json:"version_num"`
	Version       string            `json:"version"`
	InRecovery    bool              `json:"in_recovery"`
	Tablespaces   []string          `json:"tablespaces"`
	DataChecksums bool              `json:"data_checksums"`
	Superuser     string            `json:"superuser"`
	CanReplicate  bool              `json:"can_replicate"`
	WALLevel      string            `json:"wal_level"`
	Databases     map[string]string `json:"databases"` // names by OID

	// Both are empty if the user may not see them.
	DataDirectory string   `json:"data_directory"`
	ConfigFiles   []string `json:"config_files"`

	SystemIdentifier string `json:"system_identifier"`
	StartTime        string `json:"start_time"` // when the server was started
	CurrentLSN       string `json:"current_lsn"`
	Timeline         int    `json:"timeline"`
	SummarizeWAL     bool   `json:"summarize_wal"`
	// SummariesFrom is where the unbroken run of WAL summaries starts that
	// reaches the newest one. Empty if there are none.
	SummariesFrom string   `json:"summaries_from"`
	Slots         []string `json:"slots"` // physical replication slots
	FreeSlots     int      `json:"free_slots"`
	FreeSenders   int      `json:"free_senders"` // connections for replication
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
 'databases', (select json_object_agg(oid::text, datname) from pg_database),
 'data_directory', coalesce((select setting from pg_settings where name = 'data_directory'), ''),
 'config_files', (select coalesce(json_agg(f order by f), '[]') from
  (select setting from pg_settings where name in ('config_file','hba_file','ident_file') union select sourcefile from pg_settings) s(f) where f <> ''),
 'system_identifier', (select system_identifier::text from pg_control_system()),
 'timeline', (select timeline_id from pg_control_checkpoint()),
 'start_time', extract(epoch from pg_postmaster_start_time())::text,
 'current_lsn', case when pg_is_in_recovery() then '0/0' else pg_current_wal_lsn()::text end,
 'free_slots', current_setting('max_replication_slots')::int - (select count(*) from pg_replication_slots),
 'free_senders', current_setting('max_wal_senders')::int - (select count(*) from pg_stat_replication),
 'slots', (select coalesce(json_agg(slot_name), '[]') from pg_replication_slots where slot_type = 'physical'));
select current_setting('server_version_num')::int >= 170000 as has_summaries \gset
\if :has_summaries
select json_build_object('summarize_wal', current_setting('summarize_wal') = 'on',
 'summaries_from', coalesce((select max(start_lsn) filter (where prev is distinct from start_lsn)::text
  from (select start_lsn, lag(end_lsn) over (order by start_lsn, end_lsn) as prev from pg_available_wal_summaries()
        where tli = (select timeline_id from pg_control_checkpoint())) s), ''));
\endif
`

// Probe asks a running server about itself.
func Probe(ctx context.Context, r Runner, c Conn) (*Info, error) {
	out, err := c.SQL(ctx, r, probeSQL)
	if err != nil {
		return nil, err
	}
	var i Info
	d := json.NewDecoder(strings.NewReader(out)) // one or two objects
	for {
		if err := d.Decode(&i); err == io.EOF {
			return &i, nil
		} else if err != nil {
			return nil, fmt.Errorf("unexpected answer from the server: %w", err)
		}
	}
}

// SQL runs a psql script on the server.
func (c Conn) SQL(ctx context.Context, r Runner, script string) (string, error) {
	var out bytes.Buffer
	err := r.Run(ctx, Tool{Name: "psql", Args: append(slices.Clone(psqlArgs), "-d", c.Database, "-f", "-"), Env: c.Env(), Mounts: c.Mounts(), Stdin: strings.NewReader(script), Stdout: &out})
	return out.String(), err
}

// Identify connects like pg_basebackup does, for which pg_hba.conf has its own rules,
// and returns the system identifier.
func (c Conn) Identify(ctx context.Context, r Runner) (string, error) {
	var out bytes.Buffer
	err := r.Run(ctx, Tool{Name: "psql", Args: append(slices.Clone(psqlArgs), "-d", "dbname=replication replication=true", "-c", "IDENTIFY_SYSTEM"), Env: c.Env(), Mounts: c.Mounts(), Stdout: &out})
	id, _, _ := strings.Cut(strings.TrimSpace(out.String()), "|")
	return id, err
}

// SupportedVersion explains why no backup is possible, or returns nil.
func (i *Info) SupportedVersion() error {
	if major := i.VersionNum / 10000; major < 17 || major > 19 {
		return fmt.Errorf("PostgreSQL %d is not supported; pgstash works with 17, 18 and 19", major)
	}
	return nil
}

// Supported explains why a physical backup is not possible, or returns nil.
func (i *Info) Supported() error {
	if err := i.SupportedVersion(); err != nil {
		return err
	}
	switch {
	case i.InRecovery:
		return errors.New("this server is a standby; back up the primary instead")
	case len(i.Tablespaces) > 0:
		return fmt.Errorf("this server has extra tablespaces (%s), which are not supported yet because restoring them can touch their original location", strings.Join(i.Tablespaces, ", "))
	case !i.CanReplicate:
		return errors.New("the backup user needs the REPLICATION attribute")
	case i.WALLevel == "minimal":
		return errors.New("wal_level is minimal; it must be replica or logical")
	case i.FreeSlots < 1:
		return errors.New("all replication slots are in use; a backup needs a free one while it runs. Raise max_replication_slots")
	}
	return nil
}

// Beside explains why a second backup can't run beside a full one, or returns nil. Each
// needs a slot and two connections, and the marker of either needs a slot for a moment.
// The full one may not have taken its second connection yet.
func (i *Info) Beside() error {
	if i.FreeSlots < 2 || i.FreeSenders < 3 {
		return errors.New("a small backup can't be taken while a full one is being read: it needs two free replication slots and three free replication connections. Raise max_replication_slots and max_wal_senders, for example to 10")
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

	// Unlogged holds the OIDs of the databases with unlogged tables.
	Unlogged []string
	// Other holds the files that are not part of PostgreSQL's own directories.
	Other map[string]bool
}

// unloggedRE matches files that only unlogged tables and their indexes have. They
// tell about all databases, without connecting to any.
var unloggedRE = regexp.MustCompile(`^base/([0-9]+)/[0-9]+_init$`)

// ReadBackupManifest reads a backup_manifest without holding its file list in
// memory.
func ReadBackupManifest(r io.Reader) (*BackupManifest, error) {
	d := json.NewDecoder(r)
	d.UseNumber()
	m := &BackupManifest{Other: map[string]bool{}}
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
				var f struct {
					Path string
					Size int64
				}
				if err := d.Decode(&f); err != nil {
					return fail(err)
				}
				m.FileCount++
				m.TotalBytes += f.Size
				if u := unloggedRE.FindStringSubmatch(f.Path); u != nil && !slices.Contains(m.Unlogged, u[1]) {
					m.Unlogged = append(m.Unlogged, u[1])
				}
				own := strings.HasPrefix(f.Path, "base/") || strings.HasPrefix(f.Path, "global/") || strings.HasPrefix(f.Path, "pg_")
				if f.Path != "" && (!own || strings.HasSuffix(f.Path, ".conf")) {
					m.Other[f.Path] = true
				}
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
// can only open a data directory of its own major version, but newer programs
// can read older dumps.
func CheckVersion(ctx context.Context, r Runner, major int, newerIsFine bool) error {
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
	got, _ := strconv.Atoi(f[2][:digits])
	if got != major && !(newerIsFine && got > major) {
		return fmt.Errorf("this backup needs the programs of PostgreSQL %d, but these are version %s", major, f[2])
	}
	return nil
}
