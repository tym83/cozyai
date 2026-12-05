package health

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"time"
)

// Server is a manager runnable that serves identifiable liveness on every replica.
// Readiness preserves the controller's previous Ping check semantics.
type Server struct{ Address, Component string }

// NeedLeaderElection keeps health serving on leader and follower replicas.
func (s *Server) NeedLeaderElection() bool { return false }

// Start serves health until the manager context is cancelled.
func (s *Server) Start(ctx context.Context) error {
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", s.Address)
	if err != nil {
		return fmt.Errorf("listen for health: %w", err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", Identity(s.Component))
	mux.HandleFunc("GET /readyz", Identity(s.Component))
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			shutdown, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			_ = server.Shutdown(shutdown)
		case <-done:
		}
	}()
	err = server.Serve(listener)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("serve health: %w", err)
	}
	return nil
}
