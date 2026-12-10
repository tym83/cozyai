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

func withFIPS(t *testing.T, on bool) {
	t.Helper()
	previous := fipsMode
	fipsMode = func() bool { return on }
	t.Cleanup(func() { fipsMode = previous })
}

func sshKey(t *testing.T, key any) ssh.PublicKey {
	t.Helper()
	public, err := ssh.NewPublicKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return public
}

func TestSSHKeyPolicyFIPS(t *testing.T) {
	withFIPS(t, true)
	for _, key := range []any{ed25519.PublicKey(make([]byte, 32)), &rsa.PublicKey{N: new(big.Int).Lsh(big.NewInt(1), 1023), E: 65537}} {
		if public := sshKey(t, key); ValidateSSHPublicKey(public) == nil {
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
	if cfg := SSHConfig(); len(cfg.KeyExchanges) == 0 || len(SSHSignatureAlgorithms()) == 0 {
		t.Fatal("FIPS profile must restrict algorithms")
	}
}

func TestSSHKeyPolicyStandard(t *testing.T) {
	withFIPS(t, false)
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if err := ValidateSSHPublicKey(sshKey(t, public)); err != nil {
		t.Fatalf("Ed25519 user key rejected in the standard build: %v", err)
	}
	host, err := ssh.NewSignerFromKey(private)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := SSHHostSigner(host); err != nil {
		t.Fatalf("Ed25519 host key rejected in the standard build: %v", err)
	}
	if ValidateSSHPublicKey(sshKey(t, &rsa.PublicKey{N: new(big.Int).Lsh(big.NewInt(1), 1023), E: 65537})) == nil {
		t.Fatal("1024-bit RSA accepted")
	}
	if cfg := SSHConfig(); len(cfg.KeyExchanges) != 0 || SSHSignatureAlgorithms() != nil {
		t.Fatal("standard build must keep library defaults")
	}
}
