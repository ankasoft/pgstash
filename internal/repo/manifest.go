// Package repo implements the repository format described in docs/format.md.
package repo

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// FormatVersion is the version of the manifest written by this build.
const FormatVersion = 1

// ManifestName is the object that makes a backup exist.
const ManifestName = "manifest.json"

// Classes of backups, each kept for a different time.
const (
	ClassFull = "full"
)

// Manifest describes one published backup.
type Manifest struct {
	Format      int        `json:"format"`
	ToolVersion string     `json:"tool_version"`
	ID          string     `json:"id"`
	Server      string     `json:"server"`
	Class       string     `json:"class"`
	Parent      string     `json:"parent,omitempty"`
	StartedAt   time.Time  `json:"started_at"`
	EndedAt     time.Time  `json:"ended_at"` // the moment the backup restores to
	UploadedAt  time.Time  `json:"uploaded_at"`
	Postgres    Postgres   `json:"postgres"`
	Encryption  Encryption `json:"encryption"`
	Files       []File     `json:"files"`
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
	RestoredBytes    int64  `json:"restored_bytes"` // size of the data directory without WAL
}

// Major returns the major version, for example 18.
func (p Postgres) Major() int { return p.VersionNum / 10000 }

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
	for _, f := range m.Files {
		for _, o := range f.Objects {
			n += o.Size
		}
	}
	return n
}

// File returns the named file, or nil.
func (m *Manifest) File(name string) *File {
	for i := range m.Files {
		if m.Files[i].Name == name {
			return &m.Files[i]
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
	case m.Class != ClassFull:
		return fmt.Errorf("manifest has an unknown class %q", m.Class)
	case m.Encryption.Scheme != "age":
		return fmt.Errorf("manifest has an unknown encryption scheme %q", m.Encryption.Scheme)
	case len(m.Files) == 0:
		return errors.New("manifest lists no files")
	}
	seen := map[string]bool{}
	for _, f := range m.Files {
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

func objectName(file string, i int) string { return fmt.Sprintf("%s.age.%05d", file, i+1) }

// ValidID reports whether s has the form of a backup ID.
func ValidID(s string) bool { return idRE.MatchString(s) }
