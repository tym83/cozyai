package security

import (
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
)

func TestCorporateCAProxyAndTLS(t *testing.T) {
	backend := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("corporate")) }))
	backend.TLS = TLSConfig()
	backend.StartTLS()
	defer backend.Close()
	var tunnels atomic.Int64
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			http.Error(w, "CONNECT required", http.StatusMethodNotAllowed)
			return
		}
		upstream, err := (&net.Dialer{}).DialContext(r.Context(), "tcp", r.Host) // #nosec G704 -- Test-only CONNECT proxy dials the local httptest destination.
		if err != nil {
			http.Error(w, "unreachable", http.StatusBadGateway)
			return
		}
		downstream, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			_ = upstream.Close()
			return
		}
		tunnels.Add(1)
		_, _ = downstream.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
		go func() { defer upstream.Close(); defer downstream.Close(); _, _ = io.Copy(upstream, downstream) }()
		go func() { defer upstream.Close(); defer downstream.Close(); _, _ = io.Copy(downstream, upstream) }()
	}))
	defer proxy.Close()
	proxyURL, _ := url.Parse(proxy.URL)
	policy := TLSConfig()
	tr := &http.Transport{TLSClientConfig: policy, Proxy: http.ProxyURL(proxyURL)}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr}
	if resp, err := client.Do(testTLSRequest(t, backend.URL)); err == nil {
		_ = resp.Body.Close()
		t.Fatal("untrusted corporate CA accepted")
	}
	roots := x509.NewCertPool()
	roots.AddCert(backend.Certificate())
	tr.TLSClientConfig = policy.Clone()
	tr.TLSClientConfig.RootCAs = roots
	resp, err := client.Do(testTLSRequest(t, backend.URL))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if tunnels.Load() < 2 {
		t.Fatal("proxy bypassed")
	}
	for _, version := range []uint16{tls.VersionTLS10, tls.VersionTLS11} {
		old := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		old.TLS = &tls.Config{MinVersion: version, MaxVersion: version}
		old.StartTLS()
		tr.CloseIdleConnections()
		tr.TLSClientConfig = policy.Clone()
		tr.TLSClientConfig.RootCAs = roots
		resp, err := client.Do(testTLSRequest(t, old.URL))
		old.Close()
		if err == nil {
			_ = resp.Body.Close()
			t.Fatalf("accepted TLS %x", version)
		}
	}
}

func testTLSRequest(t *testing.T, target string) *http.Request {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, target, nil)
	if err != nil {
		t.Fatal(err)
	}
	return request
}
