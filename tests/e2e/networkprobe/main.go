// Command networkprobe is a disposable acceptance-test fixture, never a platform service.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/tym83/cozyai/internal/security"
)

func main() {
	security.Startup()
	mode := flag.String("mode", "client", "server, proxy or client")
	target := flag.String("target", "", "Allowed HTTPS authority")
	flag.Parse()
	switch *mode {
	case "server":
		s := &http.Server{Addr: ":8443", TLSConfig: security.TLSConfig(), ReadHeaderTimeout: 5 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("corporate-root-ok")) })}
		if err := s.ListenAndServeTLS("/cert/tls.crt", "/cert/tls.key"); err != nil {
			panic(err)
		}
	case "proxy":
		s := &http.Server{Addr: ":3128", ReadHeaderTimeout: 5 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != "CONNECT" || r.Host != *target {
				http.Error(w, "destination forbidden", 403)
				return
			}
			upstream, err := net.DialTimeout("tcp", r.Host, 3*time.Second)
			if err != nil {
				http.Error(w, "unreachable", 502)
				return
			}
			downstream, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				upstream.Close()
				return
			}
			_, _ = downstream.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
			go func() { defer upstream.Close(); defer downstream.Close(); _, _ = io.Copy(upstream, downstream) }()
			go func() { defer upstream.Close(); defer downstream.Close(); _, _ = io.Copy(downstream, upstream) }()
		})}
		if err := s.ListenAndServe(); err != nil {
			panic(err)
		}
	case "client":
		if err := probe(*target); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	default:
		panic("unknown mode")
	}
}
func probe(target string) error {
	start := time.Now()
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Get("https://" + target)
	if err != nil {
		return fmt.Errorf("corporate proxy HTTPS: %w", err)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1024))
	resp.Body.Close()
	if err != nil || resp.StatusCode != 200 || string(body) != "corporate-root-ok" {
		return fmt.Errorf("unexpected corporate HTTPS response")
	}
	blocked := 0
	for i := 0; i < 3; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		c, e := (&net.Dialer{}).DialContext(ctx, "tcp", "1.1.1.1:443")
		cancel()
		if e == nil {
			c.Close()
			return fmt.Errorf("direct public egress succeeded on attempt %d", i+1)
		}
		blocked++
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	c, err := (&net.Dialer{}).DialContext(ctx, "tcp", target)
	if err == nil {
		c.Close()
		return fmt.Errorf("direct target connection bypassed proxy")
	}
	if time.Since(start) > 30*time.Second {
		return fmt.Errorf("probe exceeded 30 seconds")
	}
	return json.NewEncoder(os.Stdout).Encode(map[string]any{"scenario": "K8", "status": "passed", "proxyHTTPS": 1, "directPublicBlocked": blocked, "directTargetBlocked": true, "elapsedSeconds": time.Since(start).Seconds()})
}
