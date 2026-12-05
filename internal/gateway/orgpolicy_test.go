package gateway

import (
	"net/http"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	ai "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/orgpolicy"
)

func TestOrganizationPolicyHTTPHotReload(t *testing.T) {
	calls := 0
	s, key, _ := setup(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		_, _ = w.Write([]byte(`{"choices":[],"usage":{"prompt_tokens":1,"completion_tokens":1}}`))
	}))
	cl := s.Router.Client
	p := &ai.AIOrganizationPolicy{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "tenant-a"}, Spec: ai.AIOrganizationPolicySpec{AllowedModels: ai.OrganizationModels{Names: []string{"m"}}, ModelRequirements: ai.OrganizationModelRequirements{MaxRiskClass: "limited"}, ContentLogging: "off"}}
	m := &ai.Model{ObjectMeta: metav1.ObjectMeta{Name: "m", Namespace: "tenant-a", Generation: 1, Labels: map[string]string{orgpolicy.RiskLabel: "minimal"}}, Status: ai.ModelStatus{Phase: ai.ModelReady, ObservedGeneration: 1, Digest: "sha256:one"}}
	if err := cl.Create(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	if err := cl.Create(t.Context(), m); err != nil {
		t.Fatal(err)
	}
	var ep ai.InferenceEndpoint
	_ = cl.Get(t.Context(), client.ObjectKey{Namespace: "tenant-a", Name: "ep"}, &ep)
	ep.Spec.Revisions[0].Model.Name = "m"
	_ = cl.Update(t.Context(), &ep)
	e := &orgpolicy.Evaluator{Reader: cl}
	s.Router.Admission = e.Check
	if w := request(s, key, "/v1/chat/completions", `{"model":"model"}`); w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	p.Spec.AllowedModels.Names = nil
	_ = cl.Update(t.Context(), p)
	if w := request(s, key, "/v1/chat/completions", `{"model":"model"}`); w.Code != 403 || !strings.Contains(w.Body.String(), "organization_model_not_allowed") {
		t.Fatal(w.Code, w.Body.String())
	}
	if calls != 1 {
		t.Fatalf("denied request reached upstream: %d", calls)
	}
}
