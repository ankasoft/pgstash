package config

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/ankasoft/pgstash/internal/repo"
)

const valid = `spool_dir = "/var/lib/pgstash"
[storage]
endpoint = "https://account.r2.cloudflarestorage.com"
bucket = "b"
prefix = "/a/b/"
access_key_id = "id"
[encryption]
public_keys = ["age1x"]
[[server]]
name = "prod"
docker_container = "pg"
`

func load(t *testing.T, text string) (*Config, error) {
	t.Helper()
	f := filepath.Join(t.TempDir(), "c.toml")
	os.WriteFile(f, []byte(text), 0o600)
	return Load(f)
}

func TestLoad(t *testing.T) {
	c, err := load(t, valid)
	if err != nil {
		t.Fatal(err)
	}
	s := c.Servers[0]
	if c.Storage.Prefix != "a/b/" || c.Storage.Region != "auto" || s.Port != 5432 || s.Checkpoint != "spread" || s.Compression != "zstd:1" || s.MinFreeGB != 5 || s.MaxRate != "25M" {
		t.Errorf("unexpected defaults: %+v", c)
	}
	for name, change := range map[string][2]string{
		"typo in a setting":  {"docker_container", "docker_contaner"},
		"no bucket":          {`bucket = "b"`, ""},
		"unsafe name":        {`"prod"`, `"../x"`},
		"option as max_rate": {`name = "prod"`, "name = \"prod\"\nmax_rate = \"--x\""},
		"unknown compressor": {`name = "prod"`, "name = \"prod\"\ncompression = \"lzma:1\""},
		"relative spool":     {"/var/lib/pgstash", "spool"},
		"odd interval":       {`name = "prod"`, "name = \"prod\"\nevery = \"20m\""},
		"between two ticks":  {`name = "prod"`, "name = \"prod\"\nnight = \"03:10\""},
		"unknown day":        {`name = "prod"`, "name = \"prod\"\nfull_day = \"pazar\""},
		"unknown dump time":  {`name = "prod"`, "name = \"prod\"\ndump = \"hourly\""},
		"negative retention": {`name = "prod"`, "name = \"prod\"\nkeep_full = -1"},
	} {
		if _, err := load(t, strings.Replace(valid, change[0], change[1], 1)); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	if c, err := load(t, strings.Replace(valid, `name = "prod"`, "name = \"prod\"\nmax_rate = \"none\"", 1)); err != nil || c.Servers[0].MaxRate != NoLimit {
		t.Errorf("no limit: %v", err)
	}
	for _, v := range []string{"zstd:19", "gzip:6", "lz4", "lz4:12", "none"} {
		if _, err := load(t, strings.Replace(valid, `name = "prod"`, "name = \"prod\"\ncompression = \""+v+"\"", 1)); err != nil {
			t.Error(err)
		}
	}
	if _, err := load(t, valid+"[[server]]\nname = \"prod\"\n"); err == nil {
		t.Error("a duplicate server was accepted")
	}
}

// What the installer puts into place has to work after filling in the blanks.
func TestExample(t *testing.T) {
	b, err := os.ReadFile("../../config.example.toml")
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{"", "\n# "} {
		text := string(b)
		if line != "" { // every setting that is commented out is valid as well
			text = regexp.MustCompile(`(?m)^# ([a-z_]+ = )`).ReplaceAllString(text, "$1")
			text = strings.Replace(text, "docker_container =", "# docker_container =", 1) // excludes bin_dir
			text = regexp.MustCompile(`(?m)^(cpus|memory) = `).ReplaceAllString(text, "# $1 = ")
		}
		c, err := load(t, text)
		if err != nil {
			t.Fatal(err)
		}
		if s := c.Servers[0]; s.Schedule().Every != 30*time.Minute || s.Retention()[repo.ClassFull] != 40*24*time.Hour || s.Schedule().Night.Hour != 3 {
			t.Errorf("unexpected schedule: %+v", s)
		}
	}
}

func TestSecretFileMustBePrivate(t *testing.T) {
	c, err := load(t, valid)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Repo(); err == nil {
		t.Error("missing credentials were accepted")
	}
	f := filepath.Join(t.TempDir(), "secret")
	os.WriteFile(f, []byte("s\n"), 0o644)
	c.Storage.SecretAccessKeyFile = f
	if _, err := c.Repo(); err == nil || !strings.Contains(err.Error(), "chmod 600") {
		t.Errorf("got %v", err)
	}
	os.Chmod(f, 0o600)
	if _, err := c.Repo(); err != nil {
		t.Error(err)
	}
}

func TestExampleIsUnfinished(t *testing.T) {
	c, err := Load("../../config.example.toml")
	if err != nil {
		t.Fatal(err)
	}
	if !Unfinished(c) {
		t.Error("the example counts as a real configuration")
	}
}

func TestDrill(t *testing.T) {
	const storage = "[storage]\nregion = \"eu-west-1\"\nbucket = \"b\"\n"
	const drill = "[[drill]]\nserver = \"prod\"\nkey_file = \"/etc/pgstash/test-key.txt\"\n"
	c, err := load(t, storage+drill)
	if err != nil {
		t.Fatal(err)
	}
	d := &c.Drills[0]
	if day, at := d.Weekly(); day != time.Monday || at.Hour != 12 || d.WorkDir != "/var/lib/pgstash-drill" || d.MinFreeGB != 10 {
		t.Errorf("unexpected defaults: %+v", d)
	}
	for name, text := range map[string]string{
		"together with a server": valid + drill,
		"twice":                  storage + drill + drill,
		"no key":                 storage + "[[drill]]\nserver = \"prod\"\n",
		"unknown day":            storage + drill + "day = \"pazar\"\n",
		"unsafe name":            storage + strings.Replace(drill, "prod", "../x", 1),
		"relative directory":     storage + drill + "work_dir = \"x\"\n",
	} {
		if _, err := load(t, text); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}
