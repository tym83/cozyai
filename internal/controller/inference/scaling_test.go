package inference

import (
	"context"
	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"strconv"
	"testing"
	"time"
)

func TestSharedDrain(t *testing.T) {
	server := miniredis.RunT(t)
	c := redis.NewClient(&redis.Options{Addr: server.Addr()})
	defer c.Close()
	gate := &ValkeyIdleGate{Client: c}
	ctx := context.Background()
	now := time.Unix(1700000000, 0)
	server.SetTime(now)
	prefix := "cozyai:ep:{e:tenant/endpoint}:"
	check := func(active, want bool) {
		t.Helper()
		got, err := gate.ShouldStop(ctx, "tenant/endpoint", time.Minute, 5*time.Second, active)
		if err != nil || got != want {
			t.Fatalf("stop=%v want=%v err=%v", got, want, err)
		}
	}
	check(false, false) // Unknown activity must never terminate a running request.
	server.Set(prefix+"last", strconv.FormatInt(now.Add(-2*time.Minute).UnixMilli(), 10))
	server.HSet(prefix+"inflight", "gateway-a", "1")
	check(false, false)
	server.HSet(prefix+"inflight", "gateway-a", "0")
	check(false, false) // Start draining, but do not stop in the same probe.
	server.SetTime(now.Add(4 * time.Second))
	check(false, false)
	server.SetTime(now.Add(6 * time.Second))
	check(false, true)
	// Another controller sees the same drain state after leader failover.
	other := &ValkeyIdleGate{Client: c}
	stopped, err := other.ShouldStop(ctx, "tenant/endpoint", time.Minute, 5*time.Second, false)
	if err != nil || !stopped {
		t.Fatalf("shared drain lost: %v %v", stopped, err)
	}
	check(true, false)
	if server.Exists(prefix + "draining") {
		t.Fatal("activation did not cancel drain")
	}
	check(false, false)
	server.HSet(prefix+"inflight", "gateway-b", "1")
	server.SetTime(now.Add(20 * time.Second))
	check(false, false)
	if server.Exists(prefix + "draining") {
		t.Fatal("new request did not cancel drain")
	}
}

func TestSharedScaleUpDemand(t *testing.T) {
	server := miniredis.RunT(t)
	c := redis.NewClient(&redis.Options{Addr: server.Addr()})
	defer c.Close()
	gate := &ValkeyIdleGate{Client: c}
	key := "cozyai:ep:{e:tenant/endpoint}:inflight"
	for _, tc := range []struct {
		a, b              string
		target, max, want int32
		invalid           bool
	}{
		{"0", "0", 4, 8, 0, false}, {"3", "2", 4, 8, 2, false}, {"50", "50", 4, 8, 8, false}, {"bad", "1", 4, 8, 0, true},
	} {
		server.HSet(key, "gateway-a", tc.a, "gateway-b", tc.b)
		got, err := gate.DesiredReplicas(context.Background(), "tenant/endpoint", tc.target, tc.max)
		if (err != nil) != tc.invalid || got != tc.want {
			t.Fatalf("%+v: got %d, %v", tc, got, err)
		}
	}
}
