package security

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/fips140"
	"crypto/rsa"
	"errors"
	"fmt"

	"golang.org/x/crypto/ssh"
)

// fipsMode reports whether the approved-algorithm SSH profile applies. The
// standard build keeps the library defaults (curve25519, chacha20-poly1305,
// Ed25519 keys); only a FIPS build or an active FIPS module restricts them.
var fipsMode = func() bool { return RequiredModule != "" || fips140.Enabled() }

// FIPSMode reports whether the approved-algorithm profile is active.
func FIPSMode() bool { return fipsMode() }

// OverrideFIPSMode forces the profile for tests in other packages and returns a
// function restoring the detected mode. Production code must not call it.
func OverrideFIPSMode(on bool) (restore func()) {
	previous := fipsMode
	fipsMode = func() bool { return on }
	return func() { fipsMode = previous }
}

// SSHConfig excludes legacy KEX, SHA-1 MACs and non-approved ciphers in FIPS
// mode. The zero value keeps x/crypto/ssh's secure defaults.
func SSHConfig() ssh.Config {
	if !fipsMode() {
		return ssh.Config{}
	}
	return ssh.Config{KeyExchanges: []string{"ecdh-sha2-nistp256", "ecdh-sha2-nistp384"}, Ciphers: []string{"aes256-ctr", "aes128-ctr"}, MACs: []string{"hmac-sha2-256-etm@openssh.com", "hmac-sha2-256"}}
}

// SSHSignatureAlgorithms returns approved host and client signature algorithms
// in FIPS mode, or nil (library defaults) otherwise.
func SSHSignatureAlgorithms() []string {
	if !fipsMode() {
		return nil
	}
	return []string{ssh.KeyAlgoECDSA256, ssh.KeyAlgoECDSA384, ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSASHA512}
}

func sshKeyAlgorithms(key ssh.PublicKey) ([]string, error) {
	keyType := key.Type()
	public, ok := key.(ssh.CryptoPublicKey)
	if !ok {
		return nil, errors.New("SSH key must expose a supported public key")
	}
	switch key := public.CryptoPublicKey().(type) {
	case *rsa.PublicKey:
		if key.N.BitLen() < 2048 {
			return nil, errors.New("SSH RSA key must be at least 2048 bits")
		}
		return []string{ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSASHA512}, nil
	case *ecdsa.PublicKey:
		if key.Curve.Params().BitSize != 256 && key.Curve.Params().BitSize != 384 {
			return nil, errors.New("SSH ECDSA key must use P-256 or P-384")
		}
		return []string{keyType}, nil
	case ed25519.PublicKey:
		if fipsMode() {
			return nil, errors.New("SSH Ed25519 keys are not allowed in FIPS mode; use RSA (2048+) or ECDSA P-256/P-384")
		}
		return []string{ssh.KeyAlgoED25519}, nil
	default:
		return nil, errors.New("SSH key must be Ed25519, RSA (2048+) or ECDSA P-256/P-384")
	}
}

// ValidateSSHPublicKey rejects unsupported key types and sizes.
func ValidateSSHPublicKey(key ssh.PublicKey) error {
	_, err := sshKeyAlgorithms(key)
	return err
}

// SSHHostSigner restricts the host signer to the signature algorithms allowed
// for its key type under the active profile.
func SSHHostSigner(host ssh.Signer) (ssh.Signer, error) {
	algorithms, err := sshKeyAlgorithms(host.PublicKey())
	if err != nil {
		return nil, err
	}
	signer, ok := host.(ssh.AlgorithmSigner)
	if !ok {
		return nil, errors.New("SSH host signer must support explicit algorithms")
	}
	result, err := ssh.NewSignerWithAlgorithms(signer, algorithms)
	if err != nil {
		return nil, fmt.Errorf("configure SSH signer: %w", err)
	}
	return result, nil
}
