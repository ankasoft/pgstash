// Package crypt wraps age encryption to one or more public keys.
package crypt

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"filippo.io/age"
)

// ParseRecipients parses age public keys.
func ParseRecipients(keys []string) ([]age.Recipient, error) {
	if len(keys) == 0 {
		return nil, errors.New("no public keys configured")
	}
	seen := map[string]bool{}
	var out []age.Recipient
	for _, k := range keys {
		k = strings.TrimSpace(k)
		if strings.HasPrefix(strings.ToUpper(k), "AGE-SECRET-KEY-") {
			// Never echo the value: it is a private key.
			return nil, errors.New("a private key was given where a public key is expected; remove it from the configuration")
		}
		if strings.ContainsAny(k, " \t\r\n") {
			// Backups name the keys that open them, exactly as they are here.
			return nil, fmt.Errorf("public key %q: give every key on its own, without comments", k)
		}
		if seen[k] {
			return nil, fmt.Errorf("public key %s is listed twice", k)
		}
		seen[k] = true
		r, err := age.ParseRecipients(strings.NewReader(k))
		if err != nil {
			return nil, fmt.Errorf("public key %q: %w", k, err)
		}
		out = append(out, r...)
	}
	return out, nil
}

// LoadIdentities reads private keys from a file.
func LoadIdentities(path string) ([]age.Identity, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	ids, err := age.ParseIdentities(bytes.NewReader(b))
	if err != nil {
		// The parser's message can quote the input, so don't pass it on.
		return nil, fmt.Errorf("%s does not contain a valid age private key", path)
	}
	return ids, nil
}

// WriteNewKey creates a private key file and returns its public key.
// It refuses to overwrite an existing file.
func WriteNewKey(path string) (string, error) {
	id, err := age.GenerateX25519Identity()
	if err != nil {
		return "", err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	_, err = fmt.Fprintf(f, "# created: %s\n# public key: %s\n%s\n",
		time.Now().UTC().Format(time.RFC3339), id.Recipient(), id)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(path)
		return "", err
	}
	return id.Recipient().String(), nil
}

// Encrypt returns a writer that encrypts to w. Close must be called and
// checked; without it the output is incomplete.
func Encrypt(w io.Writer, to []age.Recipient) (io.WriteCloser, error) { return age.Encrypt(w, to...) }

// ErrWrongKey means none of the given private keys opens the file.
var ErrWrongKey = errors.New("this private key does not open the backup")

// Decrypt returns a reader of the plaintext of r.
func Decrypt(r io.Reader, ids []age.Identity) (io.Reader, error) {
	out, err := age.Decrypt(r, ids...)
	var nomatch *age.NoIdentityMatchError
	if errors.As(err, &nomatch) {
		return nil, ErrWrongKey
	}
	return out, err
}
