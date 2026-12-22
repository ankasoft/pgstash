package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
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
	if c.Storage.Prefix != "a/b/" || c.Storage.Region != "auto" || s.Port != 5432 || s.Checkpoint != "spread" || s.Compression != "zstd:1" || s.MinFreeGB != 5 {
		t.Errorf("unexpected defaults: %+v", c)
	}
	for name, change := range map[string][2]string{
		"typo in a setting":  {"docker_container", "docker_contaner"},
		"no bucket":          {`bucket = "b"`, ""},
		"unsafe name":        {`"prod"`, `"../x"`},
		"option as max_rate": {`name = "prod"`, "name = \"prod\"\nmax_rate = \"--x\""},
		"unknown compressor": {`name = "prod"`, "name = \"prod\"\ncompression = \"lzma:1\""},
		"relative spool":     {"/var/lib/pgstash", "spool"},
	} {
		if _, err := load(t, strings.Replace(valid, change[0], change[1], 1)); err == nil {
			t.Errorf("%s was accepted", name)
		}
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
