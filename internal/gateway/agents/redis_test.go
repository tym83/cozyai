package agents

import (
	"os"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

// Real Valkey semantics, including simultaneous calls through distinct clients.
func TestRedisDistributedLimit(t *testing.T) {
	addr := os.Getenv("COZYAI_TEST_REDIS")
	if addr == "" {
		t.Skip("COZYAI_TEST_REDIS is unset; CI runs against Valkey")
	}
	c1 := redis.NewClient(&redis.Options{Addr: addr})
	defer c1.Close()
	c2 := redis.NewClient(&redis.Options{Addr: addr})
	defer c2.Close()
	key := uuid.NewString()
	var allowed atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			c := c1
			if i%2 == 0 {
				c = c2
			}
			if err := (RedisLimiter{Client: c}).Allow(t.Context(), key, 10); err == nil {
				allowed.Add(1)
			} else if err != ErrRate {
				t.Errorf("unexpected denial: %v", err)
			}
		}(i)
	}
	wg.Wait()
	if allowed.Load() != 10 {
		t.Fatalf("admitted %d of 100; want exactly 10", allowed.Load())
	}
	if err := (RedisLimiter{Client: c1}).Allow(t.Context(), uuid.NewString(), 10); err != nil {
		t.Fatal("unrelated agent shared quota", err)
	}
	c1.Close()
	if err := (RedisLimiter{Client: c1}).Allow(t.Context(), key, 10); err != ErrUnavailable {
		t.Fatal("outage did not fail closed", err)
	}
}
