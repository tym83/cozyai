package contentlog

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
)

// TestOpenBao exercises actual transit crypto, rotation and idempotent deletion.
// CI supplies a disposable dev instance; never point this at a customer vault.
func TestOpenBao(t *testing.T) {
	address := os.Getenv("COZYAI_TEST_OPENBAO_URL")
	if address == "" {
		t.Skip("disposable OpenBao not configured")
	}
	token := os.Getenv("COZYAI_TEST_OPENBAO_TOKEN")
	if token == "" {
		t.Fatal("test token missing")
	}
	file := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(file, []byte(token), 0o600); err != nil { // #nosec G703 -- Path is supplied by the isolated test runner, never an HTTP caller.
		t.Fatal(err)
	}
	bao := Transit{URL: address, TokenFile: file, Client: HTTPClient()}
	ctx := t.Context()
	key := "cozyai-e2e-" + uuid.NewString()
	if err := bao.Create(ctx, key); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bao.Destroy(t.Context(), key) })
	first, err := bao.Encrypt(ctx, key, []byte("test content before rotation"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := bao.Hash(ctx, key, []byte("test content hash")); err != nil {
		t.Fatal(err)
	}
	if _, err := bao.call(ctx, "POST", "keys/"+key+"/rotate", map[string]any{}); err != nil {
		t.Fatal(err)
	}
	second, err := bao.Encrypt(ctx, key, []byte("test content after rotation"))
	if err != nil {
		t.Fatal(err)
	}
	for cipher, expected := range map[string]string{first: "test content before rotation", second: "test content after rotation"} {
		plain, err := bao.Decrypt(ctx, key, cipher)
		if err != nil || string(plain) != expected {
			t.Fatal("rotation broke readability", err)
		}
	}
	if err := bao.Destroy(ctx, key); err != nil {
		t.Fatal(err)
	}
	for _, cipher := range []string{first, second} {
		if _, err := bao.Decrypt(ctx, key, cipher); err == nil {
			t.Fatal("deleted key decrypts copied ciphertext")
		}
	}
	if err := bao.Destroy(ctx, key); err != nil {
		t.Fatal("deletion retry", err)
	}
}
