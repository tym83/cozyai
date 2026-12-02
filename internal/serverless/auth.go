package serverless

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"net/http"
	"net/netip"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/tym83/cozyai/internal/keymaterial"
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

// PGAuthenticator uses the common verifier and fails closed on database errors.
type PGAuthenticator struct {
	Pool    *pgxpool.Pool
	Secrets map[string][]byte
	Ring    *keymaterial.Keyring
}

func (a PGAuthenticator) Authenticate(ctx context.Context, token string, addr netip.Addr) (store.APIKey, error) {
	ring := a.Ring
	if ring == nil {
		current := ""
		for id := range a.Secrets {
			current = id
			break
		}
		var err error
		ring, err = keymaterial.NewKeyring(current, a.Secrets)
		if err != nil {
			return store.APIKey{}, ErrUnauthorized
		}
	}
	k, err := keymaterial.Verify(ctx, store.NewPGAPIKeys(a.Pool), ring, token, addr)
	if err != nil {
		return store.APIKey{}, ErrUnauthorized
	}
	return k, nil
}

func bearer(r *http.Request) string {
	return strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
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
