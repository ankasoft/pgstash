package backup

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const pgManifest = `{ "PostgreSQL-Backup-Manifest-Version": 2,
"System-Identifier": 7586000000000000001,
"Files": [
{ "Path": "backup_label", "Size": 227, "Last-Modified": "2026-12-22 14:00:00 GMT", "Checksum-Algorithm": "CRC32C", "Checksum": "aa" },
{ "Encoded-Path": "ff", "Size": 8192, "Last-Modified": "2026-12-22 14:00:00 GMT" }],
"WAL-Ranges": [
{ "Timeline": 3, "Start-LSN": "0/2000028", "End-LSN": "0/2000120" }],
"Manifest-Checksum": "bb"}
`

func spool(t *testing.T, manifest string, extra ...string) string {
	t.Helper()
	dir := t.TempDir()
	for _, n := range append([]string{"base.tar.zst", "pg_wal.tar"}, extra...) {
		os.WriteFile(filepath.Join(dir, n), nil, 0o600)
	}
	os.WriteFile(filepath.Join(dir, "backup_manifest"), []byte(manifest), 0o600)
	return dir
}

func TestCheckSpool(t *testing.T) {
	m, err := checkSpool(spool(t, pgManifest), "base.tar.zst", "pg_wal.tar")
	if err != nil {
		t.Fatal(err)
	}
	if m.SystemIdentifier != "7586000000000000001" || m.Timeline != 3 || m.EndLSN != "0/2000120" || m.FileCount != 2 || m.TotalBytes != 8419 {
		t.Errorf("got %+v", m)
	}
	if _, err := checkSpool(spool(t, pgManifest, "16384.tar.zst"), "base.tar.zst", "pg_wal.tar"); err == nil || !strings.Contains(err.Error(), "tablespace") {
		t.Errorf("a tablespace added during the backup: %v", err)
	}
	for _, bad := range []string{"", "[]", pgManifest[:len(pgManifest)-30], strings.Replace(pgManifest, `"System-Identifier": 7586000000000000001,`, "", 1)} {
		if _, err := checkSpool(spool(t, bad), "base.tar.zst", "pg_wal.tar"); err == nil {
			t.Errorf("accepted an invalid backup_manifest of %d bytes", len(bad))
		}
	}
}

func TestLeftoversAreRemovedCarefully(t *testing.T) {
	dir := t.TempDir()
	for _, n := range []string{"20261222T143000Z-k3v9x2ma", "important", "20261222"} {
		os.MkdirAll(filepath.Join(dir, n, "x"), 0o700)
	}
	if err := removeLeftovers(dir, nil, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	es, _ := os.ReadDir(dir)
	if len(es) != 2 || es[0].Name() != "20261222" || es[1].Name() != "important" {
		t.Errorf("left: %v", es)
	}
}
