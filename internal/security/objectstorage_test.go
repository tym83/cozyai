package security

import (
	"crypto/tls"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

func TestObjectStorageCorporateTLS(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery != "object-lock=" || !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 ") {
			t.Errorf("unexpected S3 request: %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(`<ObjectLockConfiguration><ObjectLockEnabled>Enabled</ObjectLockEnabled><Rule><DefaultRetention><Mode>COMPLIANCE</Mode><Years>5</Years></DefaultRetention></Rule></ObjectLockConfiguration>`))
	}))
	defer server.Close()
	file := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(file, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSL_CERT_FILE", file)
	transport, err := ObjectStorageTransport()
	if err != nil {
		t.Fatal(err)
	}
	defer transport.CloseIdleConnections()
	if !transport.DisableCompression || transport.Proxy == nil {
		t.Fatal("S3 compression/proxy policy lost")
	}
	if err := transport.TLSClientConfig.VerifyConnection(tls.ConnectionState{Version: tls.VersionTLS12, CipherSuite: tls.TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305_SHA256}); err == nil {
		t.Fatal("non-approved S3 cipher accepted")
	}
	client, err := minio.New(strings.TrimPrefix(server.URL, "https://"), &minio.Options{Secure: true, Region: "us-east-1", Creds: credentials.NewStaticV4("access", strings.Repeat("s", 32), ""), Transport: transport})
	if err != nil {
		t.Fatal(err)
	}
	lock, mode, validity, duration, err := client.GetObjectLockConfig(t.Context(), "audit")
	if err != nil {
		t.Fatal(err)
	}
	if lock != "Enabled" || mode == nil || *mode != minio.Compliance || validity == nil || *validity != 5 || duration == nil || *duration != minio.Years {
		t.Fatalf("Object Lock response lost: %v %v %v", mode, validity, duration)
	}
}
