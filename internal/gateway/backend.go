package gateway

import (
	"context"
	"fmt"
	"net/http"

	"github.com/tym83/cozyai/internal/gateway/routing"
	"github.com/tym83/cozyai/internal/inferenceproxy"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// authorizeBackend never reads workload kubeconfigs. Only controller-created
// endpoint proxy tokens in the platform namespace are available to the gateway.
func (s *Server) authorizeBackend(ctx context.Context, t routing.Target, req *http.Request) error {
	if t.External || t.Endpoint.Status.Workload.Cluster == "" || t.Endpoint.Status.Workload.Cluster == "management" {
		return nil
	}
	if req.URL.Scheme != "https" || s.Router == nil || s.Activator == nil || t.Endpoint.UID == "" {
		return fmt.Errorf("invalid remote backend")
	}
	var secret corev1.Secret
	if err := s.Router.Client.Get(ctx, client.ObjectKey{Namespace: s.Activator.Namespace, Name: inferenceproxy.SecretName(string(t.Endpoint.UID))}, &secret); err != nil {
		return err
	}
	if len(secret.Data["token"]) < 32 {
		return fmt.Errorf("invalid backend token")
	}
	req.Header.Set("Authorization", "Bearer "+string(secret.Data["token"]))
	return nil
}
