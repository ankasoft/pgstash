package setup

import (
	"strings"
	"testing"
)

func TestStatements(t *testing.T) {
	s, err := CreateRole("pgstash", "secret-password")
	if err != nil || strings.Contains(s, "secret-password") || !strings.Contains(s, "'SCRAM-SHA-256$4096:") {
		t.Error(s, err)
	}
	if n := len(Explain("pgstash", false, true)); n != 5 {
		t.Errorf("%d statements", n)
	}
	if e := strings.Join(Explain("pgstash", true, false), " "); e != "create role pgstash login replication password '(random)'; grant pg_read_all_settings to pgstash;" {
		t.Error(e)
	}
	for _, r := range []string{"", "a b", `x"; drop`, "A"} {
		if _, err := CreateRole(r, "x"); err == nil {
			t.Errorf("%q was accepted", r)
		}
	}
}

func TestNewRole(t *testing.T) {
	if r := (&Info{Roles: []string{"pgstash", "pgstash_2", "pgstash_dump"}}).NewRole(); r != "pgstash_3" {
		t.Error(r)
	}
}
