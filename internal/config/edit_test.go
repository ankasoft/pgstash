package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const sample = `# mine
spool_dir = "/var/lib/pgstash"

[storage]
endpoint = "https://example.com" # R2
bucket = "b"

[encryption]
public_keys = [
  "age1ql3z7hjy54pw3hyww5ayyfg7zqgvc7w3j2elw8zmrj2kudt4e4yqpvhqv6", # normal
]

[[server]]
name = "one"
every = "30m"   # often
# keep_full = 40    # days,
#                   # as you like

[[server]]
name = "two"
# night = "03:00"
port = 5433
`

func edited(t *testing.T, text string, c ...Change) (string, error) {
	t.Helper()
	f := filepath.Join(t.TempDir(), "c.toml")
	if err := os.WriteFile(f, []byte(text), 0o640); err != nil {
		t.Fatal(err)
	}
	err := Edit(f, c)
	b, _ := os.ReadFile(f)
	if fi, _ := os.Stat(f); fi.Mode().Perm() != 0o640 {
		t.Errorf("mode is now %v", fi.Mode())
	}
	if bak, berr := os.ReadFile(f + ".bak"); err == nil && string(b) != text && (berr != nil || string(bak) != text) {
		t.Error("no copy of the previous version")
	}
	return string(b), err
}

func TestEdit(t *testing.T) {
	for _, c := range []struct {
		name      string
		change    Change
		old, want string
	}{
		{"keeps the comment", Change{Server: "one", Key: "every", Value: "15m"}, `every = "30m"   # often`, `every = "15m"   # often`},
		{"after the commented default", Change{Server: "one", Key: "keep_full", Value: 60}, "#                   # as you like\n", "#                   # as you like\nkeep_full = 60\n"},
		{"the right server", Change{Server: "two", Key: "every", Value: "1h"}, "port = 5433\n", "port = 5433\nevery = \"1h\"\n"},
		{"the commented default of the right server", Change{Server: "two", Key: "night", Value: "04:00"}, "# night = \"03:00\"\n", "# night = \"03:00\"\nnight = \"04:00\"\n"},
		{"a new section", Change{Section: "notify", Key: "telegram_chat_id", Value: "1"}, "port = 5433\n", "port = 5433\n\n[notify]\ntelegram_chat_id = \"1\"\n"},
		{"another section", Change{Section: "storage", Key: "bucket", Value: "c"}, `bucket = "b"`, `bucket = "c"`},
	} {
		got, err := edited(t, sample, c.change)
		if want := strings.Replace(sample, c.old, c.want, 1); err != nil || got != want {
			t.Errorf("%s: %v\n%s", c.name, err, got)
		}
	}
}

func TestEditRefuses(t *testing.T) {
	inline := strings.Replace(sample, "[[server]]\nname = \"two\"\n# night = \"03:00\"\nport = 5433\n", "", 1)
	for _, c := range []struct {
		name, text string
		change     Change
		byHand     bool
	}{
		{"an invalid value", sample, Change{Server: "one", Key: "every", Value: "7m"}, false},
		{"an unknown server", sample, Change{Server: "three", Key: "every", Value: "15m"}, true},
		{"an unknown setting", sample, Change{Server: "one", Key: "evry", Value: "15m"}, false},
		{"the wrong type", sample, Change{Server: "one", Key: "keep_full", Value: "60"}, false},
		{"quotes", sample, Change{Server: "one", Key: "full_day", Value: `x"y`}, false},
		{"a value over several lines", strings.Replace(sample, `every = "30m"   # often`, "every = \"\"\"30m\"\"\"", 1), Change{Server: "one", Key: "every", Value: "15m"}, true},
		{"a comment that looks like a section", strings.Replace(inline, "bucket = \"b\"", "bucket = \"b\"\nprefix = '''\n[[server]]\nname = \"one\"\n'''", 1), Change{Server: "one", Key: "every", Value: "15m"}, true},
	} {
		got, err := edited(t, c.text, c.change)
		if err == nil || got != c.text || errors.Is(err, ErrByHand) != c.byHand {
			t.Errorf("%s: %v\n%s", c.name, err, got)
		}
	}
}

func TestEditFollowsLinks(t *testing.T) {
	dir := t.TempDir()
	real, link := filepath.Join(dir, "real.toml"), filepath.Join(dir, "link.toml")
	os.WriteFile(real, []byte(sample), 0o600)
	os.Symlink(real, link)
	if err := Edit(link, []Change{{Server: "one", Key: "every", Value: "15m"}}); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Lstat(link); fi.Mode()&os.ModeSymlink == 0 {
		t.Error("the link was replaced")
	}
	if c, err := Load(real); err != nil || c.Servers[0].Every != "15m" {
		t.Error(err)
	}
}

func TestCreateAndAddServer(t *testing.T) {
	f := filepath.Join(t.TempDir(), "sub", "c.toml")
	c := &Config{SpoolDir: "/var/lib/pgstash", Storage: Storage{Endpoint: "https://example.com", Bucket: "b", Prefix: "x/", AccessKeyID: "id", SecretAccessKeyFile: "/etc/pgstash/secret"},
		Encryption: Encryption{PublicKeys: []string{"age1a", "age1b"}},
		Servers:    []Server{{Name: "one", DockerContainer: "pg", User: "pgstash", PasswordFile: "/etc/pgstash/pgpass", Every: "15m", Dump: "daily"}}}
	if err := Create(f, c); err != nil {
		t.Fatal(err)
	}
	if err := AddServer(f, &Server{Name: "two", Port: 5433, User: "pgstash"}); err != nil {
		t.Fatal(err)
	}
	if err := AddServer(f, &Server{Name: "one"}); err == nil {
		t.Error("the same name was added twice")
	}
	got, err := Load(f)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Servers) != 2 || got.Servers[0].Every != "15m" || got.Servers[1].Port != 5433 || got.Storage.Prefix != "x/" || len(got.Encryption.PublicKeys) != 2 {
		t.Errorf("got %+v", got)
	}
	if fi, _ := os.Stat(f); fi.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", fi.Mode())
	}
}
