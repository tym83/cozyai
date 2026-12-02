package meter

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"slices"
	"strings"

	auth "k8s.io/api/authentication/v1"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type Principal struct {
	Cluster, Tenant   string
	Billing, Internal bool
}
type Authenticator interface {
	Authenticate(*http.Request) (Principal, error)
}

// KubeAuth validates caller tokens using TokenReview and registered cluster
// HMACs from provider-owned Secrets. No token material is stored in Postgres.
type KubeAuth struct {
	Client        client.Client
	Kubernetes    kubernetes.Interface
	Namespace     string
	HMACKey       []byte
	BillingGroup  string
	InternalUsers []string
}

func (a *KubeAuth) Authenticate(r *http.Request) (Principal, error) {
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if token == "" || token == r.Header.Get("Authorization") {
		return Principal{}, fmt.Errorf("missing bearer token")
	}
	ctx := r.Context()
	if r.URL.Path == "/internal/meter/v1/intervals" {
		if len(a.HMACKey) < 32 {
			return Principal{}, fmt.Errorf("meter HMAC key unavailable")
		}
		var secrets core.SecretList
		if err := a.Client.List(ctx, &secrets, client.InNamespace(a.Namespace), client.MatchingLabels{"ai.aenix.io/meter-credential": "true"}); err != nil {
			return Principal{}, err
		}
		mac := hmac.New(sha256.New, a.HMACKey)
		mac.Write([]byte(token))
		digest := mac.Sum(nil)
		for _, s := range secrets.Items {
			registered, err := hex.DecodeString(string(s.Data["tokenHMAC"]))
			if err == nil && hmac.Equal(digest, registered) && len(s.Data["cluster"]) > 0 && len(s.Data["tenant"]) > 0 {
				return Principal{Cluster: string(s.Data["cluster"]), Tenant: string(s.Data["tenant"])}, nil
			}
		}
		return Principal{}, fmt.Errorf("invalid agent token")
	}
	return a.review(ctx, token)
}
func (a *KubeAuth) review(ctx context.Context, token string) (Principal, error) {
	result, err := a.Kubernetes.AuthenticationV1().TokenReviews().Create(ctx, &auth.TokenReview{Spec: auth.TokenReviewSpec{Token: token}}, metav1.CreateOptions{})
	if err != nil {
		return Principal{}, err
	}
	if !result.Status.Authenticated {
		return Principal{}, fmt.Errorf("invalid caller token")
	}
	p := Principal{Internal: slices.Contains(a.InternalUsers, result.Status.User.Username), Billing: a.BillingGroup != "" && slices.Contains(result.Status.User.Groups, a.BillingGroup)}
	if !p.Internal && !p.Billing {
		return p, fmt.Errorf("caller is not authorized")
	}
	return p, nil
}
