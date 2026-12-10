// Command networkprobe is a disposable acceptance-test fixture, never a platform service.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/tym83/cozyai/internal/security"
)

//nolint:forbidigo // Standalone e2e command must return a nonzero process status when the probe fails.
func main() {
	security.Startup()
	mode := flag.String("mode", "client", "server, proxy or client")
	target := flag.String("target", "", "Allowed HTTPS authority")
	flag.Parse()
	switch *mode {
	case "server":
		s := &http.Server{Addr: ":8443", TLSConfig: security.TLSConfig(), ReadHeaderTimeout: 5 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("corporate-root-ok")) })}
		if err := s.ListenAndServeTLS("/cert/tls.crt", "/cert/tls.key"); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	case "proxy":
		s := &http.Server{Addr: ":3128", ReadHeaderTimeout: 5 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodConnect || r.Host != *target {
				http.Error(w, "destination forbidden", http.StatusForbidden)
				return
			}
			upstream, err := (&net.Dialer{Timeout: 3 * time.Second}).DialContext(r.Context(), "tcp", *target) // #nosec G704 -- Target is an operator-supplied fixed test authority; Host must match it.
			if err != nil {
				http.Error(w, "unreachable", http.StatusBadGateway)
				return
			}
			hijacker, ok := w.(http.Hijacker)
			if !ok {
				_ = upstream.Close()
				http.Error(w, "CONNECT unsupported", http.StatusInternalServerError)
				return
			}
			downstream, _, err := hijacker.Hijack()
			if err != nil {
				_ = upstream.Close()
				return
			}
			_, _ = downstream.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
			go func() { defer upstream.Close(); defer downstream.Close(); _, _ = io.Copy(upstream, downstream) }()
			go func() { defer upstream.Close(); defer downstream.Close(); _, _ = io.Copy(downstream, upstream) }()
		})}
		if err := s.ListenAndServe(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	case "client":
		if err := probe(*target); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	default:
		fmt.Fprintln(os.Stderr, "unknown mode")
		os.Exit(2)
	}
}

func probe(target string) error {
	start := time.Now()
	client := &http.Client{Timeout: 10 * time.Second}
	request, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://"+target, nil)
	if err != nil {
		return fmt.Errorf("create network probe: %w", err)
	}
	resp, err := client.Do(request)
	if err != nil {
		return fmt.Errorf("corporate proxy HTTPS: %w", err)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1024))
	_ = resp.Body.Close()
	if err != nil || resp.StatusCode != http.StatusOK || string(body) != "corporate-root-ok" {
		return errors.New("unexpected corporate HTTPS response")
	}
	blocked := 0
	for i := range 3 {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		c, e := (&net.Dialer{}).DialContext(ctx, "tcp", "1.1.1.1:443")
		cancel()
		if e == nil {
			_ = c.Close()
			return fmt.Errorf("direct public egress succeeded on attempt %d", i+1)
		}
		blocked++
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	c, err := (&net.Dialer{}).DialContext(ctx, "tcp", target)
	if err == nil {
		_ = c.Close()
		return errors.New("direct target connection bypassed proxy")
	}
	if time.Since(start) > 30*time.Second {
		return errors.New("probe exceeded 30 seconds")
	}
	if err := json.NewEncoder(os.Stdout).Encode(map[string]any{"scenario": "K8", "status": "passed", "proxyHTTPS": 1, "directPublicBlocked": blocked, "directTargetBlocked": true, "elapsedSeconds": time.Since(start).Seconds()}); err != nil {
		return fmt.Errorf("encode network evidence: %w", err)
	}
	return nil
}
