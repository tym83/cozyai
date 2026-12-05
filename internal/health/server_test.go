package health

import (
	"context"
	"testing"
	"time"
)

func TestServerStopsWithoutLeadership(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	s := &Server{Address: "127.0.0.1:0", Component: "controller"}
	if s.NeedLeaderElection() {
		t.Fatal("standby replica must expose health")
	}
	done := make(chan error, 1)
	go func() { done <- s.Start(ctx) }()
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("health server did not stop")
	}
}
