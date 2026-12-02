package agents

import (
	"context"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// KubernetesExchange reads rotating credentials for each exchange. The gateway
// ConfigMap names this platform Secret; tenant policy cannot choose an STS.
type KubernetesExchange struct {
	Reader                           client.Reader
	Namespace, Secret, URL, ClientID string
}

func (x KubernetesExchange) Exchange(ctx context.Context, subject, audience, scope string) (string, error) {
	var s corev1.Secret
	if x.Reader == nil || x.Reader.Get(ctx, types.NamespacedName{Namespace: x.Namespace, Name: x.Secret}, &s) != nil {
		return "", ErrUnavailable
	}
	return (TokenExchange{URL: x.URL, ClientID: x.ClientID, ClientSecret: string(s.Data["client-secret"]), ActorToken: string(s.Data["actor-token"])}).Exchange(ctx, subject, audience, scope)
}

// ValidateEndpoints rejects insecure platform services before enabling routes.
func ValidateEndpoints(exchange, audit, guard string) error {
	for _, endpoint := range []string{exchange, audit, guard} {
		if secureURL(endpoint) != nil {
			return ErrDenied
		}
	}
	return nil
}
