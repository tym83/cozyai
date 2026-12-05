package mrm

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	admission "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	rbac "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	api "github.com/tym83/cozyai/api/v1alpha1"
)

// The real API server evaluates the exact Helm-rendered admission policy.
func TestRiskAdmissionEnvtest(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("real admission runs in CI")
	}
	rendered, err := exec.CommandContext(t.Context(), "helm", "template", "mrm", "../../charts/cozyai-platform", "--namespace", "cozy-ai").Output()
	if err != nil {
		t.Fatal(err)
	}
	env := &envtest.Environment{CRDDirectoryPaths: []string{"../../config/crd"}, ErrorIfCRDPathMissing: true}
	cfg, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Error(err)
		}
	})
	scheme := runtime.NewScheme()
	_ = api.AddToScheme(scheme)
	_ = admission.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	_ = rbac.AddToScheme(scheme)
	admin, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	decoder := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(rendered), 4096)
	for {
		var obj unstructured.Unstructured
		err := decoder.Decode(&obj)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if obj.GetKind() == "ValidatingAdmissionPolicy" || obj.GetKind() == "ValidatingAdmissionPolicyBinding" {
			if err := admin.Create(t.Context(), &obj); err != nil {
				t.Fatal(err)
			}
		}
	}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "mrm-test"}}
	if err := admin.Create(t.Context(), ns); err != nil {
		t.Fatal(err)
	}
	role := &rbac.Role{ObjectMeta: metav1.ObjectMeta{Name: "writer", Namespace: ns.Name}, Rules: []rbac.PolicyRule{{APIGroups: []string{api.GroupVersion.Group}, Resources: []string{"aisystems"}, Verbs: []string{"get", "create", "update", "patch"}}}}
	if err := admin.Create(t.Context(), role); err != nil {
		t.Fatal(err)
	}
	binding := &rbac.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "writer", Namespace: ns.Name}, RoleRef: rbac.RoleRef{APIGroup: rbac.GroupName, Kind: "Role", Name: role.Name}, Subjects: []rbac.Subject{{Kind: "User", Name: "dev"}, {Kind: "User", Name: "risk"}}}
	if err := admin.Create(t.Context(), binding); err != nil {
		t.Fatal(err)
	}
	devUser, err := env.AddUser(envtest.User{Name: "dev", Groups: []string{"developers"}}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	riskUser, err := env.AddUser(envtest.User{Name: "risk", Groups: []string{"cozyai-model-risk"}}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	dev, err := client.New(devUser.Config(), client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	risk, err := client.New(riskUser.Config(), client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	s := &api.AISystem{ObjectMeta: metav1.ObjectMeta{Name: "credit", Namespace: ns.Name}, Spec: api.AISystemSpec{Purpose: "credit", Owner: "bank", Role: "deployer", RiskClass: "high"}}
	if err := dev.Create(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	s.Spec.ModelRisk = &api.ModelRisk{Tier: 1, Developer: "dev", Validator: "risk", ValidationStatus: "Approved", ReportReference: "https://evidence.example/report", Digest: "sha256:" + strings.Repeat("a", 64), ValidUntil: &metav1.Time{Time: time.Now().Add(time.Hour)}}
	// Admission binding propagation is asynchronous. Wait until it rejects a probe.
	deadline := time.Now().Add(15 * time.Second)
	for {
		probe := s.DeepCopy()
		probe.Name = "probe"
		probe.ResourceVersion = ""
		probe.UID = ""
		err := dev.Create(t.Context(), probe)
		if apierrors.IsForbidden(err) {
			break
		}
		if err != nil && !apierrors.IsAlreadyExists(err) {
			t.Fatal(err)
		}
		if time.Now().After(deadline) {
			t.Fatal("risk admission did not become effective")
		}
		// Cleanup uses the administrator, not the writer's restricted RBAC.
		if err == nil {
			if err := admin.Delete(t.Context(), probe); err != nil {
				t.Fatal(err)
			}
		}
		select {
		case <-time.After(100 * time.Millisecond):
		case <-t.Context().Done():
			t.Fatal(t.Context().Err())
		}
	}
	if err := risk.Update(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	for _, edit := range []func(*api.AISystem){func(s *api.AISystem) { s.Spec.ModelRisk.Tier = 3 }, func(s *api.AISystem) { s.Spec.ModelRisk = nil }, func(s *api.AISystem) { s.Spec.ModelRisk.Validator = "other" }} {
		current := &api.AISystem{}
		if err := dev.Get(t.Context(), client.ObjectKeyFromObject(s), current); err != nil {
			t.Fatal(err)
		}
		edit(current)
		if err := dev.Update(t.Context(), current); !apierrors.IsForbidden(err) {
			t.Fatalf("risk mutation should be forbidden: %v", err)
		}
	}
	current := &api.AISystem{}
	if err := dev.Get(t.Context(), client.ObjectKeyFromObject(s), current); err != nil {
		t.Fatal(err)
	}
	current.Spec.Purpose = "updated inventory purpose"
	if err := dev.Update(t.Context(), current); err != nil {
		t.Fatalf("ordinary inventory edit blocked: %v", err)
	}
}
