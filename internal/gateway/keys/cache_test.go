package keys

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tym83/cozyai/internal/store"
	gwtest "github.com/tym83/cozyai/internal/store/storetest"
)

func testRing(t *testing.T) *Keyring {
	t.Helper()
	r, err := NewKeyring("k1", map[string][]byte{"k1": []byte(strings.Repeat("p", 32))})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func newKey(t *testing.T, st store.APIKeys, ring *Keyring, id string, mut func(*store.APIKey)) string {
	t.Helper()
	material, prefix, err := Generate()
	if err != nil {
		t.Fatal(err)
	}
	k := store.APIKey{ID: id, Prefix: prefix, HMAC: ring.Sum(ring.Current(), material), HMACKeyID: ring.Current(), OwnerKind: "service", Owner: "svc", Tenant: "tenant-a"}
	if mut != nil {
		mut(&k)
	}
	if err := st.Create(context.Background(), k); err != nil {
		t.Fatal(err)
	}
	return material
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) Add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func TestCacheAuthenticate(t *testing.T) {
	ctx := context.Background()
	st := gwtest.NewAPIKeys()
	ring := testRing(t)
	clk := &clock{t: time.Now()}
	past := clk.Now().Add(-time.Hour)
	good := newKey(t, st, ring, "00000000-0000-0000-0000-000000000001", nil)
	expired := newKey(t, st, ring, "00000000-0000-0000-0000-000000000002", func(k *store.APIKey) { k.ExpiresAt = &past })
	cidr := newKey(t, st, ring, "00000000-0000-0000-0000-000000000003", func(k *store.APIKey) {
		k.AllowedCIDRs = []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}
	})
	c := NewCache(st, ring, CacheOptions{Now: clk.Now})
	if _, err := c.Authenticate(ctx, good, netip.Addr{}); !errors.Is(err, ErrUnsynced) {
		t.Fatalf("before sync: %v", err)
	}
	if err := c.FullSync(ctx); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		key  string
		ip   string
		want error
	}{
		{"good", good, "1.2.3.4", nil},
		{"expired", expired, "1.2.3.4", ErrRevokedKey},
		{"cidr ok", cidr, "10.1.2.3", nil},
		{"cidr mapped v6", cidr, "::ffff:10.1.2.3", nil},
		{"cidr denied", cidr, "192.168.0.1", ErrSourceDenied},
		{"unknown", "sk-cozy-zzzzzzzz_" + strings.Repeat("0", 43), "1.2.3.4", ErrUnknownKey},
		{"empty", "", "1.2.3.4", ErrUnknownKey},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := c.Authenticate(ctx, tc.key, netip.MustParseAddr(tc.ip))
			if !errors.Is(err, tc.want) {
				t.Fatalf("got %v want %v", err, tc.want)
			}
		})
	}

	// A key created after the sync is found through the database.
	late := newKey(t, st, ring, "00000000-0000-0000-0000-000000000004", nil)
	if _, err := c.Authenticate(ctx, late, netip.Addr{}); err != nil {
		t.Fatalf("late key: %v", err)
	}

	// Database down and cache stale: known keys keep working, unknown keys
	// are refused (fail closed).
	st.SetDown(true)
	clk.Add(31 * time.Second)
	if _, err := c.Authenticate(ctx, good, netip.Addr{}); err != nil {
		t.Fatalf("known key with stale cache: %v", err)
	}
	clk.Add(5 * time.Second)
	unknown, _, _ := Generate()
	if _, err := c.Authenticate(ctx, unknown, netip.Addr{}); !errors.Is(err, ErrUnsynced) {
		t.Fatalf("unknown key with stale cache: %v", err)
	}
	if c.Synced() {
		t.Fatal("stale cache reports synced")
	}
}

// Revocation through one replica's store write reaches all replicas within
// the 5 s SLO through LISTEN/NOTIFY.
func TestCacheRevocationAcrossReplicas(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st := gwtest.NewAPIKeys()
	ring := testRing(t)
	id := "00000000-0000-0000-0000-00000000000a"
	material := newKey(t, st, ring, id, nil)
	var caches []*Cache
	for range 3 {
		c := NewCache(st, ring, CacheOptions{})
		go c.Run(ctx)
		caches = append(caches, c)
	}
	waitFor(t, 2*time.Second, func() bool {
		for _, c := range caches {
			if _, err := c.Authenticate(ctx, material, netip.Addr{}); err != nil {
				return false
			}
		}
		return true
	})
	// Give LISTEN time to register.
	time.Sleep(600 * time.Millisecond)
	start := time.Now()
	if err := st.Revoke(ctx, id, time.Now()); err != nil {
		t.Fatal(err)
	}
	// The database goes down shortly after the revocation; replicas keep
	// serving known keys from the cache but no longer the revoked one.
	time.Sleep(300 * time.Millisecond)
	st.SetDown(true)
	waitFor(t, 5*time.Second, func() bool {
		for _, c := range caches {
			if _, err := c.Authenticate(ctx, material, netip.Addr{}); !errors.Is(err, ErrRevokedKey) {
				return false
			}
		}
		return true
	})
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("revocation took %v", d)
	}
}

// Without LISTEN the incremental poll still meets the SLO.
func TestCachePollWithoutListen(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st := &noListen{APIKeys: gwtest.NewAPIKeys()}
	ring := testRing(t)
	id := "00000000-0000-0000-0000-00000000000b"
	material := newKey(t, st, ring, id, nil)
	c := NewCache(st, ring, CacheOptions{Poll: 200 * time.Millisecond})
	go c.Run(ctx)
	waitFor(t, 2*time.Second, func() bool { _, err := c.Authenticate(ctx, material, netip.Addr{}); return err == nil })
	if err := st.Revoke(ctx, id, time.Now()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 5*time.Second, func() bool {
		_, err := c.Authenticate(ctx, material, netip.Addr{})
		return errors.Is(err, ErrRevokedKey)
	})
}

type noListen struct{ *gwtest.APIKeys }

func (n *noListen) Listen(ctx context.Context, _ func(string)) error {
	return errors.New("listen unsupported")
}

func waitFor(t *testing.T, d time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("condition not met within %v", d)
}
