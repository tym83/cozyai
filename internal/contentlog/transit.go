// Package contentlog owns encrypted content and audit runtime storage.
package contentlog

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
)

// Transit never exports key material. Its token is refreshed from a projected
// file for every call; HTTP redirects are forbidden by the configured client.
type Transit struct {
	URL, TokenFile string
	Client         *http.Client
}

var errKeyMissing = errors.New("transit key missing")

func (t *Transit) call(ctx context.Context, method, path string, input any) (map[string]any, error) {
	b, err := json.Marshal(input)
	if err != nil {
		return nil, operationError("content call", err)
	}
	token, err := os.ReadFile(t.TokenFile)
	if err != nil {
		return nil, operationError("content call", err)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(t.URL, "/")+"/v1/transit/"+path, bytes.NewReader(b))
	if err != nil {
		return nil, operationError("content call", err)
	}
	req.Header.Set("X-Vault-Token", strings.TrimSpace(string(token)))
	req.Header.Set("Content-Type", "application/json")
	resp, err := t.Client.Do(req)
	if err != nil {
		return nil, errors.New("transit unavailable")
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, errKeyMissing
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, errors.New("transit operation rejected")
	}
	if resp.StatusCode == http.StatusNoContent {
		return nil, nil
	}
	var result struct {
		Data map[string]any `json:"data"`
	}
	if err = json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&result); err != nil {
		return nil, operationError("content call", err)
	}
	return result.Data, nil
}

// Encrypt encrypts content using the system transit key.
func (t *Transit) Encrypt(ctx context.Context, key string, plain []byte) (string, error) {
	d, err := t.call(ctx, "POST", "encrypt/"+url.PathEscape(key), map[string]any{"plaintext": base64.StdEncoding.EncodeToString(plain)})
	if err != nil {
		return "", operationError("content Encrypt", err)
	}
	value, _ := d["ciphertext"].(string)
	if !strings.HasPrefix(value, "vault:v") {
		return "", errors.New("invalid transit ciphertext")
	}
	return value, nil
}

// Hash computes a keyed content digest without storing plaintext.
func (t *Transit) Hash(ctx context.Context, key string, plain []byte) (string, error) {
	d, err := t.call(ctx, "POST", "hmac/"+url.PathEscape(key), map[string]any{"input": base64.StdEncoding.EncodeToString(plain), "algorithm": "sha2-256"})
	if err != nil {
		return "", operationError("content Hash", err)
	}
	value, _ := d["hmac"].(string)
	if !strings.HasPrefix(value, "vault:v") {
		return "", errors.New("invalid transit HMAC")
	}
	return value, nil
}

// Create ensures a nonexportable AES-GCM transit key exists.
func (t *Transit) Create(ctx context.Context, key string) error {
	_, err := t.call(ctx, "POST", "keys/"+url.PathEscape(key), map[string]any{"type": "aes256-gcm96", "exportable": false, "allow_plaintext_backup": false})
	return operationError("content Create", err)
}

// Destroy fences future writes before deleting the live transit key.
func (t *Transit) Destroy(ctx context.Context, key string) error {
	_, err := t.call(ctx, "GET", "keys/"+url.PathEscape(key), nil)
	if errors.Is(err, errKeyMissing) {
		return nil
	}
	if err != nil {
		return operationError("content Destroy", err)
	}
	_, err = t.call(ctx, "POST", "keys/"+url.PathEscape(key)+"/config", map[string]any{"deletion_allowed": true})
	if err != nil {
		return operationError("content Destroy", err)
	}
	_, err = t.call(ctx, "DELETE", "keys/"+url.PathEscape(key), nil)
	return operationError("content Destroy", err)
}

// Decrypt decrypts a retained ciphertext using its transit key.
func (t *Transit) Decrypt(ctx context.Context, key, ciphertext string) ([]byte, error) {
	d, err := t.call(ctx, "POST", "decrypt/"+url.PathEscape(key), map[string]string{"ciphertext": ciphertext})
	if err != nil {
		return nil, operationError("content Decrypt", err)
	}
	value, ok := d["plaintext"].(string)
	if !ok {
		return nil, errors.New("invalid transit plaintext")
	}
	plain, err := base64.StdEncoding.DecodeString(value)
	return plain, operationError("decode transit plaintext", err)
}
