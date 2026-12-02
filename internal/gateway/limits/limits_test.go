package limits

import (
	"context"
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
			srv := miniredis.RunT(t)
			rd := redis.NewClient(&redis.Options{Addr: srv.Addr()})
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
	s := miniredis.RunT(t)
	rd := redis.NewClient(&redis.Options{Addr: s.Addr()})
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
	if _, err := Money("1.0000000001"); err == nil {
		t.Fatal("precision lost")
	}
	if n, e := Cost("0.123456789", 1); e != nil || n != 124 {
		t.Fatalf("cost %d %v", n, e)
	}
}

func TestBudgetOverrunStopsFurtherAdmission(t *testing.T) {
	ctx := context.Background()
	srv := miniredis.RunT(t)
	rd := redis.NewClient(&redis.Options{Addr: srv.Addr()})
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
