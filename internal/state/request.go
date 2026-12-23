package state

import (
	"encoding/json"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/ankasoft/pgstash/internal/repo"
)

// A request is a backup someone asked for. It is a file next to the state, so
// that the pgstash that takes scheduled backups can take this one as well,
// without a second one getting in its way.
type request struct {
	ID    string    `json:"id"`
	Class string    `json:"class"`
	At    time.Time `json:"at"`
}

// maxRequest is how long a request counts. A full backup that starts days later,
// in the middle of the day, would be a surprise.
const maxRequest = 12 * time.Hour

func requestFile(dir string) string { return filepath.Join(dir, "request.json") }

// lockRequest waits until no other process changes the request. The lock is held
// for moments only.
func lockRequest(dir string) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(dir, "request.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	for {
		if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != syscall.EINTR {
			break
		}
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// Ask requests a backup of some class. It replaces an earlier request.
func Ask(dir, class string, now time.Time) (id string, err error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	id = repo.NewID(now)
	b, err := json.Marshal(request{id, class, now})
	if err != nil {
		return "", err
	}
	l, err := lockRequest(dir)
	if err != nil {
		return "", err
	}
	defer l.Close()
	f := requestFile(dir)
	if err := os.WriteFile(f+".tmp", b, 0o600); err != nil {
		return "", err
	}
	return id, os.Rename(f+".tmp", f)
}

// Asked returns the class of the backup that was requested and the ID of the
// request, or empty strings.
func Asked(dir string, now time.Time) (class, id string) {
	b, err := os.ReadFile(requestFile(dir))
	var r request
	if err != nil || json.Unmarshal(b, &r) != nil || now.Sub(r.At) > maxRequest || r.At.Sub(now) > time.Hour {
		return "", ""
	}
	for _, c := range append([]string{repo.ClassDump}, repo.Classes...) {
		if r.Class == c {
			return c, r.ID
		}
	}
	return "", ""
}

// Answered removes a request, because the backup starts or isn't wanted anymore.
// A newer one that has replaced it stays. It returns false if the request was gone
// already.
func Answered(dir, id string) bool {
	l, err := lockRequest(dir)
	if err != nil {
		return false
	}
	defer l.Close()
	var r request
	if b, err := os.ReadFile(requestFile(dir)); err == nil && json.Unmarshal(b, &r) == nil && r.ID == id {
		return os.Remove(requestFile(dir)) == nil
	}
	return false
}
