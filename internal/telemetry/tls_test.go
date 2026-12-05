package telemetry

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestExporterTLSConfiguration(t *testing.T) {
	server := httptest.NewTLSServer(nil)
	defer server.Close()
	dir := t.TempDir()
	certFile, keyFile := filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	key, err := x509.MarshalPKCS8PrivateKey(server.TLS.Certificates[0].PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key}), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSL_CERT_FILE", certFile)
	t.Setenv("OTEL_EXPORTER_OTLP_CERTIFICATE", filepath.Join(dir, "missing.pem"))
	for _, signal := range []string{"TRACES", "METRICS", "LOGS"} {
		t.Run(signal, func(t *testing.T) {
			prefix := "OTEL_EXPORTER_OTLP_" + signal + "_"
			t.Setenv(prefix+"CERTIFICATE", certFile)
			t.Setenv(prefix+"CLIENT_CERTIFICATE", certFile)
			t.Setenv(prefix+"CLIENT_KEY", keyFile)
			config, err := exporterTLS(signal)
			if err != nil {
				t.Fatal(err)
			}
			if config.MinVersion != tls.VersionTLS12 || config.InsecureSkipVerify || len(config.Certificates) != 1 {
				t.Fatalf("TLS policy or client identity lost: %+v", config)
			}
			if _, err := server.Certificate().Verify(x509.VerifyOptions{Roots: config.RootCAs}); err != nil {
				t.Fatal(err)
			}
			if err := config.VerifyConnection(tls.ConnectionState{Version: tls.VersionTLS13, CipherSuite: tls.TLS_CHACHA20_POLY1305_SHA256}); err == nil {
				t.Fatal("non-approved cipher accepted")
			}
			t.Setenv(prefix+"CLIENT_KEY", "")
			if _, err := exporterTLS(signal); err == nil {
				t.Fatal("incomplete client identity accepted")
			}
			t.Setenv(prefix+"CERTIFICATE", keyFile)
			if _, err := exporterTLS(signal); err == nil {
				t.Fatal("invalid CA accepted")
			}
		})
	}
	if _, err := exporterTLS("TRACES"); err == nil {
		t.Fatal("missing generic CA accepted")
	}
}
