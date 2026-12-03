package sandboxapi

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"net/http"
	"net/netip"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
)

var ErrUnauthorized = errors.New("invalid API key")

type Authenticator interface {
	Tenant(context.Context, string, string) (string, error)
}

// KeyAuth checks the shared API key projection on every request. It deliberately
// has no cache: revocations take effect on every API replica immediately.
type KeyAuth struct {
	DB       *pgxpool.Pool
	HMACKeys map[string][]byte
}

func (a *KeyAuth) Tenant(ctx context.Context, token, remote string) (string, error) {
	if !strings.HasPrefix(token, "sk-cozy-") {
		return "", ErrUnauthorized
	}
	ip, err := netip.ParseAddrPort(remote)
	if err != nil {
		return "", ErrUnauthorized
	}
	for id, key := range a.HMACKeys {
		h := hmac.New(sha256.New, key)
		h.Write([]byte(token))
		var tenant string
		err := a.DB.QueryRow(ctx, `SELECT tenant FROM api_keys WHERE hmac=$1 AND hmac_key_id=$2 AND revoked_at IS NULL AND (expires_at IS NULL OR expires_at>now()) AND (cardinality(allowed_cidrs)=0 OR EXISTS (SELECT 1 FROM unnest(allowed_cidrs) c WHERE $3::inet <<= c))`, h.Sum(nil), id, ip.Addr().String()).Scan(&tenant)
		if err == nil {
			return tenant, nil
		}
	}
	return "", ErrUnauthorized
}
func bearer(r *http.Request) string {
	v := r.Header.Get("Authorization")
	if !strings.HasPrefix(v, "Bearer ") {
		return ""
	}
	return strings.TrimPrefix(v, "Bearer ")
}
