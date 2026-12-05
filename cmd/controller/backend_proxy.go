package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/tym83/cozyai/internal/inferenceproxy"
	"github.com/tym83/cozyai/internal/telemetry"
)

func runBackendProxy(metricsOnly bool, metricsPort int) error {
	if metricsPort != 8000 && metricsPort != 8002 {
		return fmt.Errorf("metrics upstream must be the vLLM or Triton port")
	}
	metricsURL, _ := url.Parse(fmt.Sprintf("http://127.0.0.1:%d", metricsPort))
	servers := []*http.Server{{Addr: ":8085", Handler: telemetry.HTTP("proxy.metrics", inferenceproxy.MetricsHandler(metricsURL)), ReadHeaderTimeout: 10 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: 90 * time.Second}}
	if !metricsOnly {
		upstream, _ := url.Parse("http://127.0.0.1:8000")
		servers = append(servers, &http.Server{Addr: ":8084", Handler: telemetry.HTTP("proxy.inference", inferenceproxy.Handler("/etc/cozyai/backend/token", upstream)), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 90 * time.Second})
	}
	ctx := ctrl.SetupSignalHandler()
	results := make(chan error, len(servers))
	for _, server := range servers {
		go func() { results <- server.ListenAndServe() }()
	}
	var err error
	select {
	case err = <-results:
	case <-ctx.Done():
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for _, server := range servers {
		_ = server.Shutdown(shutdown)
	}
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
