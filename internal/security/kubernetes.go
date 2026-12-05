package security

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net/http"
	"net/url"
	"os"

	"k8s.io/client-go/rest"
)

// HardenKubernetesConfig preserves cluster authentication and certificate rotation
// while applying the same TLS and corporate-root policy as application clients.
// client-go creates transports independently of http.DefaultTransport.
func HardenKubernetesConfig(input *rest.Config) (*rest.Config, error) {
	if input == nil {
		return nil, fmt.Errorf("Kubernetes configuration is nil")
	}
	if input.Insecure {
		return nil, fmt.Errorf("Kubernetes TLS verification cannot be disabled")
	}
	cfg := rest.CopyConfig(input)
	endpoint, err := url.Parse(cfg.Host)
	if err != nil || endpoint.Hostname() == "" {
		return nil, fmt.Errorf("invalid Kubernetes API URL")
	}
	// Besides preserving normal SNI behavior, this ensures SPDY receives a non-nil
	// TLS config even when the cluster uses system roots and no client certificate.
	if cfg.ServerName == "" {
		cfg.ServerName = endpoint.Hostname()
	}
	if path := os.Getenv("SSL_CERT_FILE"); path != "" {
		roots, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("read corporate Kubernetes roots: %w", err)
		}
		if !x509.NewCertPool().AppendCertsFromPEM(roots) {
			return nil, fmt.Errorf("invalid corporate Kubernetes roots")
		}
		clusterRoots := cfg.CAData
		if len(clusterRoots) == 0 && cfg.CAFile != "" {
			clusterRoots, err = os.ReadFile(cfg.CAFile)
			if err != nil {
				return nil, fmt.Errorf("read Kubernetes cluster roots: %w", err)
			}
		}
		if len(clusterRoots) > 0 && !x509.NewCertPool().AppendCertsFromPEM(clusterRoots) {
			return nil, fmt.Errorf("invalid Kubernetes cluster roots")
		}
		cfg.CAData = append(append(append([]byte{}, clusterRoots...), '\n'), roots...)
		cfg.CAFile = ""
	}
	previous := cfg.WrapTransport
	cfg.WrapTransport = func(rt http.RoundTripper) http.RoundTripper {
		original := rt
		// client-go 0.37 wraps its cached transport for weak-reference lifetime
		// tracking. This runs before authentication/provider wrappers. Never
		// unwrap a caller-supplied transport: it may implement additional policy.
		if cfg.Transport == nil {
			for depth := 0; depth < 16; depth++ {
				wrapper, ok := rt.(interface{ WrappedRoundTripper() http.RoundTripper })
				if !ok {
					break
				}
				rt = wrapper.WrappedRoundTripper()
			}
		}
		switch transport := rt.(type) {
		case *http.Transport:
			clone := transport.Clone()
			if clone.TLSClientConfig == nil {
				clone.TLSClientConfig = &tls.Config{}
			}
			if clone.TLSClientConfig.InsecureSkipVerify {
				return rejectedKubernetesTransport{}
			}
			ApplyTLSConfig(clone.TLSClientConfig)
			// Do not share HTTP/2 closures/pools from client-go's cached transport.
			clone.TLSNextProto = nil
			clone.ForceAttemptHTTP2 = true
			rt = &retainedKubernetesTransport{RoundTripper: clone, original: original}
		case interface{ TLSClientConfig() *tls.Config }:
			// Kubernetes exec's SPDY transport is constructed per connection, never
			// shared through client-go's HTTP transport cache. Keep the same upgrader.
			config := transport.TLSClientConfig()
			if config == nil || config.InsecureSkipVerify {
				return rejectedKubernetesTransport{}
			}
			ApplyTLSConfig(config)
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

type rejectedKubernetesTransport struct{}

func (rejectedKubernetesTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, fmt.Errorf("Kubernetes transport cannot enforce TLS policy")
}

// Retain the cache owner so client-go's finalizer cannot stop certificate-rotation
// tracking while the cloned transport is in use. Its pooled connections and TLS
// policy remain independent; callers still see the wrapped transport normally.
type retainedKubernetesTransport struct {
	http.RoundTripper
	original http.RoundTripper
}

func (t *retainedKubernetesTransport) WrappedRoundTripper() http.RoundTripper { return t.RoundTripper }
func (t *retainedKubernetesTransport) CloseIdleConnections() {
	if closer, ok := t.RoundTripper.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}
