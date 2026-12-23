package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"

	"github.com/BurntSushi/toml"
)

// Text returns a new configuration file for c, with a few comments. Only what the
// setup asks for is written; everything else keeps its default.
func Text(c *Config) (string, error) {
	var b strings.Builder
	var errs []error
	set := func(key string, v any) {
		if v == "" || v == false || v == 0 {
			return
		}
		l, err := literal(v)
		errs = append(errs, err)
		fmt.Fprintf(&b, "%s = %s\n", key, l)
	}
	b.WriteString("# pgstash configuration, written by its setup. Edit it as you like. All settings are\n# explained in https://github.com/ankasoft/pgstash/blob/main/config.example.toml\n\n")
	b.WriteString("# Backups are written here before they are uploaded.\n")
	set("spool_dir", c.SpoolDir)
	b.WriteString("\n[storage]\n")
	st := c.Storage
	set("endpoint", st.Endpoint)
	set("region", st.Region)
	set("bucket", st.Bucket)
	set("prefix", strings.TrimSuffix(st.Prefix, "/"))
	set("path_style", st.PathStyle)
	set("access_key_id", st.AccessKeyID)
	set("secret_access_key_file", st.SecretAccessKeyFile)
	b.WriteString("\n[encryption]\n# Every backup can be opened with the private key of any of these. Keep the private\n# keys off this server.\npublic_keys = [\n")
	for _, k := range c.Encryption.PublicKeys {
		l, err := literal(k)
		errs = append(errs, err)
		fmt.Fprintf(&b, "  %s,\n", l)
	}
	b.WriteString("]\n")
	for i := range c.Servers {
		s, err := serverText(&c.Servers[i])
		errs = append(errs, err)
		b.WriteString("\n" + s)
	}
	if err := errors.Join(errs...); err != nil {
		return "", err
	}
	return b.String(), parses(b.String())
}

func serverText(s *Server) (string, error) {
	var b strings.Builder
	var errs []error
	b.WriteString("[[server]]\n")
	for _, x := range []struct {
		key string
		v   any
	}{
		{"name", s.Name}, {"docker_container", s.DockerContainer}, {"bin_dir", s.BinDir}, {"host", s.Host}, {"port", s.Port},
		{"user", s.User}, {"database", s.Database}, {"password_file", s.PasswordFile},
		{"every", s.Every}, {"night", s.Night}, {"dump", s.Dump}, {"dump_at", s.DumpAt},
	} {
		if x.v == "" || x.v == 0 {
			continue
		}
		l, err := literal(x.v)
		errs = append(errs, err)
		fmt.Fprintf(&b, "%s = %s\n", x.key, l)
	}
	return b.String(), errors.Join(errs...)
}

func parses(text string) error {
	var c Config
	md, err := toml.Decode(text, &c)
	if err != nil {
		return err
	}
	if u := md.Undecoded(); len(u) > 0 {
		return fmt.Errorf("unknown setting %q", u[0])
	}
	return c.Check()
}

// Create writes a new configuration file. The one it replaces, usually the example
// from the installation, is kept with .bak added to its name.
func Create(path string, c *Config) error {
	text, err := Text(c)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	if old, err := os.ReadFile(path); err == nil {
		if err := WriteFile(path+".bak", old, 0o600, nil); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return WriteFile(path, []byte(text), 0o600, nil)
}

// AddServer adds a server at the end of a configuration file.
func AddServer(path string, s *Server) error {
	path, err := filepath.EvalSymlinks(path)
	if err != nil {
		return err
	}
	old, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	block, err := serverText(s)
	if err != nil {
		return err
	}
	text := strings.TrimRight(string(old), "\n") + "\n\n" + block
	if err := parses(text); err != nil {
		return err
	}
	var before, after Config
	if _, err := toml.Decode(string(old), &before); err != nil {
		return err
	}
	toml.Decode(text, &after)
	if n := len(before.Servers); len(after.Servers) != n+1 || !reflect.DeepEqual(before.Servers, after.Servers[:n]) && n > 0 {
		return ErrByHand
	}
	return replace(path, old, []byte(text))
}
