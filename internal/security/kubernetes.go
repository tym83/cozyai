package security

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"os"
	"sync"
	"time"

	"k8s.io/client-go/rest"
)

// HardenKubernetesConfig preserves cluster authentication and certificate rotation
// while applying the same TLS and corporate-root policy as application clients.
// client-go creates transports independently of http.DefaultTransport.
func HardenKubernetesConfig(input *rest.Config) (*rest.Config, error) {
	if input == nil {
		return nil, errors.New("kubernetes configuration is nil")
	}
	if input.Insecure {
		return nil, errors.New("kubernetes TLS verification cannot be disabled")
	}
	cfg := rest.CopyConfig(input)
	// SPDY needs a non-nil TLS config even with system roots and no client cert.
	// Do not manufacture ServerName: HTTPS proxies have a different TLS identity.
	if len(cfg.NextProtos) == 0 {
		cfg.NextProtos = []string{"http/1.1"}
	}
	corporateFile := os.Getenv("SSL_CERT_FILE")
	clusterFile := cfg.CAFile
	if len(cfg.CAData) > 0 {
		clusterFile = ""
	}
	var roots []byte
	if path := corporateFile; path != "" {
		var err error
		roots, err = os.ReadFile(path) // #nosec G703 -- Paths come from operator trust configuration, not untrusted requests.
		if err != nil {
			return nil, fmt.Errorf("read corporate Kubernetes roots: %w", err)
		}
		if !x509.NewCertPool().AppendCertsFromPEM(roots) {
			return nil, errors.New("invalid corporate Kubernetes roots")
		}
	}
	previous := cfg.WrapTransport
	cfg.WrapTransport = func(rt http.RoundTripper) http.RoundTripper {
		base := rt
		if cfg.Transport == nil {
			base = kubernetesBaseTransport(rt)
		}
		switch transport := base.(type) {
		case *http.Transport:
			// Keep the original cache/rotation owner alive, and observe CA transport
			// swaps before every request. Never mutate a cached transport shared by
			// other clients or discard its certificate-rotation lifecycle.
			rt = &kubernetesPolicyTransport{original: rt, unwrap: cfg.Transport == nil, corporateFile: corporateFile, clusterFile: clusterFile}
		case interface{ TLSClientConfig() *tls.Config }:
			// SPDY is constructed per exec connection, outside the HTTP transport cache.
			config := transport.TLSClientConfig()
			currentRoots, err := readKubernetesRoots(corporateFile)
			if err != nil || config == nil || applyKubernetesTLS(config, currentRoots) != nil {
				return rejectedKubernetesTransport{}
			}
		default:
			return rejectedKubernetesTransport{}
		}
		if previous != nil {
			return previous(rt)
		}
		return rt
	}
	return cfg, nil
}

func applyKubernetesTLS(config *tls.Config, roots []byte) error {
	if config.InsecureSkipVerify {
		return errors.New("kubernetes TLS verification cannot be disabled")
	}
	ApplyTLSConfig(config)
	if len(roots) > 0 {
		pool := config.RootCAs
		if pool == nil {
			// Like Startup, an explicit bank bundle replaces the default system
			// CA file. Reusing SystemCertPool would retain a revoked bank root
			// from Go's process-wide root cache after bundle rotation.
			pool = x509.NewCertPool()
		} else {
			pool = pool.Clone()
		}
		if !pool.AppendCertsFromPEM(roots) {
			return errors.New("invalid corporate roots")
		}
		config.RootCAs = pool
	}
	return nil
}

// This is called before authentication/provider wrappers. client-go's own cache
// and atomic CA-reload holders expose their current transport through this API.
// Caller-supplied wrappers are never unwrapped, since they can implement policy.
func kubernetesBaseTransport(rt http.RoundTripper) http.RoundTripper {
	for range 16 {
		wrapper, ok := rt.(interface{ WrappedRoundTripper() http.RoundTripper })
		if !ok {
			return rt
		}
		rt = wrapper.WrappedRoundTripper()
	}
	return rejectedKubernetesTransport{}
}

type kubernetesPolicyTransport struct {
	original      http.RoundTripper
	unwrap        bool
	corporateFile string
	clusterFile   string
	corporateData []byte
	clusterData   []byte
	checkedAt     time.Time
	rootError     bool
	mu            sync.Mutex
	base          *http.Transport
	secured       *http.Transport
}

func (t *kubernetesPolicyTransport) WrappedRoundTripper() http.RoundTripper {
	t.mu.Lock()
	defer t.mu.Unlock()
	original := t.original
	if t.unwrap {
		original = kubernetesBaseTransport(original)
	}
	base, ok := original.(*http.Transport)
	if !ok {
		return rejectedKubernetesTransport{}
	}
	now := time.Now()
	if t.base == base && t.secured != nil && now.Sub(t.checkedAt) < time.Second {
		if t.rootError {
			return rejectedKubernetesTransport{}
		}
		return t.secured
	}
	t.checkedAt = now
	corporate, corporateErr := readKubernetesRoots(t.corporateFile)
	cluster, clusterErr := readKubernetesRoots(t.clusterFile)
	if corporateErr != nil || clusterErr != nil {
		t.rootError = true
		if t.secured != nil {
			t.secured.CloseIdleConnections()
		}
		return rejectedKubernetesTransport{}
	}
	t.rootError = false
	if t.base == base && t.secured != nil && bytes.Equal(t.corporateData, corporate) && bytes.Equal(t.clusterData, cluster) {
		return t.secured
	}
	clone := base.Clone()
	if clone.TLSClientConfig == nil {
		clone.TLSClientConfig = &tls.Config{}
	}
	if t.clusterFile != "" {
		pool := x509.NewCertPool()
		pool.AppendCertsFromPEM(cluster) // readKubernetesRoots validated it.
		clone.TLSClientConfig.RootCAs = pool
	}
	if applyKubernetesTLS(clone.TLSClientConfig, corporate) != nil {
		return rejectedKubernetesTransport{}
	}
	// Do not reuse HTTP/2 closures/pools belonging to the cached transport.
	// A resumed session must not retain trust verified against an older bundle.
	clone.TLSClientConfig.ClientSessionCache = nil
	clone.TLSNextProto = nil
	clone.ForceAttemptHTTP2 = true
	if t.secured != nil {
		t.secured.CloseIdleConnections()
	}
	t.base, t.secured = base, clone
	t.corporateData, t.clusterData = corporate, cluster
	return clone
}

func (t *kubernetesPolicyTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	response, err := t.WrappedRoundTripper().RoundTrip(request)
	if err != nil {
		return response, fmt.Errorf("kubernetes request: %w", err)
	}
	return response, nil
}

func (t *kubernetesPolicyTransport) CloseIdleConnections() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.secured != nil {
		t.secured.CloseIdleConnections()
	}
}

type rejectedKubernetesTransport struct{}

func (rejectedKubernetesTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("kubernetes transport cannot enforce TLS policy")
}

func readKubernetesRoots(path string) ([]byte, error) {
	if path == "" {
		return nil, nil
	}
	data, err := os.ReadFile(path) // #nosec G703 -- Paths come from operator trust configuration, not untrusted requests.
	if err != nil {
		return nil, fmt.Errorf("kubernetes transport: %w", err)
	}
	if !x509.NewCertPool().AppendCertsFromPEM(data) {
		return nil, errors.New("invalid Kubernetes trust bundle")
	}
	return data, nil
}
