// Command workbench-qdrant-health gates a Qdrant Pod on its local HTTPS readiness.
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

func main() {
	wait := flag.Bool("wait", false, "Wait for termination; readiness is checked by a separate exec probe")
	flag.Parse()
	if *wait {
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
		<-ctx.Done()
		stop()
		return
	}
	if err := run(); err != nil {
		// Do not expose TLS identities, key material or server response bodies.
		fmt.Fprintln(os.Stderr, "local Qdrant readiness failed")
		os.Exit(1)
	}
}

func run() error {
	name := os.Getenv("QDRANT_SERVER_NAME")
	if name == "" {
		return errors.New("server name required")
	}
	ca, err := os.ReadFile("/etc/qdrant-health/ca.crt")
	if err != nil {
		return fmt.Errorf("read readiness CA: %w", err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		return errors.New("invalid CA")
	}
	cert, err := tls.LoadX509KeyPair("/etc/qdrant-health/tls.crt", "/etc/qdrant-health/tls.key")
	if err != nil {
		return fmt.Errorf("load readiness identity: %w", err)
	}
	return probe(context.Background(), "https://127.0.0.1:6333/readyz", &tls.Config{
		MinVersion: tls.VersionTLS12, RootCAs: roots, ServerName: name,
		Certificates: []tls.Certificate{cert},
	}, os.Getenv("QDRANT_READ_ONLY_API_KEY"))
}

func probe(ctx context.Context, endpoint string, config *tls.Config, key string) error {
	if key == "" {
		return errors.New("read-only key required")
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	transport := &http.Transport{
		Proxy: nil, TLSClientConfig: config,
		DialContext:         (&net.Dialer{Timeout: time.Second}).DialContext,
		TLSHandshakeTimeout: time.Second, ResponseHeaderTimeout: time.Second,
		MaxResponseHeaderBytes: 4096, DisableKeepAlives: true,
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error {
		return errors.New("redirect rejected")
	}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return fmt.Errorf("create readiness request: %w", err)
	}
	req.Header.Set("api-key", key)
	response, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("request readiness: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return errors.New("not ready")
	}
	return nil
}
