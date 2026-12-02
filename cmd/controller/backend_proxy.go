package main

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"time"

	"github.com/tym83/cozyai/internal/inferenceproxy"
	ctrl "sigs.k8s.io/controller-runtime"
)

func runBackendProxy() error {
	upstream, _ := url.Parse("http://127.0.0.1:8000")
	server := &http.Server{Addr: ":8084", Handler: inferenceproxy.Handler("/etc/cozyai/backend/token", upstream), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 90 * time.Second}
	ctx := ctrl.SetupSignalHandler()
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdown)
	}()
	err := server.ListenAndServe()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
