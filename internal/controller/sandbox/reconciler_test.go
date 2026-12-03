package sandbox

import (
	"context"
	"strings"
	"testing"
	"time"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/controller/core"
	sb "github.com/tym83/cozyai/internal/sandbox"
	"github.com/tym83/cozyai/internal/workload"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/managedfields"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func testScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := api.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"Sandbox", "SandboxClaim", "SandboxTemplate", "SandboxWarmPool"} {
		s.AddKnownTypeWithName(sb.GVK(kind), &unstructured.Unstructured{})
		s.AddKnownTypeWithName(sb.GVK(kind+"List"), &unstructured.UnstructuredList{})
	}
	g := schema.GroupVersionKind{Group: "cilium.io", Version: "v2", Kind: "CiliumNetworkPolicy"}
	s.AddKnownTypeWithName(g, &unstructured.Unstructured{})
	s.AddKnownTypeWithName(g.GroupVersion().WithKind(g.Kind+"List"), &unstructured.UnstructuredList{})
	return s
}
func testPool() *api.SandboxPool {
	return &api.SandboxPool{ObjectMeta: metav1.ObjectMeta{Name: "python", Namespace: "tenant-a", UID: "123", Generation: 1}, Spec: api.SandboxPoolSpec{Image: "python@sha256:abc", WarmPool: api.WarmPool{Size: 20, ReplenishPerMinute: 3}, Resources: api.CPURequest{CPU: resource.MustParse("1"), Memory: resource.MustParse("2Gi")}}}
}
func TestIsolationAndTemplate(t *testing.T) {
	p := testPool()
	tpl := RenderTemplate(p, p.Namespace)
	token, ok, _ := unstructured.NestedBool(tpl.Object, "spec", "podTemplate", "spec", "automountServiceAccountToken")
	if !ok || token {
		t.Fatal("pod credentials enabled")
	}
	mode, _, _ := unstructured.NestedString(tpl.Object, "spec", "networkPolicyManagement")
	if mode != "Unmanaged" {
		t.Fatal("upstream default egress would bypass deny")
	}
	policy := RenderDeny(p, p.Namespace)
	if len(policy.Spec.Egress) != 0 || len(policy.Spec.Ingress) != 0 || len(policy.Spec.PolicyTypes) != 2 {
		t.Fatal("not default deny")
	}
	for _, domain := range []string{"*", "*.local", "kubernetes.default.svc.cluster.local", "ai.example.com", "*.example.com", "169.254.169.254", "https://example.org"} {
		t.Run(domain, func(t *testing.T) {
			p.Spec.Egress.AllowedDomains = []string{domain}
			if _, err := RenderFQDN(p, p.Namespace, "ai.example.com"); err == nil {
				t.Fatal("unsafe domain accepted")
			}
		})
	}
	p.Spec.Egress.AllowedDomains = []string{"pypi.org", "*.pythonhosted.org"}
	cnp, err := RenderFQDN(p, p.Namespace, "ai.example.com")
	if err != nil {
		t.Fatal(err)
	}
	deny, _, _ := unstructured.NestedSlice(cnp.Object, "spec", "egressDeny")
	if len(deny) < 3 {
		t.Fatal("missing explicit deny")
	}
	p.Spec.Runtime = "gvisor"
	tpl = RenderTemplate(p, p.Namespace)
	v, _, _ := unstructured.NestedString(tpl.Object, "spec", "podTemplate", "spec", "runtimeClassName")
	if v != "gvisor" {
		t.Fatal(v)
	}
}
func TestQuotaCapacity(t *testing.T) {
	for _, tc := range []struct {
		name       string
		hard, used corev1.ResourceList
		want       int32
	}{
		{"cpu", corev1.ResourceList{"requests.cpu": resource.MustParse("5")}, corev1.ResourceList{"requests.cpu": resource.MustParse("3500m")}, 1},
		{"memory", corev1.ResourceList{"limits.memory": resource.MustParse("5Gi")}, corev1.ResourceList{"limits.memory": resource.MustParse("3Gi")}, 1},
		{"pods", corev1.ResourceList{"pods": resource.MustParse("3")}, corev1.ResourceList{"pods": resource.MustParse("3")}, 0},
		{"unobserved", corev1.ResourceList{"pods": resource.MustParse("3")}, nil, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := QuotaCapacity([]corev1.ResourceQuota{{Spec: corev1.ResourceQuotaSpec{Hard: tc.hard}, Status: corev1.ResourceQuotaStatus{Used: tc.used}}}, 1000, 2<<30, 20)
			if got != tc.want {
				t.Fatalf("got %d want %d", got, tc.want)
			}
		})
	}
}
func TestReconcileRampSuspensionAndExpiry(t *testing.T) {
	ctx := context.Background()
	s := testScheme(t)
	p := testPool()
	mgmt := fake.NewClientBuilder().WithScheme(s).WithStatusSubresource(p).WithObjects(p).Build()
	applies := 0
	remote := fake.NewClientBuilder().WithScheme(s).WithTypeConverters(managedfields.NewDeducedTypeConverter()).WithInterceptorFuncs(interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
		if patch.Type() == types.ApplyPatchType {
			applies++
			options := &client.PatchOptions{}
			for _, opt := range opts {
				opt.ApplyToPatch(options)
			}
			if options.FieldManager != api.FieldManagerController || options.Force == nil || !*options.Force {
				t.Fatal("incorrect SSA ownership")
			}
		}
		return c.Patch(ctx, obj, patch, opts...)
	}}).Build()
	resolver := workload.NewFake()
	resolver.Add(p.Namespace, workload.KindComputePlane, remote)
	r := &Reconciler{Client: mgmt, Resolver: resolver, Domain: "example.com", Admitter: core.AllowAll{}}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(p)}
	for range 2 {
		if _, err := r.Reconcile(ctx, req); err != nil {
			t.Fatal(err)
		}
	}
	warm := sb.Object("SandboxWarmPool", p.Namespace, sb.Name(p))
	if err := remote.Get(ctx, client.ObjectKeyFromObject(warm), warm); err != nil {
		t.Fatal(err)
	}
	n, _, _ := unstructured.NestedInt64(warm.Object, "spec", "replicas")
	if n != 3 {
		t.Fatalf("ramp bypassed: %d", n)
	}
	if applies < 8 {
		t.Fatal("derived objects were not reapplied")
	}
	claim := sb.Object("SandboxClaim", p.Namespace, "expired")
	claim.SetLabels(map[string]string{sb.PoolUID: string(p.UID)})
	claim.SetAnnotations(map[string]string{sb.ExpiresAt: time.Now().Add(-time.Minute).Format(time.RFC3339), sb.LastActivity: time.Now().Format(time.RFC3339Nano), sb.IdleSeconds: "900"})
	if err := remote.Create(ctx, claim); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatal(err)
	}
	if err := remote.Get(ctx, client.ObjectKeyFromObject(claim), sb.Object("SandboxClaim", p.Namespace, "expired")); err == nil {
		t.Fatal("expired claim survived")
	}
	if err := mgmt.Get(ctx, req.NamespacedName, p); err != nil {
		t.Fatal(err)
	}
	p.Annotations = map[string]string{api.AnnotationUsageSuspended: "Blocked"}
	if err := mgmt.Update(ctx, p); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatal(err)
	}
	if err := mgmt.Get(ctx, req.NamespacedName, p); err != nil {
		t.Fatal(err)
	}
	cond := meta.FindStatusCondition(p.Status.Conditions, api.ConditionSuspended)
	if cond == nil || cond.Reason != api.ReasonUsagePolicy {
		t.Fatal(cond)
	}
	if err := remote.Get(ctx, client.ObjectKeyFromObject(warm), warm); err == nil {
		t.Fatal("warm pool survived suspension")
	}
}
func TestNoManagementFallback(t *testing.T) {
	p := testPool()
	s := testScheme(t)
	mgmt := fake.NewClientBuilder().WithScheme(s).WithStatusSubresource(p).WithObjects(p).Build()
	r := &Reconciler{Client: mgmt, Resolver: workload.NewFake()}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(p)}); err != nil {
		t.Fatal(err)
	}
	var pods corev1.PodList
	if err := mgmt.List(context.Background(), &pods); err != nil || len(pods.Items) > 0 {
		t.Fatal("management workload")
	}
}

func TestLocalDNSAndCleanup(t *testing.T) {
	ctx := context.Background()
	scheme := testScheme(t)
	p := testPool()
	p.Spec.Egress.AllowedDomains = []string{"pypi.org"}
	c := fake.NewClientBuilder().WithScheme(scheme).WithTypeConverters(managedfields.NewDeducedTypeConverter()).WithObjects(&corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: "kube-dns"}, Spec: corev1.ServiceSpec{ClusterIP: "10.96.0.10"}}).Build()
	template := RenderTemplate(p, p.Namespace)
	if err := configureDNS(ctx, c, p, template, ""); err == nil {
		t.Fatal("unpinned DNS image accepted")
	}
	if err := configureDNS(ctx, c, p, template, "registry.example/coredns@sha256:"+strings.Repeat("a", 64)); err != nil {
		t.Fatal(err)
	}
	dns, _, _ := unstructured.NestedStringSlice(template.Object, "spec", "podTemplate", "spec", "dnsConfig", "nameservers")
	if len(dns) != 1 || dns[0] != "127.0.0.1" {
		t.Fatal(dns)
	}
	containers, _, _ := unstructured.NestedSlice(template.Object, "spec", "podTemplate", "spec", "containers")
	if len(containers) != 2 {
		t.Fatal("no private DNS sidecar")
	}
	cpu, mem := sb.Resources(p)
	if cpu != 1100 || mem != (2<<30)+(32<<20) {
		t.Fatal("sidecar missing from quota/admission")
	}
	sandbox := sb.Object("Sandbox", p.Namespace, "warm-without-platform-metadata")
	sandbox.Object["spec"] = template.Object["spec"]
	if err := c.Create(ctx, sandbox); err != nil {
		t.Fatal(err)
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "held", Namespace: p.Namespace, Labels: map[string]string{sb.PoolUID: string(p.UID)}, Finalizers: []string{api.FinalizerMeter}}}
	if err := c.Create(ctx, pod); err != nil {
		t.Fatal(err)
	}
	if err := core.Apply(ctx, c, RenderDeny(p, p.Namespace)); err != nil {
		t.Fatal(err)
	}
	remaining, err := cleanup(ctx, c, p, p.Namespace, true)
	if err != nil || !remaining {
		t.Fatalf("%v %v", remaining, err)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(RenderDeny(p, p.Namespace)), RenderDeny(p, p.Namespace)); err != nil {
		t.Fatal("policy removed before customer pod")
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(pod), pod); err != nil {
		t.Fatal(err)
	}
	pod.Finalizers = nil
	if err := c.Update(ctx, pod); err != nil {
		t.Fatal(err)
	}
	remaining, err = cleanup(ctx, c, p, p.Namespace, true)
	if err != nil || remaining {
		t.Fatalf("%v %v", remaining, err)
	}
}

func TestQuotaReductionShrinksReserve(t *testing.T) {
	// Seven pods consume an old quota: four active and three warm. Reducing
	// the budget to five permits only one warm pod; reducing to three leaves
	// no reserve, without deleting the active workloads.
	for _, tc := range []struct {
		hard string
		want int32
	}{{"5", 1}, {"3", 0}, {"10", 6}} {
		q := corev1.ResourceQuota{Spec: corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{"pods": resource.MustParse(tc.hard)}}, Status: corev1.ResourceQuotaStatus{Used: corev1.ResourceList{"pods": resource.MustParse("7")}}}
		if got := warmCapacity([]corev1.ResourceQuota{q}, 1000, 2<<30, 20, 3); got != tc.want {
			t.Fatalf("hard %s: got %d want %d", tc.hard, got, tc.want)
		}
	}
}
