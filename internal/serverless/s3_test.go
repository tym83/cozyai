package serverless

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/tym83/cozyai/internal/security"
)

func TestS3RoundTrip(t *testing.T) {
	var data []byte
	calls := 0
	ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.Path != "/bucket/endpoint/object" {
			t.Error(r.URL.Path)
		}
		if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential=test/") || r.Header.Get("X-Amz-Content-Sha256") == "" || r.Header.Get("X-Amz-Date") == "" {
			t.Error("missing SigV4 headers")
		}
		switch r.Method {
		case "PUT":
			data, _ = io.ReadAll(r.Body)
		case "GET":
			_, _ = w.Write(data)
		case "DELETE":
			data = nil
		}
	}))
	ts.TLS = security.TLSConfig()
	ts.StartTLS()
	defer ts.Close()
	client := ts.Client()
	transport := client.Transport.(*http.Transport)
	transport.TLSClientConfig.CurvePreferences = security.TLSConfig().CurvePreferences
	transport.TLSClientConfig.MinVersion = security.TLSConfig().MinVersion
	transport.TLSClientConfig.CipherSuites = security.TLSConfig().CipherSuites
	s := &S3{Endpoint: ts.URL, Bucket: "bucket", Region: "us-east-1", AccessKey: "test", SecretKey: "test-secret-at-least-32-bytes-long", Client: client}
	if e := s.Put(t.Context(), "endpoint/object", []byte(`{"test":1}`)); e != nil {
		t.Fatal(e)
	}
	b, e := s.Get(t.Context(), "endpoint/object")
	if e != nil || string(b) != `{"test":1}` {
		t.Fatalf("%s %v", b, e)
	}
	if e := s.Delete(t.Context(), "endpoint/object"); e != nil {
		t.Fatal(e)
	}
	if data != nil || calls != 3 {
		t.Fatal("delete not sent")
	}
}
