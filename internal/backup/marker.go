package backup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/ankasoft/pgstash/internal/pg"
	"github.com/ankasoft/pgstash/internal/repo"
)

// A server that was put back from an older backup or disk snapshot keeps its
// system identifier and timeline. PostgreSQL then accepts an incremental backup
// on top of one from the abandoned history, every check passes, and the
// restored data is wrong. So after each backup we leave a marker in the server
// itself, and only backups named there may become parents.
//
// The marker is the name of a physical replication slot. The slot reserves no
// WAL and needs no rights beyond REPLICATION. pg_basebackup never copies slots,
// so a restored server has no marker; a disk snapshot brings back the old one.
//
//	pgstash_<hash of the server's name>_<random part of a backup ID>_...
//
// It names the new backup, one that is still being uploaded, and the newest of
// each class.

func markerPrefix(server string) string {
	h := sha256.Sum256([]byte(server))
	return "pgstash_" + hex.EncodeToString(h[:3]) + "_"
}

func markOf(id string) string { return id[strings.LastIndexByte(id, '-')+1:] }

// marked returns the marks of all backups that are part of the server's history.
func marked(slots []string, server string) map[string]bool {
	out := map[string]bool{}
	for _, s := range slots {
		if rest, ok := strings.CutPrefix(s, markerPrefix(server)); ok {
			for _, m := range strings.Split(rest, "_") {
				out[m] = true
			}
		}
	}
	return out
}

// HasMarker returns whether a server already has its marker among its slots.
func HasMarker(slots []string, server string) bool { return len(marked(slots, server)) > 0 }

var errMarker = errors.New("the server was restarted or rolled back during the backup, or it has too few free replication slots (max_replication_slots)")

// writeMarker adds a finished backup to the marker and keeps the backups that
// may still become parents. It returns the marks found before the change.
//
// It must run after the backup was read: a marker written earlier could survive
// in a disk snapshot that doesn't contain the start of the backup. And it must
// be the same server process that we asked before the backup: if the server was
// rolled back in between, the marker would vouch for a history it doesn't have.
// Reverting a virtual machine with its memory doesn't restart the server, but it
// does move its WAL position back.
func writeMarker(ctx context.Context, t *Target, i *pg.Info, b *repo.Manifest, uploading, published []*repo.Manifest) (map[string]bool, error) {
	prefix := markerPrefix(t.Server.Name)
	same := fmt.Sprintf("(extract(epoch from pg_postmaster_start_time())::text = '%s' and pg_current_wal_lsn() >= '%s')", i.StartTime, b.Postgres.EndLSN)
	out, err := t.Conn.SQL(ctx, t.Runner, fmt.Sprintf("select %s;\nselect slot_name from pg_replication_slots where starts_with(slot_name, '%s');", same, prefix))
	if err != nil {
		return map[string]bool{}, err
	}
	f := strings.Fields(out)
	if len(f) == 0 || f[0] != "t" {
		return map[string]bool{}, errMarker
	}
	old := f[1:]
	before := marked(old, t.Server.Name)
	marks := chooseMarks(b, uploading, published, before)
	// If this is interrupted, both slots stay. That is harmless, because both
	// are true, and the next backup removes them.
	name := prefix + strings.Join(marks, "_")
	// Never take the last slot: the next backup needs one to run.
	room := fmt.Sprintf("(select count(*) from pg_replication_slots) + 2 - %d <= current_setting('max_replication_slots')::int", len(old))
	var q strings.Builder
	fmt.Fprintf(&q, "select %s and %s as ok \\gset\n\\if :ok\n", same, room)
	fmt.Fprintf(&q, "select 'created' from pg_create_physical_replication_slot('%s');\n", name)
	for _, o := range old {
		fmt.Fprintf(&q, "select pg_drop_replication_slot('%s');\n", o)
	}
	q.WriteString("\\endif\n")
	out, err = t.Conn.SQL(ctx, t.Runner, q.String())
	if err == nil && !strings.Contains(out, "created") {
		err = errMarker
	}
	return before, err
}

// maxMarks is how many backups fit into a slot name of 63 bytes.
const maxMarks = 5

// chooseMarks returns the marks of all backups that may become parents, the most
// useful ones first. The newest frequent one comes last, because the new backup
// normally takes its place.
func chooseMarks(b *repo.Manifest, uploading, published []*repo.Manifest, before map[string]bool) []string {
	marks := []string{markOf(b.ID)}
	for _, m := range append(slices.Clone(uploading), newestOfEach(published, before)...) {
		if k := markOf(m.ID); before[k] && !slices.Contains(marks, k) && len(marks) < maxMarks {
			marks = append(marks, k)
		}
	}
	return marks
}

// newestOfEach returns the newest marked backup of each class. Older ones are
// never chosen as a parent.
func newestOfEach(ms []*repo.Manifest, marks map[string]bool) []*repo.Manifest {
	var out []*repo.Manifest
	for _, class := range repo.Classes {
		for _, m := range slices.Backward(ms) {
			if m.Class == class && marks[markOf(m.ID)] {
				out = append(out, m)
				break
			}
		}
	}
	return out
}
