package systemd

import (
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
