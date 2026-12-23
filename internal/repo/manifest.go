// Package repo implements the repository format described in docs/format.md.
package repo

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// FormatVersion is the version of the manifest written by this build.
const FormatVersion = 1

// ManifestName is the object that makes a backup exist.
const ManifestName = "manifest.json"

// Classes of backups, each kept for a different time. All but full are
// incremental: they hold what changed since another backup, their parent.
const (
	ClassFull     = "full"
	ClassDaily    = "daily"    // since the last full backup
	ClassHourly4  = "hourly4"  // since the last daily or full backup
	ClassFrequent = "frequent" // since the last backup of any class

	// ClassDump is a logical backup, made with pg_dump. It has nothing to do
	// with the chain of the others.
	ClassDump = "dump"
)

// Classes lists the physical backup classes, longest kept first.
var Classes = []string{ClassFull, ClassDaily, ClassHourly4, ClassFrequent}

// MaxChain is the largest number of backups one restore may need.
const MaxChain = 32

// Ref locates another backup of the same server.
type Ref struct {
	Class string `json:"class"`
	ID    string `json:"id"`
}

// Manifest describes one published backup.
type Manifest struct {
	Format      int        `json:"format"`
	ToolVersion string     `json:"tool_version"`
	ID          string     `json:"id"`
	Server      string     `json:"server"`
	Class       string     `json:"class"`
	Ancestors   []Ref      `json:"ancestors,omitempty"` // needed to restore this one; full backup first, parent last
	StartedAt   time.Time  `json:"started_at"`
	EndedAt     time.Time  `json:"ended_at"` // the moment a physical backup restores to
	UploadedAt  time.Time  `json:"uploaded_at"`
	Postgres    Postgres   `json:"postgres"`
	Encryption  Encryption `json:"encryption"`
	Files       []File     `json:"files"`
	// Extras are files that nobody needs to restore the data. A backup is good
	// without them, so a missing one is not an error.
	Extras []File `json:"extras,omitempty"`
}

// Postgres describes the server a backup came from.
type Postgres struct {
	Version          string `json:"version"`
	VersionNum       int    `json:"version_num"`
	SystemIdentifier string `json:"system_identifier"`
	Timeline         int    `json:"timeline"`
	StartLSN         string `json:"start_lsn"`
	EndLSN           string `json:"end_lsn"`
	DataChecksums    bool   `json:"data_checksums"`
	Superuser        string `json:"superuser"`
	Arch             string `json:"arch,omitempty"`
	Image            string `json:"image,omitempty"`
	ImageDigest      string `json:"image_digest,omitempty"`
	RestoredBytes    int64  `json:"restored_bytes"` // size of the unpacked files without WAL
	// ManifestSHA256 is the hash of PostgreSQL's own backup manifest. The server
	// needs that file for the next incremental backup and keeps a copy.
	ManifestSHA256 string `json:"manifest_sha256"`
}

// Major returns the major version, for example 18.
func (p Postgres) Major() int { return p.VersionNum / 10000 }

// Ref returns the location of this backup.
func (m *Manifest) Ref() Ref { return Ref{m.Class, m.ID} }

// ParseLSN converts a WAL position such as 0/2000028.
func ParseLSN(s string) (uint64, error) {
	hi, lo, ok := strings.Cut(s, "/")
	h, err1 := strconv.ParseUint(hi, 16, 32)
	l, err2 := strconv.ParseUint(lo, 16, 32)
	if !ok || err1 != nil || err2 != nil {
		return 0, fmt.Errorf("invalid WAL position %q", s)
	}
	return h<<32 | l, nil
}

// Encryption names the keys that open a backup.
type Encryption struct {
	Scheme     string   `json:"scheme"`
	Recipients []string `json:"recipients"`
}

// File is one encrypted stream, stored as one or more objects.
type File struct {
	Name    string   `json:"name"`
	Objects []Object `json:"objects"`
}

// Object is one piece of an encrypted stream.
type Object struct {
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// StoredBytes returns the total size of all objects.
func (m *Manifest) StoredBytes() int64 {
	var n int64
	for _, f := range slices.Concat(m.Files, m.Extras) {
		for _, o := range f.Objects {
			n += o.Size
		}
	}
	return n
}

// File returns the named file, or nil.
func (m *Manifest) File(name string) *File {
	for _, fs := range [][]File{m.Files, m.Extras} {
		for i := range fs {
			if fs[i].Name == name {
				return &fs[i]
			}
		}
	}
	return nil
}

const idAlphabet = "abcdefghijkmnpqrstuvwxyz23456789"

// NewID returns a new backup ID. IDs sort by time and are never reused.
func NewID(t time.Time) string {
	b := make([]byte, 8)
	rand.Read(b)
	for i := range b {
		b[i] = idAlphabet[int(b[i])%len(idAlphabet)]
	}
	return t.UTC().Format("20060102T150405Z") + "-" + string(b)
}

var (
	idRE     = regexp.MustCompile(`^\d{8}T\d{6}Z-[a-z0-9]{8}$`)
	serverRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)
	fileRE   = regexp.MustCompile(`^[a-z0-9][a-z0-9_.]{0,62}$`)
	shaRE    = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// ValidServerName reports whether a name can be used in object keys.
func ValidServerName(s string) bool { return serverRE.MatchString(s) }

// ParseManifest decodes and validates a manifest. The content comes from
// storage, so nothing in it is trusted.
func ParseManifest(b []byte) (*Manifest, error) {
	var v struct {
		Format int `json:"format"`
	}
	if err := json.Unmarshal(b, &v); err != nil {
		return nil, fmt.Errorf("manifest is not valid JSON: %w", err)
	}
	if v.Format > FormatVersion {
		return nil, fmt.Errorf("backup uses format %d, this version of pgstash supports up to %d; please upgrade", v.Format, FormatVersion)
	}
	var m Manifest
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("manifest is not valid: %w", err)
	}
	return &m, m.validate()
}

func (m *Manifest) validate() error {
	switch {
	case m.Format < 1:
		return errors.New("manifest has no format version")
	case !idRE.MatchString(m.ID):
		return fmt.Errorf("manifest has an invalid backup ID %q", m.ID)
	case !ValidServerName(m.Server):
		return fmt.Errorf("manifest has an invalid server name %q", m.Server)
	case m.Class != ClassDump && !slices.Contains(Classes, m.Class):
		return fmt.Errorf("manifest has an unknown class %q", m.Class)
	case m.Encryption.Scheme != "age":
		return fmt.Errorf("manifest has an unknown encryption scheme %q", m.Encryption.Scheme)
	case len(m.Files) == 0:
		return errors.New("manifest lists no files")
	}
	if err := m.validateChain(); err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, f := range slices.Concat(m.Files, m.Extras) {
		if !fileRE.MatchString(f.Name) || strings.Contains(f.Name, "..") || seen[f.Name] {
			return fmt.Errorf("manifest has an invalid file name %q", f.Name)
		}
		seen[f.Name] = true
		if len(f.Objects) == 0 {
			return fmt.Errorf("manifest lists no objects for %s", f.Name)
		}
		for i, o := range f.Objects {
			if o.Name != objectName(f.Name, i) || o.Size <= 0 || !shaRE.MatchString(o.SHA256) {
				return fmt.Errorf("manifest has an invalid object entry %q in %s", o.Name, f.Name)
			}
		}
	}
	return nil
}

func (m *Manifest) validateChain() error {
	if m.Class == ClassDump {
		if len(m.Ancestors) > 0 {
			return errors.New("manifest lists ancestors for a dump")
		}
		return nil
	}
	if (m.Class == ClassFull) != (len(m.Ancestors) == 0) {
		return fmt.Errorf("manifest lists %d ancestors for a %s backup", len(m.Ancestors), m.Class)
	}
	if len(m.Ancestors) >= MaxChain {
		return fmt.Errorf("manifest lists %d ancestors, more than the limit", len(m.Ancestors))
	}
	seen := map[string]bool{m.ID: true}
	for i, a := range m.Ancestors {
		if !idRE.MatchString(a.ID) || seen[a.ID] || !slices.Contains(Classes, a.Class) || (a.Class == ClassFull) != (i == 0) {
			return fmt.Errorf("manifest has an invalid ancestor %q", a.Class+"/"+a.ID)
		}
		seen[a.ID] = true
	}
	start, err := ParseLSN(m.Postgres.StartLSN)
	if err != nil {
		return err
	}
	end, err := ParseLSN(m.Postgres.EndLSN)
	if err != nil {
		return err
	}
	if end < start {
		return errors.New("manifest has an end position before its start")
	}
	return nil
}

func objectName(file string, i int) string { return fmt.Sprintf("%s.age.%05d", file, i+1) }

// IDTime returns the time in a backup ID.
func IDTime(id string) time.Time {
	at, _, _ := strings.Cut(id, "-")
	t, _ := time.Parse("20060102T150405Z", at)
	return t
}

// ValidID reports whether s has the form of a backup ID.
func ValidID(s string) bool { return idRE.MatchString(s) }
