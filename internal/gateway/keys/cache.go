package keys

import (
	"context"
	"errors"
	"log/slog"
	"net/netip"
	"sync"
	"time"

	"github.com/tym83/cozyai/internal/keymaterial"
	"github.com/tym83/cozyai/internal/store"
)

// Authentication errors. The HTTP layer maps all of them to 401
// invalid_api_key; they differ only in logs and metrics.
var (
	ErrUnknownKey   = errors.New("unknown API key")
	ErrRevokedKey   = errors.New("revoked or expired API key")
	ErrSourceDenied = errors.New("source address not allowed for the key")
	// ErrUnsynced: the cache has not synchronised for longer than MaxStale,
	// so keys it does not know are refused (fail closed).
	ErrUnsynced = errors.New("key cache is stale; unknown keys are refused")
)

// CacheOptions tune the key cache.
type CacheOptions struct {
	// Resync is the full resynchronisation period (default 30 s).
	Resync time.Duration
	// MaxStale is how long after the last successful sync unknown keys are
	// still looked up in the database (default 30 s). Known keys keep
	// working from the cache regardless.
	MaxStale time.Duration
	// Poll is the incremental poll period used while LISTEN is not
	// connected, so that revocation stays within its 5 s SLO (default 2 s).
	Poll time.Duration
	// NegativeTTL caches misses so that random keys do not hit the
	// database on every request (default 2 s).
	NegativeTTL time.Duration
	Logger      *slog.Logger
	Now         func() time.Time
	// OnSync is called after every successful full sync (metrics).
	OnSync func(keys int)
}

// Cache is a replica-local cache of api_keys keyed by HMAC.
type Cache struct {
	st   store.APIKeys
	ring *Keyring
	o    CacheOptions

	mu        sync.RWMutex
	byHMAC    map[string]store.APIKey
	hmacByID  map[string]string
	misses    map[string]time.Time
	lastSync  time.Time
	maxUpdate time.Time
	listening bool
}

// NewCache builds a cache; call Run to synchronise it.
func NewCache(st store.APIKeys, ring *Keyring, o CacheOptions) *Cache {
	if o.Resync == 0 {
		o.Resync = 30 * time.Second
	}
	if o.MaxStale == 0 {
		o.MaxStale = 30 * time.Second
	}
	if o.Poll == 0 {
		o.Poll = 2 * time.Second
	}
	if o.NegativeTTL == 0 {
		o.NegativeTTL = 2 * time.Second
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	return &Cache{st: st, ring: ring, o: o, byHMAC: map[string]store.APIKey{}, hmacByID: map[string]string{}, misses: map[string]time.Time{}}
}

// Keyring returns the HMAC keyring.
func (c *Cache) Keyring() *Keyring { return c.ring }

// Synced reports whether the last full sync is recent enough to trust
// misses.
func (c *Cache) Synced() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return !c.lastSync.IsZero() && c.o.Now().Sub(c.lastSync) <= c.o.MaxStale
}

// LastSync is the time of the last successful full sync.
func (c *Cache) LastSync() time.Time {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.lastSync
}

func (c *Cache) put(k store.APIKey) {
	h := string(k.HMAC)
	if old, ok := c.hmacByID[k.ID]; ok && old != h {
		delete(c.byHMAC, old)
	}
	c.byHMAC[h] = k
	c.hmacByID[k.ID] = h
	delete(c.misses, h)
	if k.UpdatedAt.After(c.maxUpdate) {
		c.maxUpdate = k.UpdatedAt
	}
}

// Put inserts or replaces a key in the cache (used by the admin API right
// after creation and revocation, before NOTIFY arrives).
func (c *Cache) Put(k store.APIKey) {
	c.mu.Lock()
	c.put(k)
	c.mu.Unlock()
}

// FullSync replaces the cache with every key in the store.
func (c *Cache) FullSync(ctx context.Context) error {
	all, err := c.st.ListChangedSince(ctx, time.Time{})
	if err != nil {
		return err
	}
	c.mu.Lock()
	c.byHMAC = make(map[string]store.APIKey, len(all))
	c.hmacByID = make(map[string]string, len(all))
	c.misses = map[string]time.Time{}
	for _, k := range all {
		c.put(k)
	}
	c.lastSync = c.o.Now()
	c.mu.Unlock()
	if c.o.OnSync != nil {
		c.o.OnSync(len(all))
	}
	return nil
}

// refresh reloads one key after a notification.
func (c *Cache) refresh(ctx context.Context, id string) {
	k, err := c.st.Get(ctx, id)
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case err == nil:
		c.put(k)
	case errors.Is(err, store.ErrNotFound):
		if h, ok := c.hmacByID[id]; ok {
			delete(c.byHMAC, h)
			delete(c.hmacByID, id)
		}
	default:
		c.o.Logger.Warn("key refresh failed", "id", id, "err", err)
	}
}

func (c *Cache) poll(ctx context.Context) error {
	c.mu.RLock()
	since := c.maxUpdate.Add(-2 * time.Second)
	c.mu.RUnlock()
	changed, err := c.st.ListChangedSince(ctx, since)
	if err != nil {
		return err
	}
	c.mu.Lock()
	for _, k := range changed {
		c.put(k)
	}
	c.mu.Unlock()
	return nil
}

// Run synchronises the cache until ctx ends: LISTEN for changes, a full
// sync every Resync, and an incremental poll while LISTEN is down.
func (c *Cache) Run(ctx context.Context) {
	if err := c.FullSync(ctx); err != nil {
		c.o.Logger.Error("initial key sync failed", "err", err)
	}
	go c.listen(ctx)
	full := time.NewTicker(c.o.Resync)
	defer full.Stop()
	poll := time.NewTicker(c.o.Poll)
	defer poll.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-full.C:
			if err := c.FullSync(ctx); err != nil {
				c.o.Logger.Warn("key resync failed", "err", err)
			}
		case <-poll.C:
			// Poll even while LISTEN appears connected: a half-open socket must
			// not suppress the revocation fallback.
			pctx, cancel := context.WithTimeout(ctx, c.o.Poll)
			if err := c.poll(pctx); err != nil {
				c.o.Logger.Debug("key poll failed", "err", err)
			}
			cancel()
		}
	}
}

func (c *Cache) setListening(v bool) {
	c.mu.Lock()
	c.listening = v
	c.mu.Unlock()
}

func (c *Cache) listen(ctx context.Context) {
	for ctx.Err() == nil {
		lctx, cancel := context.WithCancel(ctx)
		// Mark listening only once the first notification can arrive; a
		// failed Listen returns promptly and we keep polling.
		started := time.AfterFunc(500*time.Millisecond, func() { c.setListening(true) })
		err := c.st.Listen(lctx, func(id string) { c.refresh(ctx, id) })
		started.Stop()
		cancel()
		c.setListening(false)
		if ctx.Err() != nil {
			return
		}
		c.o.Logger.Warn("key LISTEN ended; polling until it reconnects", "err", err)
		// Catch up on what was missed while disconnected.
		_ = c.poll(ctx)
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}

// Authenticate resolves key material to a usable key.
func (c *Cache) Authenticate(ctx context.Context, material string, remote netip.Addr) (store.APIKey, error) {
	if material == "" {
		return store.APIKey{}, ErrUnknownKey
	}
	cands := c.ring.Candidates(material)
	now := c.o.Now()
	c.mu.RLock()
	var (
		k     store.APIKey
		found bool
	)
	for _, cd := range cands {
		if k, found = c.byHMAC[string(cd.HMAC)]; found && k.HMACKeyID == cd.KeyID {
			break
		}
		found = false
	}
	synced := !c.lastSync.IsZero() && now.Sub(c.lastSync) <= c.o.MaxStale
	negative := false
	if !found {
		if t, ok := c.misses[string(cands[0].HMAC)]; ok && now.Sub(t) < c.o.NegativeTTL {
			negative = true
		}
	}
	c.mu.RUnlock()

	if !found {
		if !synced {
			return store.APIKey{}, ErrUnsynced
		}
		if negative {
			return store.APIKey{}, ErrUnknownKey
		}
		// Gateway-format keys are only ever hashed with one id; external
		// material may have been hashed with any id.
		for _, cd := range cands {
			got, err := c.st.GetByHMAC(ctx, cd.HMAC)
			if err == nil && got.HMACKeyID != cd.KeyID {
				continue
			}
			if err == nil {
				c.Put(got)
				k, found = got, true
				break
			}
			if !errors.Is(err, store.ErrNotFound) {
				return store.APIKey{}, ErrUnsynced
			}
		}
		if !found {
			c.mu.Lock()
			c.misses[string(cands[0].HMAC)] = now
			if len(c.misses) > 100000 {
				c.misses = map[string]time.Time{}
			}
			c.mu.Unlock()
			return store.APIKey{}, ErrUnknownKey
		}
	}
	if err := keymaterial.Validate(k, remote, now); err != nil {
		if !k.Usable(now) {
			return store.APIKey{}, ErrRevokedKey
		}
		return store.APIKey{}, ErrSourceDenied
	}

	return k, nil
}

// Len is the number of cached keys.
func (c *Cache) Len() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return len(c.byHMAC)
}
