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
	"time"

	"github.com/BurntSushi/toml"

	"github.com/ankasoft/pgstash/internal/notify"
	"github.com/ankasoft/pgstash/internal/repo"
	"github.com/ankasoft/pgstash/internal/retain"
	"github.com/ankasoft/pgstash/internal/schedule"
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
	Notify     Notify     `toml:"notify"`
	Servers    []Server   `toml:"server"`
}

// Unfinished reports whether c is still the example that the installer copies, or
// has parts of it that must be filled in.
func Unfinished(c *Config) bool {
	st := c.Storage
	return strings.Contains(st.Endpoint, "ACCOUNT_ID") || st.AccessKeyID == "..." ||
		slices.ContainsFunc(c.Encryption.PublicKeys, func(k string) bool { return strings.Contains(k, "...") })
}

// Notify says where problems are reported.
type Notify struct {
	TelegramTokenFile string `toml:"telegram_token_file"`
	TelegramChatID    string `toml:"telegram_chat_id"`
	WebhookURLFile    string `toml:"webhook_url_file"`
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

	// SecretAccessKey is only for a configuration that is still being typed in.
	SecretAccessKey string `toml:"-"`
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

	// Schedule, in the machine's time zone.
	Every      string `toml:"every"`
	Night      string `toml:"night"`
	NightHours int    `toml:"night_hours"`
	FullDay    string `toml:"full_day"`
	Dump       string `toml:"dump"`
	DumpAt     string `toml:"dump_at"`

	// Retention, in days.
	KeepFull     int `toml:"keep_full"`
	KeepDaily    int `toml:"keep_daily"`
	KeepHourly4  int `toml:"keep_hourly4"`
	KeepFrequent int `toml:"keep_frequent"`
	KeepDump     int `toml:"keep_dump"`

	// PingURL is requested after every physical backup.
	PingURL string `toml:"ping_url"`

	schedule schedule.Settings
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
	if err := c.Check(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &c, nil
}

// Check fills in the defaults and says what is wrong.
func (c *Config) Check() error {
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
	for i, k := range c.Encryption.PublicKeys {
		c.Encryption.PublicKeys[i] = strings.TrimSpace(k) // backups name the keys, and names are compared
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
	return s.checkSchedule()
}

func (s *Server) checkSchedule() (err error) {
	or(&s.Every, "30m")
	or(&s.Night, "03:00")
	or(&s.NightHours, 5)
	or(&s.FullDay, "sunday")
	or(&s.Dump, schedule.DumpOff)
	or(&s.DumpAt, "02:00")
	or(&s.KeepFull, 40)
	or(&s.KeepDaily, 28)
	or(&s.KeepHourly4, 7)
	or(&s.KeepFrequent, 2)
	or(&s.KeepDump, 7)
	t := &s.schedule
	switch t.Every, _ = time.ParseDuration(s.Every); t.Every {
	case 15 * time.Minute, 30 * time.Minute, time.Hour:
	default:
		return errors.New(`every must be "15m", "30m" or "1h"`)
	}
	if t.Night, err = schedule.ParseClock(s.Night); err != nil {
		return fmt.Errorf("night: %w", err)
	}
	if t.DumpAt, err = schedule.ParseClock(s.DumpAt); err != nil {
		return fmt.Errorf("dump_at: %w", err)
	}
	if s.NightHours < 1 || s.NightHours > 24 {
		return errors.New("night_hours must be between 1 and 24")
	}
	t.Window = time.Duration(s.NightHours) * time.Hour
	day := slices.IndexFunc(weekdays, func(d string) bool { return strings.EqualFold(d, s.FullDay) })
	if day < 0 {
		return errors.New(`full_day must be a day such as "sunday"`)
	}
	t.FullDay = time.Weekday(day)
	switch t.Dump = s.Dump; s.Dump {
	case schedule.DumpOff, schedule.DumpDaily, schedule.DumpWeekly:
	default:
		return errors.New(`dump must be "off", "daily" or "weekly"`)
	}
	for _, k := range []int{s.KeepFull, s.KeepDaily, s.KeepHourly4, s.KeepFrequent, s.KeepDump} {
		if k < 1 {
			return errors.New("backups must be kept for at least one day")
		}
	}
	if s.PingURL != "" && !strings.HasPrefix(s.PingURL, "https://") && !strings.HasPrefix(s.PingURL, "http://") {
		return errors.New("ping_url must start with https://")
	}
	return nil
}

var weekdays = []string{"sunday", "monday", "tuesday", "wednesday", "thursday", "friday", "saturday"}

// Schedule returns when backups of this server are taken.
func (s *Server) Schedule() schedule.Settings { return s.schedule }

// Retention returns how long backups are kept.
func (s *Server) Retention() retain.Policy {
	const day = 24 * time.Hour
	return retain.Policy{
		repo.ClassFull: time.Duration(s.KeepFull) * day, repo.ClassDaily: time.Duration(s.KeepDaily) * day,
		repo.ClassHourly4: time.Duration(s.KeepHourly4) * day, repo.ClassFrequent: time.Duration(s.KeepFrequent) * day,
		repo.ClassDump: time.Duration(s.KeepDump) * day,
	}
}

// LockDays is how long a bucket lock should protect a class of backups. They are
// deleted one day after their time is up, so the lock has ended by then.
func (s *Server) LockDays(class string) int {
	switch class {
	case repo.ClassFull:
		return s.KeepFull
	case repo.ClassDaily:
		return s.KeepDaily
	case repo.ClassHourly4:
		return s.KeepHourly4
	case repo.ClassFrequent:
		return s.KeepFrequent + 1 // so short that every day counts
	}
	return s.KeepDump
}

// Notifier opens the configured notification channels.
func (c *Config) Notifier() (*notify.Notifier, error) {
	n := &notify.Notifier{TelegramChat: c.Notify.TelegramChatID}
	if f := c.Notify.TelegramTokenFile; f != "" {
		b, err := readPrivate(f)
		if err != nil {
			return nil, fmt.Errorf("notify.telegram_token_file: %w", err)
		}
		n.TelegramToken = strings.TrimSpace(string(b))
		if n.TelegramChat == "" {
			return nil, errors.New("notify.telegram_chat_id is not set")
		}
	}
	if f := c.Notify.WebhookURLFile; f != "" {
		b, err := readPrivate(f)
		if err != nil {
			return nil, fmt.Errorf("notify.webhook_url_file: %w", err)
		}
		n.Webhook = strings.TrimSpace(string(b))
	}
	return n, nil
}

// Server returns the named server.
func (c *Config) Server(name string) (*Server, error) {
	i := slices.IndexFunc(c.Servers, func(s Server) bool { return s.Name == name })
	if i < 0 {
		return nil, fmt.Errorf("no server named %q in the configuration", name)
	}
	return &c.Servers[i], nil
}

// Credentials returns the access key of the storage service.
func (c *Config) Credentials() (id, secret string, err error) {
	if s := c.Storage.SecretAccessKey; s != "" {
		return c.Storage.AccessKeyID, s, nil
	}
	id, secret = os.Getenv(EnvAccessKeyID), os.Getenv(EnvSecretAccessKey)
	if id == "" {
		id = c.Storage.AccessKeyID
	}
	if secret == "" && c.Storage.SecretAccessKeyFile != "" {
		b, err := readPrivate(c.Storage.SecretAccessKeyFile)
		if err != nil {
			return "", "", fmt.Errorf("storage.secret_access_key_file: %w", err)
		}
		secret = strings.TrimSpace(string(b))
	}
	if id == "" || secret == "" {
		return "", "", fmt.Errorf("storage credentials are missing: set access_key_id and secret_access_key_file, or %s and %s", EnvAccessKeyID, EnvSecretAccessKey)
	}
	return id, secret, nil
}

// Repo opens the configured repository.
func (c *Config) Repo() (*repo.Repo, error) {
	id, secret, err := c.Credentials()
	if err != nil {
		return nil, err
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
