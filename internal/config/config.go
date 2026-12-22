// Package config reads the pgstash configuration file.
package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/ankasoft/pgstash/internal/repo"
	"github.com/ankasoft/pgstash/internal/store"
)

// Environment variables that take precedence over the configuration file.
const (
	EnvAccessKeyID     = "PGSTASH_ACCESS_KEY_ID"
	EnvSecretAccessKey = "PGSTASH_SECRET_ACCESS_KEY"
)

// Config is the whole configuration file.
type Config struct {
	SpoolDir   string     `toml:"spool_dir"`
	Storage    Storage    `toml:"storage"`
	Encryption Encryption `toml:"encryption"`
	Servers    []Server   `toml:"server"`
}

// Storage describes the bucket.
type Storage struct {
	Endpoint            string `toml:"endpoint"`
	Region              string `toml:"region"`
	Bucket              string `toml:"bucket"`
	Prefix              string `toml:"prefix"`
	PathStyle           bool   `toml:"path_style"`
	AccessKeyID         string `toml:"access_key_id"`
	SecretAccessKeyFile string `toml:"secret_access_key_file"`
	ObjectSizeMB        int64  `toml:"object_size_mb"` // 0 for the default
	MaxAttempts         int    `toml:"max_attempts"`   // per request, 0 for the default
}

// Encryption lists the public keys every backup is encrypted to.
type Encryption struct {
	PublicKeys []string `toml:"public_keys"`
}

// Server is one PostgreSQL server on this machine.
type Server struct {
	Name            string  `toml:"name"`
	DockerContainer string  `toml:"docker_container"` // empty for a native install
	BinDir          string  `toml:"bin_dir"`          // native only
	Host            string  `toml:"host"`
	Port            int     `toml:"port"`
	User            string  `toml:"user"`
	Database        string  `toml:"database"`
	PasswordFile    string  `toml:"password_file"` // in .pgpass format
	CPUs            float64 `toml:"cpus"`          // Docker only
	Memory          string  `toml:"memory"`        // Docker only
	MaxRate         string  `toml:"max_rate"`
	Checkpoint      string  `toml:"checkpoint"`
	Compression     string  `toml:"compression"`
	MinFreeGB       float64 `toml:"min_free_gb"`

	// For pg_dump.
	DumpUser       string   `toml:"dump_user"` // user if empty
	DumpExclude    []string `toml:"dump_exclude"`
	DumpMaxMinutes int      `toml:"dump_max_minutes"`
}

var (
	rateRE = regexp.MustCompile(`^\d+[kM]?$`)
	compRE = regexp.MustCompile(`^(zstd:([1-9]|1\d)|gzip:[1-9]|lz4(:([1-9]|1[0-2]))?|none)$`)
	memRE  = regexp.MustCompile(`^\d+[mg]$`)
)

// Load reads and checks a configuration file.
func Load(path string) (*Config, error) {
	var c Config
	md, err := toml.DecodeFile(path, &c)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if u := md.Undecoded(); len(u) > 0 {
		return nil, fmt.Errorf("%s: unknown setting %q", path, u[0].String())
	}
	if err := c.check(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &c, nil
}

func (c *Config) check() error {
	s := &c.Storage
	if s.Bucket == "" {
		return errors.New("storage.bucket is not set")
	}
	if s.Region == "" {
		s.Region = "auto"
		if s.Endpoint == "" {
			return errors.New("storage.region is required when storage.endpoint is not set")
		}
	}
	if s.Prefix != "" {
		s.Prefix = strings.Trim(s.Prefix, "/") + "/"
	}
	if s.ObjectSizeMB < 0 || s.ObjectSizeMB > 4096 {
		return errors.New("storage.object_size_mb must be between 1 and 4096")
	}
	if s.MaxAttempts < 0 {
		return errors.New("storage.max_attempts must not be negative")
	}
	names := map[string]bool{}
	for i := range c.Servers {
		sv := &c.Servers[i]
		if !repo.ValidServerName(sv.Name) {
			return fmt.Errorf("server name %q is not valid: use lower-case letters, digits, - and _", sv.Name)
		}
		if names[sv.Name] {
			return fmt.Errorf("server %q is defined twice", sv.Name)
		}
		names[sv.Name] = true
		if err := sv.check(); err != nil {
			return fmt.Errorf("server %q: %w", sv.Name, err)
		}
	}
	if len(c.Servers) > 0 && !filepath.IsAbs(c.SpoolDir) {
		return errors.New("spool_dir must be an absolute path")
	}
	return nil
}

func or[T comparable](v *T, def T) {
	var zero T
	if *v == zero {
		*v = def
	}
}

func (s *Server) check() error {
	or(&s.Host, "127.0.0.1")
	or(&s.Port, 5432)
	or(&s.User, "postgres")
	or(&s.DumpUser, s.User)
	or(&s.DumpMaxMinutes, 180)
	or(&s.Database, "postgres")
	or(&s.Checkpoint, "spread")
	or(&s.Compression, "zstd:1")
	or(&s.MinFreeGB, 5)
	or(&s.CPUs, 1)
	or(&s.Memory, "512m")
	switch {
	case s.PasswordFile != "" && !filepath.IsAbs(s.PasswordFile):
		return errors.New("password_file must be an absolute path")
	case s.Checkpoint != "spread" && s.Checkpoint != "fast":
		return errors.New(`checkpoint must be "spread" or "fast"`)
	case !compRE.MatchString(s.Compression):
		return errors.New(`compression must be "zstd:1" to "zstd:19", "lz4", "lz4:1" to "lz4:12", "gzip:1" to "gzip:9", or "none"`)
	case s.MaxRate != "" && !rateRE.MatchString(s.MaxRate):
		return errors.New(`max_rate must look like "100M"`)
	case !memRE.MatchString(s.Memory):
		return errors.New(`memory must look like "512m"`)
	case s.CPUs < 0 || s.MinFreeGB < 0 || s.DumpMaxMinutes < 0:
		return errors.New("cpus, min_free_gb and dump_max_minutes must not be negative")
	case s.DockerContainer != "" && s.BinDir != "":
		return errors.New("bin_dir is only for native installs, not with docker_container")
	}
	return nil
}

// Server returns the named server.
func (c *Config) Server(name string) (*Server, error) {
	i := slices.IndexFunc(c.Servers, func(s Server) bool { return s.Name == name })
	if i < 0 {
		return nil, fmt.Errorf("no server named %q in the configuration", name)
	}
	return &c.Servers[i], nil
}

// Repo opens the configured repository.
func (c *Config) Repo() (*repo.Repo, error) {
	id, secret := os.Getenv(EnvAccessKeyID), os.Getenv(EnvSecretAccessKey)
	if id == "" {
		id = c.Storage.AccessKeyID
	}
	if secret == "" && c.Storage.SecretAccessKeyFile != "" {
		b, err := readPrivate(c.Storage.SecretAccessKeyFile)
		if err != nil {
			return nil, fmt.Errorf("storage.secret_access_key_file: %w", err)
		}
		secret = strings.TrimSpace(string(b))
	}
	if id == "" || secret == "" {
		return nil, fmt.Errorf("storage credentials are missing: set access_key_id and secret_access_key_file, or %s and %s", EnvAccessKeyID, EnvSecretAccessKey)
	}
	return &repo.Repo{
		Store: store.NewS3(store.S3Config{
			Endpoint: c.Storage.Endpoint, Region: c.Storage.Region, Bucket: c.Storage.Bucket,
			PathStyle: c.Storage.PathStyle, AccessKeyID: id, SecretAccessKey: secret,
			MaxAttempts: c.Storage.MaxAttempts,
		}),
		Prefix:     c.Storage.Prefix,
		ObjectSize: c.Storage.ObjectSizeMB << 20,
	}, nil
}

// readPrivate reads a secret and refuses files that other users can read.
func readPrivate(path string) ([]byte, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%s can be read by other users; run: chmod 600 %s", path, path)
	}
	return os.ReadFile(path)
}
