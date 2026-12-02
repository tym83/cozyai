package keymaterial

import (
	"context"
	"errors"
	"github.com/tym83/cozyai/internal/store"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"time"
)

var ErrUnauthorized = errors.New("invalid API key")

// Validate applies identical expiry, revocation and source-network checks to all APIs.
func Validate(k store.APIKey, addr netip.Addr, now time.Time) error {
	if !k.Usable(now) {
		return ErrUnauthorized
	}
	if len(k.AllowedCIDRs) == 0 {
		return nil
	}
	for _, p := range k.AllowedCIDRs {
		if addr.IsValid() && p.Contains(addr.Unmap()) {
			return nil
		}
	}
	return ErrUnauthorized
}

// Verify accepts generated and externally provisioned material under every pepper.
func Verify(ctx context.Context, st store.APIKeys, ring *Keyring, token string, addr netip.Addr) (store.APIKey, error) {
	if token == "" {
		return store.APIKey{}, ErrUnauthorized
	}
	for _, candidate := range ring.Candidates(token) {
		k, err := st.GetByHMAC(ctx, candidate.HMAC)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return store.APIKey{}, err
		}
		if k.HMACKeyID != candidate.KeyID {
			return store.APIKey{}, ErrUnauthorized
		}
		return k, Validate(k, addr, time.Now())
	}
	return store.APIKey{}, ErrUnauthorized
}
func Allowed(k store.APIKey, name string) bool {
	return len(k.AllowedModels) == 0 || slices.Contains(k.AllowedModels, name) || slices.Contains(k.AllowedModels, "*")
}
func Visible(k store.APIKey, tenant string) bool { return k.Tenant == tenant }

// ClientAddress walks trusted forwarding hops from the direct peer inward.
func ClientAddress(r *http.Request, proxies []netip.Prefix) netip.Addr {
	peer, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return netip.Addr{}
	}
	current := peer.Addr().Unmap()
	trusted := func(ip netip.Addr) bool {
		for _, p := range proxies {
			if p.Contains(ip) {
				return true
			}
		}
		return false
	}
	if !trusted(current) {
		return current
	}
	chain := strings.Split(r.Header.Get("X-Forwarded-For"), ",")
	for i := len(chain) - 1; i >= 0; i-- {
		ip, err := netip.ParseAddr(strings.TrimSpace(chain[i]))
		if err != nil {
			return peer.Addr().Unmap()
		}
		current = ip.Unmap()
		if !trusted(current) {
			return current
		}
	}
	return current
}
