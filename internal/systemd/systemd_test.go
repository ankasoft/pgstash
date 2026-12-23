package systemd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestUnits(t *testing.T) {
	u, err := Units("/usr/local/bin/pgstash", "/etc/pgstash/config.toml")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(u[service], "\nExecStart=/usr/local/bin/pgstash run --config /etc/pgstash/config.toml\n") {
		t.Error(u[service])
	}
	for _, p := range []string{"config.toml", "/etc/my config.toml", "/etc/%h", "/etc/a\nExecStart=/bin/x", "/etc/$x"} {
		if _, err := Units("/usr/local/bin/pgstash", p); err == nil {
			t.Errorf("accepted %q", p)
		}
	}
}

func TestConfig(t *testing.T) {
	Dir = t.TempDir()
	if c := Config(); c != "" {
		t.Errorf("got %q", c)
	}
	u, err := Units("/usr/local/bin/pgstash", "/etc/a.toml")
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(Dir, service), []byte(u[service]), 0o600)
	if c := Config(); c != "/etc/a.toml" {
		t.Errorf("got %q", c)
	}
	if err := Install(t.Context(), "/usr/local/bin/pgstash", "/etc/b.toml"); err == nil || !strings.Contains(err.Error(), "/etc/a.toml") {
		t.Errorf("another configuration was replaced: %v", err)
	}
}
