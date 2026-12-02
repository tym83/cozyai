// Package inferenceproxy authenticates gateway requests before forwarding them
// to the model engine on the same pod. It never executes model code.
package inferenceproxy

import (
	"crypto/subtle"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
)

func Handler(tokenFile string, upstream *url.URL) http.Handler {
	proxy := httputil.NewSingleHostReverseProxy(upstream)
	proxy.FlushInterval = -1
	proxy.ErrorHandler = func(w http.ResponseWriter, _ *http.Request, _ error) {
		http.Error(w, "backend unavailable", http.StatusBadGateway)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" && r.Method == http.MethodGet {
			w.WriteHeader(http.StatusOK)
			return
		}
		token, err := os.ReadFile(tokenFile)
		wanted := strings.TrimSpace(string(token))
		got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if err != nil || len(wanted) < 32 || subtle.ConstantTimeCompare([]byte(wanted), []byte(got)) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if !strings.HasPrefix(r.URL.Path, "/v1/") && !strings.HasPrefix(r.URL.Path, "/v2/") {
			http.NotFound(w, r)
			return
		}
		r.Header.Del("Authorization")
		r.Header.Del("Proxy-Authorization")
		proxy.ServeHTTP(w, r)
	})
}

// SecretName is shared by controller and gateway; the UID prevents name reuse.
func SecretName(uid string) string { return "cozyai-backend-" + uid }

// MetricsHandler exposes only the engine's metrics, never its inference API.
func MetricsHandler(upstream *url.URL) http.Handler {
	proxy := httputil.NewSingleHostReverseProxy(upstream)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if r.URL.Path == "/healthz" {
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.URL.Path != "/metrics" {
			http.NotFound(w, r)
			return
		}
		r.Header.Del("Authorization")
		r.Header.Del("Proxy-Authorization")
		proxy.ServeHTTP(w, r)
	})
}
