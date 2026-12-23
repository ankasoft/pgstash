package backup

import (
	"archive/tar"
	"bytes"
	"context"
	"fmt"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/ankasoft/pgstash/internal/pg"
	"github.com/ankasoft/pgstash/internal/schedule"
)

// Settings are the configuration files that pg_basebackup leaves out, because they
// are not in the data directory. Debian and Ubuntu keep all of them in /etc.
type Settings struct {
	Files []string // that were read
	Tar   []byte   // nil without files
	// Problem says which files are missing and why, for people.
	Problem string
}

// ReadSettings collects these files. A backup without them is still a good one, so
// it returns no error. m is the backup they go with, or nil.
func ReadSettings(ctx context.Context, t *Target, i *pg.Info, m *pg.BackupManifest) Settings {
	if i.DataDirectory == "" {
		return Settings{Problem: "pgstash can't see where PostgreSQL has its configuration files. Those outside the data directory are not backed up. Run this as a superuser: grant pg_read_all_settings to " + t.Conn.User}
	}
	id := ""
	if t.Container != nil {
		id = t.Container.ID
	}
	var s Settings
	var failed []string
	var buf bytes.Buffer
	w := tar.NewWriter(&buf)
	for _, f := range outside(i, m) {
		b, err := pg.ReadServerFile(ctx, id, f)
		if err == nil {
			err = w.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: strings.TrimPrefix(f, "/"), Mode: 0o600, Size: int64(len(b)), ModTime: time.Now().Truncate(time.Second)})
		}
		if err == nil {
			_, err = w.Write(b)
		}
		if err != nil {
			failed = append(failed, err.Error())
			continue
		}
		s.Files = append(s.Files, f)
	}
	if err := w.Close(); err == nil && len(s.Files) > 0 {
		s.Tar = buf.Bytes()
	}
	if len(failed) > 0 {
		s.Problem = "configuration files outside the data directory that are not backed up: " + strings.Join(failed, "; ")
	}
	return s
}

// outside returns the configuration files that are not in a backup. Without one, it
// goes by their place only. pg_basebackup also leaves out symbolic links.
func outside(i *pg.Info, m *pg.BackupManifest) []string {
	var out []string
	for _, f := range i.ConfigFiles {
		if f = path.Clean(f); !path.IsAbs(f) {
			continue
		}
		in, ok := strings.CutPrefix(f, strings.TrimSuffix(path.Clean(i.DataDirectory), "/")+"/")
		if ok && (m == nil || m.Other[in]) || slices.Contains(out, f) {
			continue
		}
		out = append(out, f)
	}
	return out
}

// notes are what people should know about a backup although nothing failed.
func notes(t *Target, i *pg.Info, m *pg.BackupManifest, s Settings) []string {
	var out []string
	if len(m.Unlogged) > 0 {
		var names []string
		for _, oid := range m.Unlogged {
			name := i.Databases[oid]
			if name == "" { // created since we asked
				name = "the database with OID " + oid
			}
			names = append(names, name)
		}
		slices.Sort(names)
		text := fmt.Sprintf("UNLOGGED tables in %s are restored empty: PostgreSQL leaves their content out of physical backups", strings.Join(names, ", "))
		if t.Server.Dump != schedule.DumpOff {
			text += ". Your dumps have it"
		}
		out = append(out, text)
	}
	if s.Problem != "" {
		out = append(out, s.Problem)
	}
	return out
}
