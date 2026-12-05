package telemetry

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"os"

	"github.com/tym83/cozyai/internal/security"
)

// exporterTLS preserves signal-specific OTEL trust and mTLS settings while
// enforcing the platform policy. Exporters own their transports, so changing
// http.DefaultTransport at startup does not secure these connections.
func exporterTLS(signal string) (*tls.Config, error) {
	setting := func(suffix string) string {
		if value := os.Getenv("OTEL_EXPORTER_OTLP_" + signal + "_" + suffix); value != "" {
			return value
		}
		return os.Getenv("OTEL_EXPORTER_OTLP_" + suffix)
	}
	var roots *x509.CertPool
	if path := setting("CERTIFICATE"); path != "" {
		data, err := os.ReadFile(path) // #nosec G703 -- Operator-configured trust file, not request input.
		if err != nil {
			return nil, fmt.Errorf("read OTLP %s CA: %w", signal, err)
		}
		roots = x509.NewCertPool()
		if !roots.AppendCertsFromPEM(data) {
			return nil, fmt.Errorf("invalid OTLP %s CA bundle", signal)
		}
	}
	config, err := security.CorporateTLSConfig(roots)
	if err != nil {
		return nil, fmt.Errorf("configure OTLP %s TLS: %w", signal, err)
	}
	cert, key := setting("CLIENT_CERTIFICATE"), setting("CLIENT_KEY")
	if cert != "" || key != "" {
		if cert == "" || key == "" {
			return nil, errors.New("OTLP client certificate and key must both be configured")
		}
		pair, err := tls.LoadX509KeyPair(cert, key)
		if err != nil {
			return nil, fmt.Errorf("load OTLP %s client certificate: %w", signal, err)
		}
		config.Certificates = []tls.Certificate{pair}
	}
	return config, nil
}
