package backup

import (
	"slices"
	"strings"
	"testing"

	"github.com/ankasoft/pgstash/internal/config"
	"github.com/ankasoft/pgstash/internal/pg"
	"github.com/ankasoft/pgstash/internal/schedule"
)

func TestOutside(t *testing.T) {
	i := &pg.Info{DataDirectory: "/data/", ConfigFiles: []string{"/data/postgresql.conf", "/data/link.conf", "/data2/x.conf", "/etc/hba.conf", "/etc/../etc/hba.conf", "odd"}}
	m := &pg.BackupManifest{Other: map[string]bool{"postgresql.conf": true}}
	if got := outside(i, m); !slices.Equal(got, []string{"/data/link.conf", "/data2/x.conf", "/etc/hba.conf"}) {
		t.Error(got)
	}
	if got := outside(i, nil); !slices.Equal(got, []string{"/data2/x.conf", "/etc/hba.conf"}) {
		t.Error(got)
	}
}

func TestNotes(t *testing.T) {
	m, err := pg.ReadBackupManifest(strings.NewReader(strings.Replace(pgManifest, `{ "Path": "backup_label"`,
		`{ "Path": "base/16384/20000_init", "Size": 0 }, { "Path": "base/16384/20001_init", "Size": 0 }, { "Path": "base/9/1_init", "Size": 0 },
 { "Path": "base/5/2_fsm", "Size": 0 }, { "Path": "pg_hba.conf", "Size": 0 }, { "Path": "pg_xact/0000", "Size": 0 }, { "Path": "backup_label"`, 1)))
	if err != nil {
		t.Fatal(err)
	}
	if !m.Other["pg_hba.conf"] || !m.Other["backup_label"] || len(m.Other) != 2 {
		t.Error(m.Other)
	}
	i := &pg.Info{Databases: map[string]string{"16384": "app", "5": "postgres"}}
	s := &Target{Server: &config.Server{Dump: schedule.DumpOff}}
	n := notes(s, i, m, Settings{Problem: "p"})
	if len(n) != 2 || !strings.HasPrefix(n[0], "UNLOGGED tables in app, the database with OID 9 are") || strings.Contains(n[0], "dumps") || n[1] != "p" {
		t.Errorf("%q", n)
	}
	if n := notes(s, i, &pg.BackupManifest{}, Settings{}); n != nil {
		t.Errorf("%q", n)
	}
}
