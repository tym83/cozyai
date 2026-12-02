package inference

import (
	"context"
	"fmt"
	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/controller/core"
	"github.com/tym83/cozyai/internal/workload"
	appsv1 "k8s.io/api/apps/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"strings"
	"testing"
	"time"
)

func TestActivationAndRevocation(t *testing.T) {
	ctx := context.Background()
	s := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(s)
	_ = api.AddToScheme(s)
	s.AddKnownTypeWithName(schema.GroupVersionKind{Group: "monitoring.coreos.com", Version: "v1", Kind: "ServiceMonitorList"}, &unstructured.UnstructuredList{})
	digest := "sha256:" + strings.Repeat("a", 64)
	pin := "image@" + digest
	m := &api.Model{ObjectMeta: metav1.ObjectMeta{Name: "m", Namespace: "tenant"}, Spec: api.ModelSpec{Format: "safetensors"}, Status: api.ModelStatus{Phase: api.ModelReady, Digest: digest, Scan: &api.ModelScan{Result: "Passed"}}}
	a := &api.ModelApproval{ObjectMeta: metav1.ObjectMeta{Name: "approval", Namespace: "tenant"}, Spec: api.ModelApprovalSpec{Model: api.ModelReference{Name: "m"}, Digest: digest}}
	e := &api.InferenceEndpoint{ObjectMeta: metav1.ObjectMeta{Name: "e", Namespace: "tenant", UID: "uid"}, Spec: api.InferenceEndpointSpec{CPU: &api.CPURequest{}, Revisions: []api.EndpointRevision{{Name: "r", Model: api.ModelReference{Name: "m"}, Weight: 100}}, Scaling: api.Scaling{MaxReplicas: 1}}}
	mgmt := fake.NewClientBuilder().WithScheme(s).WithObjects(m, a, e).WithStatusSubresource(e).Build()
	// The fake SSA converter cannot merge NetworkPolicy's schema. Preserve
	// real SSA for Deployments/Services and emulate only NetworkPolicy persistence.
	remoteUnavailable := false
	remote := fake.NewClientBuilder().WithScheme(s).WithInterceptorFuncs(interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
		if remoteUnavailable {
			return fmt.Errorf("remote API unavailable")
		}
		return c.List(ctx, list, opts...)
	}, Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
		if obj.GetObjectKind().GroupVersionKind().Kind != "NetworkPolicy" {
			return c.Patch(ctx, obj, p, opts...)
		}
		err := c.Create(ctx, obj)
		if apierrors.IsAlreadyExists(err) {
			return nil
		}
		return err
	}}).Build()
	resolver := workload.NewFake()
	resolver.Add("tenant", workload.KindComputePlane, remote)
	r := &Reconciler{Client: mgmt, Options: core.Options{Domain: "example.test", WorkloadIngressClass: "nginx", WorkloadIngressIssuer: "issuer", WorkloadIngressNamespace: "ingress-nginx", ModelBucketCIDRs: []string{"192.0.2.1/32"}, ModelBucketPort: 443, Resolver: resolver, ControllerNamespace: "cozy-ai", ProviderNamespace: "provider", Admitter: core.AllowAll{}, Images: core.Images{BackendProxy: pin, Downloader: pin, VLLMCPU: pin}}}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(e)}
	run := func() {
		t.Helper()
		if _, err := r.Reconcile(ctx, req); err != nil {
			t.Fatal(err)
		}
	}
	run()
	if err := mgmt.Get(ctx, req.NamespacedName, e); err != nil {
		t.Fatal(err)
	}
	if e.Status.State != api.EndpointIdle {
		t.Fatalf("want Idle: %+v", e.Status)
	}
	lease := &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Name: LeaseName("tenant", "e"), Namespace: "cozy-ai", Labels: map[string]string{api.LabelActivation: "true"}, Annotations: map[string]string{api.AnnotationEndpoint: "tenant/e"}}, Spec: coordinationv1.LeaseSpec{RenewTime: &metav1.MicroTime{Time: time.Now()}, LeaseDurationSeconds: core.Ptr[int32](30)}}
	if err := mgmt.Create(ctx, lease); err != nil {
		t.Fatal(err)
	}
	run()
	if err := mgmt.Get(ctx, req.NamespacedName, e); err != nil {
		t.Fatal(err)
	}
	if e.Status.State != api.EndpointActivating {
		t.Fatalf("want Activating: %+v", e.Status)
	}
	var d appsv1.Deployment
	key := client.ObjectKey{Namespace: "tenant", Name: RevisionName(e, "r")}
	if err := remote.Get(ctx, key, &d); err != nil {
		t.Fatal(err)
	}
	if *d.Spec.Replicas != 1 {
		t.Fatal("not activated")
	}
	e.Spec.Suspended = true
	if err := mgmt.Update(ctx, e); err != nil {
		t.Fatal(err)
	}
	r.Idle = unavailableIdle{}
	run()
	if err := remote.Get(ctx, key, &d); err != nil {
		t.Fatal(err)
	}
	if *d.Spec.Replicas != 0 {
		t.Fatal("Valkey failure prevented suspension")
	}
	r.Idle = nil
	if err := mgmt.Get(ctx, req.NamespacedName, e); err != nil {
		t.Fatal(err)
	}
	e.Spec.Suspended = false
	if err := mgmt.Update(ctx, e); err != nil {
		t.Fatal(err)
	}
	run()
	if err := mgmt.Delete(ctx, a); err != nil {
		t.Fatal(err)
	}
	remoteUnavailable = true
	if _, err := r.Reconcile(ctx, req); err == nil {
		t.Fatal("expected remote API error")
	}
	if err := mgmt.Get(ctx, req.NamespacedName, e); err != nil {
		t.Fatal(err)
	}
	if e.Status.State != api.EndpointFailed || e.Status.Reason != api.ReasonUnapproved {
		t.Fatal("revoked routing survived remote API outage")
	}
	remoteUnavailable = false
	run()
	if err := remote.Get(ctx, key, &d); err != nil {
		t.Fatal(err)
	}
	if *d.Spec.Replicas != 0 {
		t.Fatal("revoked model still running")
	}
	if err := mgmt.Get(ctx, req.NamespacedName, e); err != nil {
		t.Fatal(err)
	}
	if e.Status.Reason != api.ReasonUnapproved {
		t.Fatalf("wrong failure: %+v", e.Status)
	}
}

type unavailableIdle struct{}

func (unavailableIdle) ShouldStop(context.Context, string, time.Duration, time.Duration, bool) (bool, error) {
	return false, fmt.Errorf("Valkey unavailable")
}
