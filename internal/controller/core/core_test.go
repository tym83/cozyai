package core

import (
	"context"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/usage"
	"github.com/tym83/cozyai/internal/workload"
)

func scheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestApplyOverwritesManualEdits(t *testing.T) {
	ctx := context.Background()
	c := fake.NewClientBuilder().WithScheme(scheme(t)).WithReturnManagedFields().Build()
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "a", Labels: Labels("tenant-x", usage.ProductGPUPod, nil)}, Data: map[string]string{"k": "v"}}
	if err := Apply(ctx, c, cm); err != nil {
		t.Fatal(err)
	}
	var got corev1.ConfigMap
	if err := c.Get(ctx, client.ObjectKeyFromObject(cm), &got); err != nil {
		t.Fatal(err)
	}
	got.Data["k"] = "manual"
	if err := c.Update(ctx, &got); err != nil {
		t.Fatal(err)
	}
	if err := Apply(ctx, c, cm); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(cm), &got); err != nil {
		t.Fatal(err)
	}
	if got.Data["k"] != "v" {
		t.Fatalf("manual edit survived: %v", got.Data)
	}
	if got.Labels[api.LabelManaged] != "true" || got.Labels[api.LabelTenant] != "tenant-x" || got.Labels[api.LabelProduct] != "gpu-pod" {
		t.Fatalf("labels: %v", got.Labels)
	}
	found := false
	for _, mf := range got.ManagedFields {
		if mf.Manager == api.FieldManagerController {
			found = true
		}
	}
	if !found {
		t.Fatalf("field manager %s missing: %+v", api.FieldManagerController, got.ManagedFields)
	}
}

func TestApplyDeploymentAndUnstructured(t *testing.T) {
	ctx := context.Background()
	c := fake.NewClientBuilder().WithScheme(scheme(t)).Build()
	d := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "d"}, Spec: appsv1.DeploymentSpec{Replicas: Ptr[int32](0)}}
	if err := Apply(ctx, c, d); err != nil {
		t.Fatal(err)
	}
	u := Object(schema.GroupVersionKind{Group: "kueue.x-k8s.io", Version: "v1beta1", Kind: "ClusterQueue"}, "", "q")
	_ = unstructured.SetNestedField(u.Object, "x", "spec", "cohort")
	if err := Apply(ctx, c, u); err != nil {
		t.Fatal(err)
	}
}

func TestSuspension(t *testing.T) {
	o := &metav1.ObjectMeta{}
	if s, _ := Suspension(o, false); s {
		t.Fatal("not suspended")
	}
	if s, r := Suspension(o, true); !s || r != api.ReasonUserRequested {
		t.Fatal(r)
	}
	o.Annotations = map[string]string{api.AnnotationUsageSuspended: "Blocked"}
	if s, r := Suspension(o, false); !s || r != api.ReasonUsagePolicy {
		t.Fatal(r)
	}
}

func TestResolverProvider(t *testing.T) {
	mgmt := fake.NewClientBuilder().WithScheme(scheme(t)).Build()
	r := &Resolver{Workload: workload.NewFake(), Management: mgmt, ProviderNamespace: "tenant-aiprov"}
	cl, err := r.Resolve(context.Background(), "tenant-aiprov")
	if err != nil || cl.Client != mgmt {
		t.Fatalf("%v %v", cl, err)
	}
	if _, err := r.Resolve(context.Background(), "tenant-x"); !IsNoCluster(err) {
		t.Fatalf("want no cluster, got %v", err)
	}
}

func TestRenderHost(t *testing.T) {
	h, err := RenderHost("", HostData{Name: "Pod-8888", Tenant: TenantShort("tenant-aicust1"), Domain: "workshop.aenix.io"})
	if err != nil || h != "pod-8888.aicust1.workshop.aenix.io" {
		t.Fatalf("%q %v", h, err)
	}
	if _, err := RenderHost("{{.Nope}}", HostData{}); err == nil {
		t.Fatal("want error for unknown field")
	}
}

func TestResolveCompute(t *testing.T) {
	s := scheme(t)
	_ = api.AddToScheme(s)
	gc := &api.GPUClass{ObjectMeta: metav1.ObjectMeta{Name: "h100"}, Spec: api.GPUClassSpec{Source: api.GPUClassSource{DevicePlugin: &api.DevicePluginSource{ResourceName: "nvidia.com/gpu"}}, Tolerations: []api.GPUClassToleration{{Key: "gpu", Operator: corev1.TolerationOpExists}}}}
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(gc).Build()
	got, err := ResolveCompute(context.Background(), c, &api.GPURequest{Class: "h100", Count: 2}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if q := got.Resources.Limits["nvidia.com/gpu"]; q.Value() != 2 || len(got.Tolerations) != 1 || got.GPUCount != 2 {
		t.Fatalf("%+v", got)
	}
	if _, err := ResolveCompute(context.Background(), c, &api.GPURequest{Class: "a100"}, nil); err == nil {
		t.Fatal("want unknown class")
	}
	cpu, err := ResolveCompute(context.Background(), c, nil, nil)
	if err != nil || cpu.Resources.Requests.Cpu().String() != "2" {
		t.Fatalf("%+v %v", cpu, err)
	}
}

func TestTimeSlicingRejectsMultipleShares(t *testing.T) {
	s := scheme(t)
	_ = api.AddToScheme(s)
	gc := &api.GPUClass{ObjectMeta: metav1.ObjectMeta{Name: "shared"}, Spec: api.GPUClassSpec{Mode: api.GPUModeTimeSlicing, SharingReplicas: Ptr[int32](4), Source: api.GPUClassSource{DevicePlugin: &api.DevicePluginSource{ResourceName: "nvidia.com/gpu.shared"}}}}
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(gc).Build()
	for _, n := range []int32{1, 2} {
		got, err := ResolveCompute(t.Context(), c, &api.GPURequest{Class: "shared", Count: n}, nil)
		if n == 1 && (err != nil || got.ResourceName != "nvidia.com/gpu.shared") {
			t.Fatalf("%+v %v", got, err)
		}
		if n == 2 && err == nil {
			t.Fatal("multiple shares accepted")
		}
	}
}

func TestCPUComputeLimitsSurviveNamespaceDefaults(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(scheme(t)).Build()
	compute, err := ResolveCompute(context.Background(), c, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory} {
		limit, present := compute.Resources.Limits[name]
		request := compute.Resources.Requests[name]
		if !present || limit.Cmp(request) != 0 {
			t.Fatalf("%s must not inherit a lower LimitRange default: limits=%v requests=%v", name, compute.Resources.Limits, compute.Resources.Requests)
		}
	}
}
