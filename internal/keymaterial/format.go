// Package keymaterial implements gateway API keys: the key format, HMAC hashing
// with a rotated pepper, the replica-local key cache with LISTEN/NOTIFY and
// periodic resync, the key admin API and the APIKey reconciler.
package keymaterial

import (
	"crypto/rand"
	"errors"
	"math/big"
	"strings"
)

// Key format: "sk-cozy-<prefix>_<secret>", prefix 8 characters [a-z0-9],
// secret 32 random bytes in base62 (docs/contracts.md section 6.1).
const (
	KeyPrefix   = "sk-cozy-"
	prefixLen   = 8
	secretBytes = 32
	// secretLen is the base62 length of 32 bytes, left-padded with zeros.
	secretLen    = 43
	base62       = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
	prefixLetter = "abcdefghijklmnopqrstuvwxyz0123456789"
)

// ErrMalformed means a string is not a gateway key.
var ErrMalformed = errors.New("malformed API key")

// Generate returns a new key and its public prefix.
func Generate() (key, prefix string, err error) {
	p := make([]byte, prefixLen)
	for i := range p {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(prefixLetter))))
		if err != nil {
			return "", "", err
		}
		p[i] = prefixLetter[n.Int64()]
	}
	raw := make([]byte, secretBytes)
	if _, err := rand.Read(raw); err != nil {
		return "", "", err
	}
	s := encodeBase62(raw)
	for len(s) < secretLen {
		s = "0" + s
	}
	return KeyPrefix + string(p) + "_" + s, string(p), nil
}

func encodeBase62(b []byte) string {
	n := new(big.Int).SetBytes(b)
	if n.Sign() == 0 {
		return "0"
	}
	base := big.NewInt(62)
	mod := new(big.Int)
	var out []byte
	for n.Sign() > 0 {
		n.DivMod(n, base, mod)
		out = append(out, base62[mod.Int64()])
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return string(out)
}

// Parse validates the shape of a gateway key and returns its prefix.
func Parse(key string) (prefix string, err error) {
	rest, ok := strings.CutPrefix(key, KeyPrefix)
	if !ok {
		return "", ErrMalformed
	}
	p, secret, ok := strings.Cut(rest, "_")
	if !ok || len(p) != prefixLen || len(secret) != secretLen {
		return "", ErrMalformed
	}
	for _, c := range p {
		if !strings.ContainsRune(prefixLetter, c) {
			return "", ErrMalformed
		}
	}
	for _, c := range secret {
		if !strings.ContainsRune(base62, c) {
			return "", ErrMalformed
		}
	}
	return p, nil
}

// DisplayPrefix is the prefix shown for key material that is not in the
// gateway format (externally provisioned keys): "x" and 7 hex digits of
// the HMAC, so that it stays non-secret.
func DisplayPrefix(material string, hmac []byte) string {
	if p, err := Parse(material); err == nil {
		return p
	}
	const hex = "0123456789abcdef"
	out := []byte{'x'}
	for i := 0; len(out) < prefixLen; i++ {
		out = append(out, hex[hmac[i/2]>>(4*(1-uint(i%2)))&0xf])
	}
	return string(out)
}
