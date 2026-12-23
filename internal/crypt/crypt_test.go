package crypt

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestKeys(t *testing.T) {
	f := filepath.Join(t.TempDir(), "key")
	pub, err := WriteNewKey(f)
	if err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(f); fi.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", fi.Mode())
	}
	if _, err := WriteNewKey(f); err == nil {
		t.Error("an existing key was overwritten")
	}
	if _, err := LoadIdentities(f); err != nil {
		t.Error(err)
	}
	b, _ := os.ReadFile(f)
	secret := strings.Split(strings.TrimSpace(string(b)), "\n")[2]
	if _, err := ParseRecipients([]string{secret}); err == nil || strings.Contains(err.Error(), secret) {
		t.Errorf("a private key as recipient: %v", err)
	}
	bad := filepath.Join(t.TempDir(), "bad")
	os.WriteFile(bad, []byte(secret[:len(secret)-1]), 0o600)
	if _, err := LoadIdentities(bad); err == nil || strings.Contains(err.Error(), secret[20:40]) {
		t.Errorf("a damaged private key: %v", err)
	}
	for _, keys := range [][]string{nil, {"age1nonsense"}, {pub, pub}, {"# mine\n" + pub}} {
		if _, err := ParseRecipients(keys); err == nil {
			t.Errorf("accepted %v", keys)
		}
	}
	if r, err := ParseRecipients([]string{pub}); err != nil || len(r) != 1 {
		t.Errorf("%v %v", r, err)
	}
}
