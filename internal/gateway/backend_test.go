package gateway

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/gateway/routing"
	"github.com/tym83/cozyai/internal/inferenceproxy"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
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

func TestTritonPredictRequest(t *testing.T) {
	target := routing.Target{Model: "score", URL: "https://backend.example", Endpoint: api.InferenceEndpoint{Spec: api.InferenceEndpointSpec{Backend: api.BackendTriton}}}
	req, err := upstreamRequest(context.Background(), target, "/v1/predict", "application/json", []byte(`{"model":"score","inputs":[{"name":"input__0","shape":[1,1],"datatype":"FP32","data":[1]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if req.URL.Path != "/v2/models/score/infer" {
		t.Fatal(req.URL.Path)
	}
	data, _ := io.ReadAll(req.Body)
	if strings.Contains(string(data), `"model"`) {
		t.Fatal("gateway selector leaked into Triton payload")
	}
	target.Model = "../escape"
	if _, err := upstreamRequest(context.Background(), target, "/v1/predict", "application/json", []byte(`{}`)); err == nil {
		t.Fatal("unsafe Triton name accepted")
	}
}

func TestTritonPredictThroughGateway(t *testing.T) {
	s, key, rec := setup(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v2/models/model/infer" {
			t.Errorf("unexpected route %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"model_name":"model","outputs":[{"name":"output__0","datatype":"FP32","shape":[1,1],"data":[0.5]}]}`)
	}))
	var e api.InferenceEndpoint
	object := client.ObjectKey{Namespace: "tenant-a", Name: "ep"}
	if err := s.Router.Client.Get(context.Background(), object, &e); err != nil {
		t.Fatal(err)
	}
	e.Spec.Backend = api.BackendTriton
	if err := s.Router.Client.Update(context.Background(), &e); err != nil {
		t.Fatal(err)
	}
	response := request(s, key, "/v1/predict", `{"model":"model","inputs":[{"name":"input__0","shape":[1,1],"datatype":"FP32","data":[1]}]}`)
	if response.Code != 200 {
		t.Fatalf("%d: %s", response.Code, response.Body.String())
	}
	if len(rec.events) != 1 {
		t.Fatalf("usage records %d", len(rec.events))
	}
	event := rec.events[0]
	if event.Estimated || event.InputTokens != 0 || event.OutputTokens != 0 {
		t.Fatalf("tensor request charged tokens: %+v", event)
	}
}
