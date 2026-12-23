package state

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"github.com/ankasoft/pgstash/internal/repo"
)

// A request is a backup someone asked for. It is a file next to the state, so
// that the pgstash that takes scheduled backups can take this one as well,
// without a second one getting in its way.
type request struct {
	Class string    `json:"class"`
	At    time.Time `json:"at"`
}

// maxRequest is how long a request counts. A full backup that starts days later,
// in the middle of the day, would be a surprise.
const maxRequest = 12 * time.Hour

func requestFile(dir string) string { return filepath.Join(dir, "request.json") }

// Ask requests a backup of some class. It replaces an earlier request.
func Ask(dir, class string, now time.Time) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	b, err := json.Marshal(request{class, now})
	if err != nil {
		return err
	}
	f := requestFile(dir)
	if err := os.WriteFile(f+".tmp", b, 0o600); err != nil {
		return err
	}
	return os.Rename(f+".tmp", f)
}

// Asked returns the class of the backup that was requested, or an empty string.
func Asked(dir string, now time.Time) string {
	b, err := os.ReadFile(requestFile(dir))
	var r request
	if err != nil || json.Unmarshal(b, &r) != nil || now.Sub(r.At) > maxRequest || r.At.Sub(now) > time.Hour {
		return ""
	}
	for _, c := range append([]string{repo.ClassDump}, repo.Classes...) {
		if r.Class == c {
			return c
		}
	}
	return ""
}

// Answered removes the request, because the backup starts or isn't wanted anymore.
func Answered(dir string) { os.Remove(requestFile(dir)) }
