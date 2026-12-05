package limits

import (
	"context"
	"crypto/fips140"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func TestThreeReplicas(t *testing.T) {
	for _, tc := range []struct {
		name         string
		limit        Limit
		tokens, cost int64
		want         int64
	}{{"rpm", Limit{RPM: 60}, 1, 0, 60}, {"tpm", Limit{TPM: 10000}, 200, 0, 50}, {"concurrency", Limit{Concurrency: 12}, 1, 0, 12}, {"budget", Limit{Budget: 1000}, 1, 100, 3}} {
		t.Run(tc.name, func(t *testing.T) {
			rd := testRedis(t)
			defer rd.Close()
			ms := []*Manager{{Redis: rd, Replica: "a", Replicas: 3}, {Redis: rd, Replica: "b", Replicas: 3}, {Redis: rd, Replica: "c", Replicas: 3}}
			for _, m := range ms {
				m.Now = func() time.Time { return time.Unix(1800000000, 0) }
			}
			l := tc.limit
			l.Entity = "k:key"
			l.Period = "today"
			var accepted atomic.Int64
			var wg sync.WaitGroup
			var mu sync.Mutex
			var tickets []*Ticket
			for i := 0; i < 200; i++ {
				wg.Add(1)
				go func(i int) {
					defer wg.Done()
					ticket, err := ms[i%3].Acquire(context.Background(), []Limit{l}, tc.tokens, tc.cost)
					if err == nil {
						accepted.Add(1)
						mu.Lock()
						tickets = append(tickets, ticket)
						mu.Unlock()
					}
				}(i)
			}
			wg.Wait()
			if accepted.Load() != tc.want {
				t.Fatalf("accepted %d, want %d", accepted.Load(), tc.want)
			}
			for _, ticket := range tickets {
				if err := ticket.Settle(context.Background(), 0, 0); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}
func TestRollbackFallbackAndMoney(t *testing.T) {
	ctx := context.Background()
	rd := testRedis(t)
	defer rd.Close()
	m := &Manager{Redis: rd, Replica: "a", Replicas: 3}
	key := Limit{Entity: "k:a", Concurrency: 1}
	tenant := Limit{Entity: "t:a", Budget: 10, Spent: 10}
	if _, err := m.Acquire(ctx, []Limit{key, tenant}, 1, 1); err == nil {
		t.Fatal("budget accepted")
	}
	ticket, err := m.Acquire(ctx, []Limit{key}, 1, 0)
	if err != nil {
		t.Fatal("rollback leaked concurrency", err)
	}
	if err = ticket.Settle(ctx, 1, 0); err != nil {
		t.Fatal(err)
	}
	local := &Manager{Replicas: 3}
	for i := 0; i < 3; i++ {
		_, err := local.Acquire(ctx, []Limit{{Entity: "k:a", RPM: 6}}, 1, 0)
		if (err == nil) != (i < 2) {
			t.Fatalf("fallback request %d: %v", i, err)
		}
	}
	if _, err = local.Acquire(ctx, []Limit{{Entity: "k:b", Budget: 100}}, 1, 1); err == nil {
		t.Fatal("unavailable budget accepted")
	}
	for _, v := range []struct {
		s    string
		want int64
	}{{"0.000000001", 1}, {"12.34", 12340000000}, {"-1", -1000000000}} {
		n, err := Money(v.s)
		if err != nil || n != v.want {
			t.Fatalf("money %s = %d %v", v.s, n, err)
		}
	}

}

func TestBudgetOverrunStopsFurtherAdmission(t *testing.T) {
	ctx := context.Background()
	rd := testRedis(t)
	defer rd.Close()
	m := &Manager{Redis: rd, Replica: "a", Replicas: 3}
	l := Limit{Entity: "k:budget", Budget: 100, Period: "month"}
	ticket, err := m.Acquire(ctx, []Limit{l}, 10, 10)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = m.Acquire(ctx, []Limit{l}, 10, 10); err == nil {
		t.Fatal("second unsettled budget request admitted")
	}
	if err = ticket.Settle(ctx, 20, 120); err != nil {
		t.Fatal(err)
	}
	if err = ticket.Settle(ctx, 20, 120); err != nil {
		t.Fatal(err)
	}
	if _, err = m.Acquire(ctx, []Limit{l}, 1, 1); err == nil {
		t.Fatal("overspent budget admitted")
	}
	spent, err := rd.Get(ctx, "cozyai:budget:{k:budget}:month").Int64()
	if err != nil || spent != 120 {
		t.Fatal("settlement was not idempotent", spent, err)
	}
}

// The fake Redis server uses SHA-1 internally for the Redis wire protocol.
// Strict FIPS tests exercise the client against a separate Valkey service.
func testRedis(t *testing.T) *redis.Client {
	t.Helper()
	if address := os.Getenv("COZYAI_TEST_VALKEY_ADDR"); address != "" {
		c := redis.NewClient(&redis.Options{Addr: address, DB: 1})
		if err := c.FlushDB(t.Context()).Err(); err != nil {
			t.Fatal(err)
		}
		return c
	}
	if fips140.Enabled() {
		if os.Getenv("CI") != "" {
			t.Fatal("FIPS CI requires COZYAI_TEST_VALKEY_ADDR")
		}
		t.Skip("strict FIPS limits integration requires an external Valkey (COZYAI_TEST_VALKEY_ADDR)")
	}
	return redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
}
