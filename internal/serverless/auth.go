package serverless

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"github.com/jackc/pgx/v5"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/tym83/cozyai/internal/store"
	authenticationv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// Authenticator implements the gateway key-validation boundary. No client
// identity is trusted from an ingress-supplied tenant header.
type Authenticator interface {
	Authenticate(context.Context, string, netip.Addr) (store.APIKey, error)
}
type AuthFunc func(context.Context, string, netip.Addr) (store.APIKey, error)

func (f AuthFunc) Authenticate(c context.Context, k string, a netip.Addr) (store.APIKey, error) {
	return f(c, k, a)
}

var ErrUnauthorized = errors.New("invalid API key")

func Digest(secret []byte, token string) []byte {
	m := hmac.New(sha256.New, secret)
	m.Write([]byte(token))
	return m.Sum(nil)
}

// PGAuthenticator checks the shared gateway key table on every request. This
// deliberately has no stale cache: revocation and database failure fail closed.
type PGAuthenticator struct {
	Pool    *pgxpool.Pool
	Secrets map[string][]byte
}

func (a PGAuthenticator) Authenticate(ctx context.Context, token string, addr netip.Addr) (store.APIKey, error) {
	if !strings.HasPrefix(token, "sk-cozy-") {
		return store.APIKey{}, ErrUnauthorized
	}
	for keyID, secret := range a.Secrets {
		var k store.APIKey
		var cidrs []string
		err := a.Pool.QueryRow(ctx, `SELECT id::text,tenant,allowed_models,allowed_cidrs::text[],expires_at,revoked_at FROM api_keys WHERE hmac=$1 AND hmac_key_id=$2`, Digest(secret, token), keyID).Scan(&k.ID, &k.Tenant, &k.AllowedModels, &cidrs, &k.ExpiresAt, &k.RevokedAt)
		if err != nil {
			if !errors.Is(err, pgx.ErrNoRows) {
				slog.Error("API key lookup failed", "error", err)
			}
			continue
		}
		if !k.Usable(time.Now()) {
			return k, ErrUnauthorized
		}
		if len(cidrs) > 0 {
			allowed := false
			for _, s := range cidrs {
				p, e := netip.ParsePrefix(s)
				if e == nil && p.Contains(addr) {
					allowed = true
				}
			}
			if !allowed {
				return k, ErrUnauthorized
			}
		}
		return k, nil
	}
	return store.APIKey{}, ErrUnauthorized
}

func bearer(r *http.Request) string {
	return strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
}
func remote(r *http.Request) netip.Addr {
	h, _, _ := net.SplitHostPort(r.RemoteAddr)
	a, _ := netip.ParseAddr(h)
	return a.Unmap()
}

// ControllerAuth uses TokenReview and exact ServiceAccount identities. A valid
// token alone is insufficient: tenant service accounts cannot register queues.
func ControllerAuth(k kubernetes.Interface, namespace string) func(*http.Request) bool {
	return func(r *http.Request) bool {
		t := bearer(r)
		if t == "" {
			return false
		}
		v, e := k.AuthenticationV1().TokenReviews().Create(r.Context(), &authenticationv1.TokenReview{Spec: authenticationv1.TokenReviewSpec{Token: t}}, metav1.CreateOptions{})
		return e == nil && v.Status.Authenticated && v.Status.User.Username == "system:serviceaccount:"+namespace+":cozyai-controller"
	}
}
