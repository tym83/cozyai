// Package security defines the process cryptographic policy.
package security

import (
	"crypto/fips140"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
)

// RequiredModule is set by the FIPS image build. Runtime environment variables
// cannot disable the startup check in a FIPS binary.
var RequiredModule string

// TLSConfig restricts accepted connections to TLS 1.2+ with AES-GCM.
// Go does not expose a TLS 1.3 cipher preference; VerifyConnection rejects
// non-approved negotiation in standard builds. FIPS builds additionally prevent
// non-approved algorithm use inside the cryptographic module.
func TLSConfig() *tls.Config {
	return &tls.Config{MinVersion: tls.VersionTLS12, CipherSuites: []uint16{
		tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256, tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384,
		tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256, tls.TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384,
	}, CurvePreferences: []tls.CurveID{tls.CurveP256, tls.CurveP384}, VerifyConnection: verifyTLSConnection}
}

// verifyTLSConnection runs for fresh and resumed connections before application data.
func verifyTLSConnection(state tls.ConnectionState) error {
	switch state.Version {
	case tls.VersionTLS12:
		switch state.CipherSuite {
		case tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256, tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384,
			tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256, tls.TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384:
			return nil
		}
	case tls.VersionTLS13:
		if state.CipherSuite == tls.TLS_AES_128_GCM_SHA256 || state.CipherSuite == tls.TLS_AES_256_GCM_SHA384 {
			return nil
		}
	}
	return fmt.Errorf("TLS policy rejected version %#x cipher %s", state.Version, tls.CipherSuiteName(state.CipherSuite))
}

// Check runs before opening listeners. The module itself performs integrity and
// algorithm self-tests; this additionally checks the required build identity and
// the HMAC-SHA256 path used for platform credentials (RFC 4231 test case 1).
func Check() error {
	if RequiredModule != "" && (!fips140.Enabled() || fips140.Version() != RequiredModule) {
		return fmt.Errorf("required FIPS module %s is not active (enabled=%v, version=%s)", RequiredModule, fips140.Enabled(), fips140.Version())
	}
	key := make([]byte, 20)
	for i := range key {
		key[i] = 0x0b
	}
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte("Hi There"))
	if hex.EncodeToString(mac.Sum(nil)) != "b0344c61d8db38535ca8afceaf0bf12b881dc200c9833da726e9376c2e32cff7" {
		return errors.New("HMAC-SHA256 self-check failed")
	}
	return nil
}

// Startup is called once, before clients or goroutines are created.
//
//nolint:revive,forbidigo // Startup deliberately terminates before any service or client can start under an invalid policy.
func Startup() {
	if err := Check(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		fmt.Fprintln(os.Stderr, "unsupported default transport")
		os.Exit(1)
	}
	transport := base.Clone()
	transport.TLSClientConfig = TLSConfig()
	if bundleFile := os.Getenv("SSL_CERT_FILE"); bundleFile != "" {
		bundle, err := os.ReadFile(bundleFile) // #nosec G703 -- Operator-configured CA bundle, never an HTTP or tenant input.
		roots := x509.NewCertPool()
		if err != nil || !roots.AppendCertsFromPEM(bundle) {
			fmt.Fprintln(os.Stderr, "configured corporate CA bundle is unreadable or invalid")
			os.Exit(1)
		}
		transport.TLSClientConfig.RootCAs = roots
	}
	http.DefaultTransport = transport
}

// ApplyTLSConfig preserves certificates and callbacks while enforcing the TLS policy.
func ApplyTLSConfig(c *tls.Config) {
	policy := TLSConfig()
	if c.MinVersion < policy.MinVersion {
		c.MinVersion = policy.MinVersion
	}
	c.CipherSuites, c.CurvePreferences = policy.CipherSuites, policy.CurvePreferences
	previous := c.VerifyConnection
	c.VerifyConnection = func(state tls.ConnectionState) error {
		if err := verifyTLSConnection(state); err != nil {
			return err
		}
		if previous != nil {
			return previous(state)
		}
		return nil
	}
}

// CorporateTLSConfig merges explicit peer roots with the operator CA bundle and approved TLS policy.
func CorporateTLSConfig(peerRoots *x509.CertPool) (*tls.Config, error) {
	config := TLSConfig()
	config.RootCAs = peerRoots
	roots, err := readKubernetesRoots(os.Getenv("SSL_CERT_FILE"))
	if err != nil {
		return nil, fmt.Errorf("read corporate TLS roots: %w", err)
	}
	if err := applyKubernetesTLS(config, roots); err != nil {
		return nil, err
	}
	return config, nil
}

// ObjectStorageTransport applies the corporate policy to SDKs that otherwise
// create an independent transport. Compression stays disabled to preserve S3
// object bytes and lengths.
func ObjectStorageTransport() (*http.Transport, error) {
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return nil, errors.New("unsupported default object storage transport")
	}
	config, err := CorporateTLSConfig(nil)
	if err != nil {
		return nil, err
	}
	transport := base.Clone()
	transport.TLSClientConfig = config
	transport.Proxy = http.ProxyFromEnvironment
	transport.DisableCompression = true
	return transport, nil
}
