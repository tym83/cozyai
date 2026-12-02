package gateway

import (
	"context"
	"net/http"
	"strings"
	"testing"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/gateway/routing"
	"github.com/tym83/cozyai/internal/inferenceproxy"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestBackendTokenIsPlatformScopedAndRequiresTLS(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: inferenceproxy.SecretName("uid"), Namespace: "cozy-ai"}, Data: map[string][]byte{"token": []byte(strings.Repeat("a", 64))}}
	s := &Server{Router: &routing.Router{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(secret).Build()}, Activator: &routing.Activator{Namespace: "cozy-ai"}}
	target := routing.Target{Endpoint: api.InferenceEndpoint{ObjectMeta: metav1.ObjectMeta{UID: "uid", Namespace: "tenant"}, Status: api.InferenceEndpointStatus{Workload: api.WorkloadRef{Cluster: "tenant/compute"}}}}
	req, _ := http.NewRequest("POST", "https://backend.example/v1/completions", nil)
	if err := s.authorizeBackend(context.Background(), target, req); err != nil {
		t.Fatal(err)
	}
	if req.Header.Get("Authorization") != "Bearer "+string(secret.Data["token"]) {
		t.Fatal("missing token")
	}
	req.URL.Scheme = "http"
	if s.authorizeBackend(context.Background(), target, req) == nil {
		t.Fatal("token sent over HTTP")
	}
	req.URL.Scheme = "https"
	target.Endpoint.UID = "other"
	if s.authorizeBackend(context.Background(), target, req) == nil {
		t.Fatal("token from another endpoint used")
	}
}
