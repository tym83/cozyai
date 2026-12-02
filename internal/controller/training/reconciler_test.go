package training

import (
	"context"
	"strings"
	"testing"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/controller/core"
	"github.com/tym83/cozyai/internal/workload"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

type admit struct {
	allowed bool
	count   int32
}

func (a *admit) Admit(_ context.Context, r core.AdmissionRequest) (core.AdmissionResponse, error) {
	a.count = r.GPUCount
	return core.AdmissionResponse{Allowed: a.allowed, Reason: "Blocked"}, nil
}
func fixture() *api.AITrainingJob {
	return &api.AITrainingJob{ObjectMeta: metav1.ObjectMeta{Name: "train", Namespace: "tenant-a", UID: "12345", Generation: 1}, Spec: api.AITrainingJobSpec{Task: api.TrainingTask{Image: "runtime@sha256:" + strings.Repeat("a", 64), ConfigMap: "train", Method: "lora", Nodes: 2, GPU: api.GPURequest{Class: "h100", Count: 2}, Checkpoint: api.TrainingCheckpoint{Endpoint: "https://s3.example", Bucket: "checkpoints", Secret: "s3", SaveSteps: 10}}}}
}
func setup(t *testing.T) (*Reconciler, client.Client, *admit, *api.AITrainingJob) {
	t.Helper()
	s := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(s)
	_ = api.AddToScheme(s)
	j := fixture()
	gc := &api.GPUClass{ObjectMeta: metav1.ObjectMeta{Name: "h100"}, Spec: api.GPUClassSpec{Source: api.GPUClassSource{DevicePlugin: &api.DevicePluginSource{ResourceName: "nvidia.com/gpu"}}}}
	mgmt := fake.NewClientBuilder().WithScheme(s).WithStatusSubresource(j).WithObjects(j, gc).Build()
	remote := fake.NewClientBuilder().WithScheme(s).WithInterceptorFuncs(interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
		// controller-runtime fake cannot SSA-merge the NetworkPolicy schema.
		if obj.GetObjectKind().GroupVersionKind().Kind != "NetworkPolicy" {
			return c.Patch(ctx, obj, p, opts...)
		}
		err := c.Create(ctx, obj)
		if apierrors.IsAlreadyExists(err) {
			return nil
		}
		return err
	}}).WithObjects(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "train", Namespace: j.Namespace}, Immutable: core.Ptr(true), Data: map[string]string{"train.yaml": "stage: sft"}}, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "s3", Namespace: j.Namespace}, Data: map[string][]byte{"AWS_ACCESS_KEY_ID": []byte("id"), "AWS_SECRET_ACCESS_KEY": []byte("secret")}}).Build()
	resolver := workload.NewFake()
	resolver.Add(j.Namespace, workload.KindComputePlane, remote)
	a := &admit{allowed: true}
	return &Reconciler{Client: mgmt, Options: core.Options{Resolver: resolver, Admitter: a, ModelBucketCIDRs: []string{"10.0.0.1/32"}}}, remote, a, j
}
func reconcile(t *testing.T, r *Reconciler, j *api.AITrainingJob) {
	t.Helper()
	if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(j)}); err != nil {
		t.Fatal(err)
	}
}
func TestQueueOwnershipAndSuspension(t *testing.T) {
	r, remote, a, j := setup(t)
	reconcile(t, r, j)
	tj := core.Object(trainGVK, j.Namespace, Name(j))
	if err := remote.Get(t.Context(), client.ObjectKeyFromObject(tj), tj); err != nil {
		t.Fatal(err)
	}
	if a.count != 4 {
		t.Fatal("admission must account for all nodes")
	}
	suspended, _, _ := unstructured.NestedBool(tj.Object, "spec", "suspend")
	if !suspended {
		t.Fatal("created outside Kueue")
	}
	// Simulate admission, then preemption. Reconciles must not fight Kueue.
	for _, v := range []bool{false, true, false} {
		_ = unstructured.SetNestedField(tj.Object, v, "spec", "suspend")
		if err := remote.Update(t.Context(), tj); err != nil {
			t.Fatal(err)
		}
		reconcile(t, r, j)
		if err := remote.Get(t.Context(), client.ObjectKeyFromObject(tj), tj); err != nil {
			t.Fatal(err)
		}
		got, _, _ := unstructured.NestedBool(tj.Object, "spec", "suspend")
		if got != v {
			t.Fatal("controller overwrote Kueue admission")
		}
	}
	if err := r.Get(t.Context(), client.ObjectKeyFromObject(j), j); err != nil {
		t.Fatal(err)
	}
	j.Annotations = map[string]string{api.AnnotationUsageSuspended: "Suspended"}
	if err := r.Update(t.Context(), j); err != nil {
		t.Fatal(err)
	}
	reconcile(t, r, j)
	reconcile(t, r, j)
	if err := r.Get(t.Context(), client.ObjectKeyFromObject(j), j); err != nil {
		t.Fatal(err)
	}
	if j.Status.Phase != "Suspended" {
		t.Fatal(j.Status)
	}
	delete(j.Annotations, api.AnnotationUsageSuspended)
	if err := r.Update(t.Context(), j); err != nil {
		t.Fatal(err)
	}
	reconcile(t, r, j)
	if err := remote.Get(t.Context(), client.ObjectKeyFromObject(tj), tj); err != nil {
		t.Fatal("resume did not queue", err)
	}
}
func TestDeniedAndNoCluster(t *testing.T) {
	r, remote, a, j := setup(t)
	a.allowed = false
	reconcile(t, r, j)
	tj := core.Object(trainGVK, j.Namespace, Name(j))
	if err := remote.Get(t.Context(), client.ObjectKeyFromObject(tj), tj); err == nil {
		t.Fatal("denied job created")
	}
	r.Options.Resolver = workload.NewFake()
	reconcile(t, r, j)
	if err := r.Get(t.Context(), client.ObjectKeyFromObject(j), j); err != nil {
		t.Fatal(err)
	}
	if j.Status.Phase != "Pending" {
		t.Fatal(j.Status)
	}
}
func TestFabricAndMetering(t *testing.T) {
	r, _, _, j := setup(t)
	compute, err := core.ResolveCompute(t.Context(), r.Client, &j.Spec.Task.GPU, nil)
	if err != nil {
		t.Fatal(err)
	}
	j.Spec.Task.Fabric = &api.TrainingFabric{NetworkAttachment: "roce", TopologyKey: "topology.example/block", ResourceName: "rdma/rdma_shared_device_a", HCA: "mlx5_0", Interface: "net1", GIDIndex: 3}
	rt, tj, err := Render(j, j.Namespace, compute)
	if err != nil {
		t.Fatal(err)
	}
	jobs, _, _ := unstructured.NestedSlice(rt.Object, "spec", "template", "spec", "replicatedJobs")
	job := jobs[0].(map[string]any)
	pm, _, _ := unstructured.NestedMap(job, "template", "spec", "template")
	var pod corev1.PodTemplateSpec
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(pm, &pod); err != nil {
		t.Fatal(err)
	}
	if pod.Annotations["kueue.x-k8s.io/podset-required-topology"] != "topology.example/block" || tj.GetLabels()[core.LabelKueueQueue] != "cozyai" {
		t.Fatal("topology or queue missing")
	}
	c := pod.Spec.Containers[0]
	q := c.Resources.Limits["rdma/rdma_shared_device_a"]
	if q.Value() != 1 {
		t.Fatal("RDMA resource missing")
	}
	values := map[string]string{}
	for _, e := range c.Env {
		values[e.Name] = e.Value
	}
	if pod.Annotations["k8s.v1.cni.cncf.io/networks"] != `[{"interface":"net1","name":"roce","namespace":"tenant-a"}]` {
		t.Fatal("missing tenant-scoped fabric attachment")
	}
	if values["NCCL_NET"] != "IB" || values["NCCL_IB_DISABLE"] != "0" || values["NCCL_NET_GDR_LEVEL"] != "SYS" || values["COZYAI_CHECKPOINT_PREFIX"] != "tenant-a/12345" {
		t.Fatal(values)
	}
	for _, key := range []string{api.LabelManaged, api.LabelTenant, api.LabelProduct, api.LabelBillable, api.LabelTemplateID, api.LabelTemplateVersion, "ai.aenix.io/gpu-class"} {
		if pod.Labels[key] == "" {
			t.Fatal("missing", key)
		}
	}
	if pod.Spec.HostNetwork || pod.Spec.Containers[0].SecurityContext.Privileged != nil {
		t.Fatal("RDMA must not grant host privileges")
	}
}

func TestDeletionAndPlacement(t *testing.T) {
	r, remote, _, j := setup(t)
	reconcile(t, r, j)
	if err := r.Get(t.Context(), client.ObjectKeyFromObject(j), j); err != nil {
		t.Fatal(err)
	}
	if j.Status.Workload.Cluster == "" {
		t.Fatal("placement not persisted")
	}
	if err := r.Delete(t.Context(), j); err != nil {
		t.Fatal(err)
	}
	reconcile(t, r, j)
	reconcile(t, r, j)
	if err := r.Get(t.Context(), client.ObjectKeyFromObject(j), j); !apierrors.IsNotFound(err) {
		t.Fatalf("finalizer not released: %v", err)
	}
	for _, gvk := range []schema.GroupVersionKind{trainGVK, runtimeGVK} {
		u := core.Object(gvk, j.Namespace, Name(j))
		if err := remote.Get(t.Context(), client.ObjectKeyFromObject(u), u); !apierrors.IsNotFound(err) {
			t.Fatal("remote object retained", err)
		}
	}
}

func TestTerminalDoesNotRestartAfterRemoteDeletion(t *testing.T) {
	r, remote, _, j := setup(t)
	reconcile(t, r, j)
	tj := core.Object(trainGVK, j.Namespace, Name(j))
	if err := remote.Get(t.Context(), client.ObjectKeyFromObject(tj), tj); err != nil {
		t.Fatal(err)
	}
	if err := r.Get(t.Context(), client.ObjectKeyFromObject(j), j); err != nil {
		t.Fatal(err)
	}
	j.Status.Phase = "Complete"
	if err := r.Status().Update(t.Context(), j); err != nil {
		t.Fatal(err)
	}
	if err := remote.Delete(t.Context(), tj); err != nil {
		t.Fatal(err)
	}
	reconcile(t, r, j)
	if err := remote.Get(t.Context(), client.ObjectKeyFromObject(tj), tj); !apierrors.IsNotFound(err) {
		t.Fatal("terminal job restarted", err)
	}
}

func TestNetworkPolicyFailClosed(t *testing.T) {
	j := fixture()
	if _, err := NetworkPolicy(j, j.Namespace, core.Options{}); err == nil {
		t.Fatal("unconfigured egress accepted")
	}
	if _, err := NetworkPolicy(j, j.Namespace, core.Options{ModelBucketCIDRs: []string{"invalid"}}); err == nil {
		t.Fatal("invalid CIDR accepted")
	}
	p, err := NetworkPolicy(j, j.Namespace, core.Options{ModelBucketCIDRs: []string{"192.0.2.1/32"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Spec.Ingress) != 1 || p.Spec.Ingress[0].From[0].PodSelector.MatchLabels["ai.aenix.io/training-uid"] != string(j.UID) || len(p.Spec.Egress) != 3 {
		t.Fatal("unexpected network permissions")
	}
}

func TestCompletedJobCannotRestartThroughSuspendToggle(t *testing.T) {
	r, remote, _, j := setup(t)
	reconcile(t, r, j)
	if err := r.Get(t.Context(), client.ObjectKeyFromObject(j), j); err != nil {
		t.Fatal(err)
	}
	j.Status.Phase = "Complete"
	if err := r.Status().Update(t.Context(), j); err != nil {
		t.Fatal(err)
	}
	j.Spec.Suspended = true
	if err := r.Update(t.Context(), j); err != nil {
		t.Fatal(err)
	}
	reconcile(t, r, j)
	reconcile(t, r, j)
	if err := r.Get(t.Context(), client.ObjectKeyFromObject(j), j); err != nil {
		t.Fatal(err)
	}
	if j.Status.Phase != "Complete" {
		t.Fatalf("lost terminal state: %s", j.Status.Phase)
	}
	j.Spec.Suspended = false
	if err := r.Update(t.Context(), j); err != nil {
		t.Fatal(err)
	}
	reconcile(t, r, j)
	tj := core.Object(trainGVK, j.Namespace, Name(j))
	if err := remote.Get(t.Context(), client.ObjectKeyFromObject(tj), tj); !apierrors.IsNotFound(err) {
		t.Fatal("completed job was recreated", err)
	}
}

func TestNodeResourceSizing(t *testing.T) {
	r, _, _, j := setup(t)
	j.Spec.Task.NodeResources = &api.CPURequest{CPU: resource.MustParse("8"), Memory: resource.MustParse("64Gi")}
	scratch := resource.MustParse("200Gi")
	j.Spec.Task.ScratchSize = &scratch
	compute, err := ResolveCompute(t.Context(), r.Client, j.Spec.Task)
	if err != nil {
		t.Fatal(err)
	}
	if compute.Resources.Requests.Cpu().MilliValue() != 8000 || compute.Resources.Limits.Memory().String() != "64Gi" {
		t.Fatal(compute.Resources)
	}
	if v := compute.Resources.Requests[corev1.ResourceEphemeralStorage]; v.String() != "200Gi" {
		t.Fatal(v)
	}
	j.Spec.Task.NodeResources.CPU = resource.MustParse("0")
	if _, err := ResolveCompute(t.Context(), r.Client, j.Spec.Task); err == nil {
		t.Fatal("zero CPU accepted")
	}
}
