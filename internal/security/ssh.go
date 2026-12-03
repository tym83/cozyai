package security

import (
	"crypto/ecdsa"
	"crypto/rsa"
	"fmt"

	"golang.org/x/crypto/ssh"
)

// SSHConfig excludes legacy KEX, SHA-1 MACs and non-approved ciphers.
func SSHConfig() ssh.Config {
	return ssh.Config{KeyExchanges: []string{"ecdh-sha2-nistp256", "ecdh-sha2-nistp384"}, Ciphers: []string{"aes256-ctr", "aes128-ctr"}, MACs: []string{"hmac-sha2-256-etm@openssh.com", "hmac-sha2-256"}}
}
func SSHSignatureAlgorithms() []string {
	return []string{ssh.KeyAlgoECDSA256, ssh.KeyAlgoECDSA384, ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSASHA512}
}

// SSHHostSigner rejects unsupported host keys before accepting connections.
func sshKeyAlgorithms(key ssh.PublicKey) ([]string, error) {
	keyType := key.Type()
	public, ok := key.(ssh.CryptoPublicKey)
	if !ok {
		return nil, fmt.Errorf("SSH key must expose an approved public key")
	}
	var algorithms []string
	switch key := public.CryptoPublicKey().(type) {
	case *rsa.PublicKey:
		if key.N.BitLen() < 2048 {
			return nil, fmt.Errorf("SSH RSA host key must be at least 2048 bits")
		}
		algorithms = []string{ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSASHA512}
	case *ecdsa.PublicKey:
		if key.Curve.Params().BitSize != 256 && key.Curve.Params().BitSize != 384 {
			return nil, fmt.Errorf("SSH ECDSA host key must use P-256 or P-384")
		}
		algorithms = []string{keyType}
	default:
		return nil, fmt.Errorf("SSH key must be RSA or ECDSA P-256/P-384")
	}
	return algorithms, nil
}
func ValidateSSHPublicKey(key ssh.PublicKey) error {
	_, err := sshKeyAlgorithms(key)
	return err
}
func SSHHostSigner(host ssh.Signer) (ssh.Signer, error) {
	algorithms, err := sshKeyAlgorithms(host.PublicKey())
	if err != nil {
		return nil, err
	}
	signer, ok := host.(ssh.AlgorithmSigner)
	if !ok {
		return nil, fmt.Errorf("SSH host signer must support explicit algorithms")
	}
	return ssh.NewSignerWithAlgorithms(signer, algorithms)
}
