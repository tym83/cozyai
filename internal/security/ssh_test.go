package security

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"math/big"
	"testing"

	"golang.org/x/crypto/ssh"
)

func TestSSHKeyPolicy(t *testing.T) {
	for _, key := range []any{ed25519.PublicKey(make([]byte, 32)), &rsa.PublicKey{N: new(big.Int).Lsh(big.NewInt(1), 1023), E: 65537}} {
		public, err := ssh.NewPublicKey(key)
		if err != nil {
			t.Fatal(err)
		}
		if ValidateSSHPublicKey(public) == nil {
			t.Fatal("unsupported key accepted", public.Type())
		}
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	host, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := SSHHostSigner(host); err != nil {
		t.Fatal(err)
	}
}
