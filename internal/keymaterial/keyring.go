package keymaterial

import (
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Keyring holds the HMAC secrets ("pepper") by key id. The current id hashes
// new keys; lookups try every id, newest first, so that the secret can be
// rotated: add a new id, make it current, re-issue keys, remove the old id.
type Keyring struct {
	current string
	secrets map[string][]byte
	order   []string
}

// NewKeyring builds a keyring from explicit secrets.
func NewKeyring(current string, secrets map[string][]byte) (*Keyring, error) {
	if _, ok := secrets[current]; !ok {
		return nil, fmt.Errorf("current HMAC key id %q has no secret", current)
	}
	k := &Keyring{current: current, secrets: map[string][]byte{}}
	for id, s := range secrets {
		if len(s) < 32 {
			return nil, fmt.Errorf("HMAC secret %q is shorter than 32 bytes", id)
		}
		k.secrets[id] = slices.Clone(s)
		k.order = append(k.order, id)
	}
	slices.Sort(k.order)
	slices.Reverse(k.order)
	// The current id is tried first.
	k.order = slices.DeleteFunc(k.order, func(s string) bool { return s == current })
	k.order = append([]string{current}, k.order...)
	return k, nil
}

// LoadKeyring reads a mounted Secret directory: one file per key id, and an
// optional file "current" naming the current id (default: the greatest id).
func LoadKeyring(dir string) (*Keyring, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	secrets := map[string][]byte{}
	current := ""
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, ".") || e.IsDir() {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return nil, err
		}
		if name == "current" {
			current = strings.TrimSpace(string(b))
			continue
		}
		secrets[name] = []byte(strings.TrimSpace(string(b)))
	}
	if len(secrets) == 0 {
		return nil, errors.New("no HMAC secrets in " + dir)
	}
	if current == "" {
		for id := range secrets {
			if id > current {
				current = id
			}
		}
	}
	return NewKeyring(current, secrets)
}

// Current is the id used for new keys.
func (k *Keyring) Current() string { return k.current }

// Sum returns HMAC-SHA-256 of the key material under the given id.
func (k *Keyring) Sum(id, material string) []byte {
	m := hmac.New(sha256.New, k.secrets[id])
	m.Write([]byte(material))
	return m.Sum(nil)
}

// Candidate is a hash under one keyring id.
type Candidate struct {
	KeyID string
	HMAC  []byte
}

// Candidates returns the hash of material under every id, current first.
func (k *Keyring) Candidates(material string) []Candidate {
	out := make([]Candidate, 0, len(k.order))
	for _, id := range k.order {
		out = append(out, Candidate{KeyID: id, HMAC: k.Sum(id, material)})
	}
	return out
}
