package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"time"

	"github.com/tym83/cozyai/internal/workbench/worker"
)

const (
	progressAddress = "127.0.0.1:8081"
	readinessPath   = "/readyz"
	livenessPath    = "/healthz"
)

func progressHandler(ctx context.Context, health *worker.Progress) http.Handler {
	mux := http.NewServeMux()
	for path, check := range map[string]func(time.Time) bool{readinessPath: health.Ready, livenessPath: health.Healthy} {
		mux.HandleFunc("GET "+path, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			if ctx.Err() != nil || !check(time.Now()) {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusOK)
		})
	}
	return mux
}

// The health listener is loopback-only and returns status codes without content,
// source identifiers, configuration or credentials. No Service exposes it.
func runWithProgress(ctx context.Context, health *worker.Progress, run func(context.Context) error) error {
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", progressAddress)
	if err != nil {
		return fmt.Errorf("ingestion health: listen: %w", err)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	server := &http.Server{Handler: progressHandler(ctx, health), ReadHeaderTimeout: 2 * time.Second, ReadTimeout: 3 * time.Second, WriteTimeout: 3 * time.Second, IdleTimeout: 10 * time.Second, MaxHeaderBytes: 4096}
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener); cancel() }()
	runErr := run(ctx)
	closeErr := server.Close()
	serveErr := <-done
	if errors.Is(serveErr, http.ErrServerClosed) {
		serveErr = nil
	}
	if err := errors.Join(runErr, closeErr, serveErr); err != nil {
		return fmt.Errorf("ingestion health: runtime: %w", err)
	}
	return nil
}

func probeProgress(ctx context.Context, path string) error {
	if path != livenessPath && path != readinessPath {
		return errors.New("invalid ingestion probe path")
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+progressAddress+path, nil)
	if err != nil {
		return errors.New("invalid ingestion probe")
	}
	transport := &http.Transport{Proxy: nil, DialContext: (&net.Dialer{Timeout: time.Second}).DialContext, ResponseHeaderTimeout: time.Second}
	defer transport.CloseIdleConnections()
	cl := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return errors.New("ingestion probe redirect rejected") }}
	response, err := cl.Do(req)
	if err != nil {
		return errors.New("ingestion health unavailable")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return errors.New("ingestion health check failed")
	}
	return nil
}
