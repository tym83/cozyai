package limits

import (
	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"os"
	"testing"
)

func TestExternalProviderSharedAdmission(t *testing.T) {
	for _, real := range []bool{false, true} {
		name := "unit"
		if real {
			name = "Valkey"
		}
		t.Run(name, func(t *testing.T) {
			addr := os.Getenv("COZYAI_TEST_REDIS")
			if real && addr == "" {
				t.Skip("COZYAI_TEST_REDIS is not set")
			}
			if !real {
				addr = miniredis.RunT(t).Addr()
			}
			rd := redis.NewClient(&redis.Options{Addr: addr})
			defer rd.Close()
			id := "test-external-" + uuid.NewString()
			ms := []*Manager{{Redis: rd, Replica: id + "a", Replicas: 3}, {Redis: rd, Replica: id + "b", Replicas: 3}, {Redis: rd, Replica: id + "c", Replicas: 3}}
			ls := []Limit{{Entity: "k:" + id, RequireShared: true}, {Entity: "t:" + id, RequireShared: true}, {Entity: "external:" + id + ":azure", Budget: 1000, Period: "month", RequireShared: true}}
			accepted := 0
			for i := 0; i < 200; i++ {
				ticket, err := ms[i%3].Acquire(t.Context(), ls, 10, 100)
				if err != nil {
					continue
				}
				accepted++
				if err = ticket.Settle(t.Context(), 10, 100); err != nil {
					t.Fatal(err)
				}
			}
			if accepted != 10 {
				t.Fatalf("accepted %d, want exactly 10 of 200", accepted)
			}
			// A second provider and a second organization have independent caps.
			for _, entity := range []string{"external:" + id + ":bedrock", "external:" + id + "-other:azure"} {
				ticket, err := ms[0].Acquire(t.Context(), []Limit{{Entity: entity, Budget: 1000, Period: "month", RequireShared: true}}, 10, 100)
				if err != nil {
					t.Fatal(err)
				}
				if err = ticket.Settle(t.Context(), 10, 100); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
	m := &Manager{Replica: "outage", Replicas: 3}
	if _, err := m.Acquire(t.Context(), []Limit{{Entity: "external", RequireShared: true}}, 1, 0); err == nil {
		t.Fatal("external admission fell back locally")
	}
}
