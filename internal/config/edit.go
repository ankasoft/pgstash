package config

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/BurntSushi/toml"
)

// Change is a new value for one setting.
type Change struct {
	Section string // a section such as "notify", or empty for a server
	Server  string // the name of a server
	Key     string
	Value   any // a string, int, float64 or bool
}

// ErrByHand means that a file is written in a way that Edit doesn't handle.
var ErrByHand = errors.New("this file has to be edited by hand")

// Edit changes settings in a configuration file and leaves everything else in it
// as it is, comments included. The file is replaced only if the result is valid
// and nothing but the given settings has changed. The previous version is kept
// next to it, with .bak added to its name.
func Edit(path string, changes []Change) error {
	path, err := filepath.EvalSymlinks(path)
	if err != nil {
		return err
	}
	old, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	text := string(old)
	for _, c := range changes {
		if text, err = edit(text, c); err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
	}
	if err := verify(string(old), text, changes); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if text == string(old) {
		return nil
	}
	return replace(path, old, []byte(text))
}

var (
	headerRE = regexp.MustCompile(`^\s*(\[\[?)\s*([A-Za-z0-9_-]+)\s*\]\]?\s*(#.*)?$`)
	nameRE   = regexp.MustCompile(`^\s*name\s*=\s*["']([^"']*)["']`)
)

// edit changes one setting. It works on lines and can be wrong about unusual
// files, which verify finds out.
func edit(text string, c Change) (string, error) {
	lines := strings.Split(text, "\n")
	start, end := -1, len(lines)
	for i, l := range lines {
		h := headerRE.FindStringSubmatch(l)
		if h == nil {
			continue
		}
		if start >= 0 {
			end = i
			break
		}
		if c.Section != "" && h[1] == "[" && h[2] == c.Section || c.Section == "" && h[1] == "[[" && h[2] == "server" && nameIn(lines[i+1:]) == c.Server {
			start = i
		}
	}
	value, err := literal(c.Value)
	if err != nil {
		return "", err
	}
	setting := c.Key + " = " + value
	if start < 0 {
		if c.Section == "" {
			return "", ErrByHand
		}
		return strings.TrimRight(text, "\n") + "\n\n[" + c.Section + "]\n" + setting + "\n", nil
	}
	key := regexp.QuoteMeta(c.Key)
	set := regexp.MustCompile(`^(\s*` + key + `\s*=\s*)("[^"\\]*"|'[^']*'|[0-9.]+|true|false)(\s*(#.*)?)$`)
	any := regexp.MustCompile(`^\s*["']?` + key + `["']?\s*=`)
	hint := regexp.MustCompile(`^\s*#\s*` + key + `\s*=`)
	at := start // insert after this line
	for i := start + 1; i < end; i++ {
		l := lines[i]
		if m := set.FindStringSubmatch(l); m != nil {
			lines[i] = m[1] + value + m[3]
			return strings.Join(lines, "\n"), nil
		}
		if any.MatchString(l) {
			return "", ErrByHand
		}
		if t := strings.TrimSpace(l); t != "" && !strings.HasPrefix(t, "#") {
			at = i
		}
	}
	for i := start + 1; i < end; i++ {
		if hint.MatchString(lines[i]) { // the commented default, with its explanation
			at = i
			for at+1 < end && continuation(lines[at+1]) {
				at++
			}
			break
		}
	}
	return strings.Join(slices.Insert(lines, at+1, setting), "\n"), nil
}

// continuation reports whether a line is the rest of the comment behind a
// setting: deeply indented text.
func continuation(l string) bool { return strings.HasPrefix(l, "#          ") }

func nameIn(lines []string) string {
	for _, l := range lines {
		if headerRE.MatchString(l) {
			break
		}
		if m := nameRE.FindStringSubmatch(l); m != nil {
			return m[1]
		}
	}
	return ""
}

func literal(v any) (string, error) {
	switch v := v.(type) {
	case string:
		if strings.ContainsFunc(v, func(r rune) bool { return r < ' ' || r == '"' || r == '\\' || r == 0x7f }) {
			return "", fmt.Errorf("%q contains characters that can't be used here", v)
		}
		return `"` + v + `"`, nil
	case int:
		return strconv.Itoa(v), nil
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64), nil
	case bool:
		return strconv.FormatBool(v), nil
	}
	return "", fmt.Errorf("unexpected type %T", v)
}

// verify checks that the new text is valid and differs from the old one in
// nothing but the changes.
func verify(old, text string, changes []Change) error {
	var want, got Config
	if _, err := toml.Decode(old, &want); err != nil {
		return err
	}
	for _, c := range changes {
		if err := want.set(c); err != nil {
			return err
		}
	}
	md, err := toml.Decode(text, &got)
	if err != nil || len(md.Undecoded()) > 0 || !reflect.DeepEqual(want, got) {
		return ErrByHand
	}
	return got.Check()
}

func (c *Config) set(ch Change) error {
	var target reflect.Value
	switch ch.Section {
	case "":
		s, err := c.Server(ch.Server)
		if err != nil {
			return err
		}
		target = reflect.ValueOf(s).Elem()
	case "storage":
		target = reflect.ValueOf(&c.Storage).Elem()
	case "notify":
		target = reflect.ValueOf(&c.Notify).Elem()
	default:
		return fmt.Errorf("unknown section %q", ch.Section)
	}
	for i := range target.NumField() {
		if target.Type().Field(i).Tag.Get("toml") == ch.Key {
			v := reflect.ValueOf(ch.Value)
			if v.Kind() != target.Field(i).Kind() {
				return fmt.Errorf("%s can't be a %s", ch.Key, v.Kind())
			}
			target.Field(i).Set(v)
			return nil
		}
	}
	return fmt.Errorf("unknown setting %q", ch.Key)
}

// replace writes a new version of a file, unless it has changed since it was read.
func replace(path string, old, text []byte) error {
	fi, err := os.Stat(path)
	if err != nil {
		return err
	}
	if err := WriteFile(path+".bak", old, fi.Mode().Perm(), fi); err != nil {
		return err
	}
	now, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if !bytes.Equal(now, old) {
		return fmt.Errorf("%s was just changed by someone else; try again", path)
	}
	return WriteFile(path, text, fi.Mode().Perm(), fi)
}

// WriteFile replaces a file in one step. like gives the owner, or is nil.
func WriteFile(path string, b []byte, mode os.FileMode, like os.FileInfo) (err error) {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*") // mode 600
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			f.Close()
			os.Remove(f.Name())
		}
	}()
	if _, err := f.Write(b); err != nil {
		return err
	}
	if like != nil {
		if st, ok := like.Sys().(*syscall.Stat_t); ok && (int(st.Uid) != os.Geteuid() || int(st.Gid) != os.Getegid()) {
			if err := f.Chown(int(st.Uid), int(st.Gid)); err != nil {
				return err
			}
		}
	}
	if err := f.Chmod(mode); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
