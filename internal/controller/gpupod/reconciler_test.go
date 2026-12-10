package gpupod

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"

	corev1 "k8s.io/api/core/v1"
	netv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/managedfields"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/controller/core"
	"github.com/tym83/cozyai/internal/workload"
)

var ctx = context.Background()

const pinnedImage = "example.test/workload@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

type admission struct {
	calls   int
	allowed bool
	request core.AdmissionRequest
}

func (a *admission) Admit(_ context.Context, req core.AdmissionRequest) (core.AdmissionResponse, error) {
	a.calls++
	a.request = req
	return core.AdmissionResponse{Allowed: a.allowed, Reason: "MinStartBalance"}, nil
}

type harness struct {
	r            *Reconciler
	mgmt, remote client.Client
	p            *api.GPUPod
	a            *admission
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := api.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	p := &api.GPUPod{ObjectMeta: metav1.ObjectMeta{Name: "notebook", Namespace: "tenant-a", UID: "12345678", Generation: 1}, Spec: api.GPUPodSpec{Image: pinnedImage, CPU: &api.CPURequest{CPU: resource.MustParse("2"), Memory: resource.MustParse("4Gi")}, Ports: []api.PodPort{{Port: 8888, Protocol: "http"}, {Port: 9000, Protocol: "tcp"}}}}
	mgmt := fake.NewClientBuilder().WithScheme(s).WithStatusSubresource(p, &api.NetworkVolume{}).WithObjects(p).Build()
	remote := fake.NewClientBuilder().WithScheme(s).WithStatusSubresource(&corev1.Pod{}, &corev1.Service{}).WithReturnManagedFields().WithTypeConverters(managedfields.NewDeducedTypeConverter()).Build()
	resolver := workload.NewFake()
	resolver.Add(p.Namespace, workload.KindComputePlane, remote)
	a := &admission{allowed: true}
	return &harness{r: &Reconciler{Client: mgmt, Resolver: resolver, Admitter: a, Config: Config{ProxyDomain: "proxy.example.test", ClusterIssuer: "letsencrypt", IngressClass: "nginx", SSHAddress: "ssh.example.test:2222", TCPDomain: "tcp.example.test", TCPPort: 443}}, mgmt: mgmt, remote: remote, p: p, a: a}
}

func (h *harness) step(t *testing.T) {
	t.Helper()
	if _, err := h.r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(h.p)}); err != nil {
		t.Fatal(err)
	}
	if err := h.mgmt.Get(ctx, client.ObjectKeyFromObject(h.p), h.p); err != nil {
		t.Fatal(err)
	}
}

func (h *harness) update(t *testing.T) {
	t.Helper()
	if err := h.mgmt.Update(ctx, h.p); err != nil {
		t.Fatal(err)
	}
}

func (h *harness) pod(t *testing.T) *corev1.Pod {
	t.Helper()
	var p corev1.Pod
	if err := h.remote.Get(ctx, client.ObjectKey{Namespace: h.p.Namespace, Name: Name(h.p)}, &p); err != nil {
		t.Fatal(err)
	}
	return &p
}

func TestLifecycle(t *testing.T) {
	h := newHarness(t)
	v := &api.NetworkVolume{ObjectMeta: metav1.ObjectMeta{Name: "data", Namespace: h.p.Namespace}, Status: api.NetworkVolumeStatus{ClaimName: "data-pvc", Workload: api.WorkloadRef{Cluster: h.p.Namespace + "/fake", Namespace: h.p.Namespace}}}
	if err := h.mgmt.Create(ctx, v); err != nil {
		t.Fatal(err)
	}
	pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "data-pvc", Namespace: h.p.Namespace}}
	if err := h.remote.Create(ctx, pvc); err != nil {
		t.Fatal(err)
	}
	h.p.Spec.NetworkVolume = &api.VolumeMount{Name: "data", MountPath: "/workspace"}
	h.update(t)
	h.step(t)
	h.step(t)
	p := h.pod(t)
	if p.Spec.Volumes[0].PersistentVolumeClaim.ClaimName != "data-pvc" || *p.Spec.AutomountServiceAccountToken {
		t.Fatal("wrong storage or token")
	}
	if len(p.ManagedFields) == 0 || p.ManagedFields[0].Manager != api.FieldManagerController {
		t.Fatalf("missing SSA ownership: %+v", p.ManagedFields)
	}
	var mgmtPods corev1.PodList
	_ = h.mgmt.List(ctx, &mgmtPods)
	if len(mgmtPods.Items) != 0 {
		t.Fatal("customer pod in management cluster")
	}
	p.Status.Phase = corev1.PodRunning
	p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	if err := h.remote.Status().Update(ctx, p); err != nil {
		t.Fatal(err)
	}
	h.step(t)
	if h.p.Status.Phase != api.GPUPodRunning || h.a.calls != 1 {
		t.Fatalf("status %+v admission %d", h.p.Status, h.a.calls)
	}
	p = h.pod(t)
	p.Finalizers = []string{api.FinalizerMeter}
	if err := h.remote.Update(ctx, p); err != nil {
		t.Fatal(err)
	}
	h.p.Annotations = map[string]string{api.AnnotationUsageSuspended: "Blocked"}
	h.update(t)
	h.step(t)
	if h.p.Status.Phase != api.GPUPodStopping || meta.FindStatusCondition(h.p.Status.Conditions, api.ConditionSuspended).Reason != api.ReasonUsagePolicy {
		t.Fatal(h.p.Status)
	}
	h.step(t)
	if h.p.Status.Phase != api.GPUPodStopping {
		t.Fatal("did not wait for meter")
	}
	p = h.pod(t)
	p.Finalizers = nil
	if err := h.remote.Update(ctx, p); err != nil {
		t.Fatal(err)
	}
	h.step(t)
	if h.p.Status.Phase != api.GPUPodStopped || len(h.p.Status.Endpoints) != 0 {
		t.Fatal(h.p.Status)
	}
	if err := h.remote.Get(ctx, client.ObjectKeyFromObject(pvc), pvc); err != nil {
		t.Fatal("PVC lost", err)
	}
	delete(h.p.Annotations, api.AnnotationUsageSuspended)
	h.update(t)
	h.step(t)
	if h.pod(t).Spec.Volumes[0].PersistentVolumeClaim.ClaimName != "data-pvc" || h.a.calls != 2 {
		t.Fatal("restart changed storage or bypassed admission")
	}
	if err := h.mgmt.Delete(ctx, h.p); err != nil {
		t.Fatal(err)
	}
	if _, err := h.r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(h.p)}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(h.p)}); err != nil {
		t.Fatal(err)
	}
	if err := h.mgmt.Get(ctx, client.ObjectKeyFromObject(h.p), &api.GPUPod{}); err == nil {
		t.Fatal("GPUPod finalizer leaked")
	}
	if err := h.remote.Get(ctx, client.ObjectKeyFromObject(pvc), pvc); err != nil {
		t.Fatal("delete removed NetworkVolume")
	}
}

func TestExposureAndPruning(t *testing.T) {
	h := newHarness(t)
	h.p.Spec.SSHPublicKeys = []string{testPublicKey(t)}
	h.update(t)
	h.step(t)
	h.step(t)
	var ing netv1.Ingress
	if err := h.remote.Get(ctx, client.ObjectKey{Namespace: h.p.Namespace, Name: Name(h.p) + "-8888"}, &ing); err != nil {
		t.Fatal(err)
	}
	if ing.Spec.Rules[0].Host != Name(h.p)+"-8888.proxy.example.test" || ing.Spec.TLS[0].SecretName == "" || ing.Annotations["cert-manager.io/cluster-issuer"] != "letsencrypt" {
		t.Fatal(ing.Spec)
	}
	var svc corev1.Service
	if err := h.remote.Get(ctx, client.ObjectKey{Namespace: h.p.Namespace, Name: Name(h.p) + "-9000"}, &svc); err != nil {
		t.Fatal(err)
	}
	if svc.Spec.Type != corev1.ServiceTypeClusterIP || h.a.request.CPUMillis != 2000 {
		t.Fatal(svc.Spec)
	}
	if h.p.Status.SSH != "ssh://tenant-a%2Fnotebook@ssh.example.test:2222" {
		t.Fatal(h.p.Status.SSH)
	}
	if len(h.pod(t).Spec.Containers) != 1 {
		t.Fatal("unexpected SSH sidecar")
	}
	if h.p.Status.Endpoints[1].URL != "tls://12345678-9000.tcp.example.test:443" {
		t.Fatal(h.p.Status.Endpoints)
	}
	var policy netv1.NetworkPolicy
	if err := h.remote.Get(ctx, client.ObjectKey{Namespace: h.p.Namespace, Name: Name(h.p)}, &policy); err != nil {
		t.Fatal(err)
	}
	if len(policy.Spec.Egress) != 0 || len(policy.Spec.PolicyTypes) != 2 || len(policy.Spec.Ingress[0].Ports) != 2 {
		t.Fatal(policy.Spec)
	}
	h.p.Spec.Ports = []api.PodPort{{Port: 8888, Protocol: "tcp"}}
	h.p.Spec.SSHPublicKeys = nil
	h.update(t)
	h.step(t)
	h.step(t)
	if err := h.remote.Get(ctx, client.ObjectKeyFromObject(&ing), &ing); err == nil {
		t.Fatal("HTTP ingress leaked after switching same port to TCP")
	}
	if err := h.remote.Get(ctx, client.ObjectKeyFromObject(&svc), &svc); err == nil {
		t.Fatal("SSH service leaked")
	}
	var cm corev1.ConfigMapList
	if err := h.remote.List(ctx, &cm); err != nil || len(cm.Items) != 0 {
		t.Fatal("SSH keys leaked", err)
	}
}

func TestNoClusterAndAdmission(t *testing.T) {
	for _, mode := range []string{"no-cluster", "denied", "unconfigured"} {
		t.Run(mode, func(t *testing.T) {
			h := newHarness(t)
			switch mode {
			case "no-cluster":
				h.r.Resolver = workload.NewFake()
			case "denied":
				h.a.allowed = false
			case "unconfigured":
				h.r.Admitter = nil
			}
			h.step(t)
			h.step(t)
			var pods corev1.PodList
			if err := h.remote.List(ctx, &pods); err != nil || len(pods.Items) > 0 {
				t.Fatal("unexpected pod", err)
			}
			if h.p.Status.ObservedGeneration != 1 || meta.IsStatusConditionTrue(h.p.Status.Conditions, api.ConditionReady) {
				t.Fatal(h.p.Status)
			}
		})
	}
}

func TestPodState(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status corev1.PodStatus
		phase  api.GPUPodPhase
		reason string
	}{
		{"pending", corev1.PodStatus{}, api.GPUPodStarting, "Starting"},
		{"capacity", corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: "Unschedulable"}}}, api.GPUPodPending, "NoCapacity"},
		{"image", corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ErrImagePull"}}}}}, api.GPUPodFailed, "ImagePull"},
		{"crash", corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}}}}, api.GPUPodFailed, "WorkloadFailed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			phase, reason, _ := podState(&corev1.Pod{Status: tc.status})
			if phase != tc.phase || reason != tc.reason {
				t.Fatal(phase, reason)
			}
		})
	}
}

func TestSuspensionDoesNotNeedTemplate(t *testing.T) {
	h := newHarness(t)
	h.step(t)
	h.step(t)
	h.p.Spec.Image = ""
	h.p.Spec.Template = &api.TemplateRef{ID: "missing"}
	h.p.Spec.Suspended = true
	h.update(t)
	h.step(t)
	h.step(t)
	if h.p.Status.Phase != api.GPUPodStopped {
		t.Fatal(h.p.Status)
	}
}

func TestGPUAndTemplatePinning(t *testing.T) {
	h := newHarness(t)
	gc := &api.GPUClass{ObjectMeta: metav1.ObjectMeta{Name: "test"}, Spec: api.GPUClassSpec{Source: api.GPUClassSource{DevicePlugin: &api.DevicePluginSource{ResourceName: "nvidia.com/gpu"}}}}
	if err := h.mgmt.Create(ctx, gc); err != nil {
		t.Fatal(err)
	}
	template := &api.GPUPodTemplate{ObjectMeta: metav1.ObjectMeta{Name: "notebook-v1"}, Spec: api.GPUPodTemplateSpec{ID: "notebook", Version: "1.0.0", Image: pinnedImage, Env: []api.TemplateEnv{{Name: "DEFAULT", Value: "yes"}}}}
	if err := h.mgmt.Create(ctx, template); err != nil {
		t.Fatal(err)
	}
	h.p.Spec.Image = ""
	h.p.Spec.CPU = nil
	h.p.Spec.GPU = &api.GPURequest{Class: "test", Count: 2}
	h.p.Spec.Template = &api.TemplateRef{ID: "notebook"}
	h.p.Spec.CapacityClass = api.CapacityInterruptible
	h.update(t)
	h.step(t)
	h.step(t)
	h.step(t)
	p := h.pod(t)
	gpu := p.Spec.Containers[0].Resources.Limits["nvidia.com/gpu"]
	if gpu.Value() != 2 || p.Labels[api.LabelTemplateVersion] != "1.0.0" || len(p.Spec.SchedulingGates) != 1 || h.a.request.GPUCount != 2 || p.Labels[labelGPUClass] != "test" || p.Labels[labelCapacityClass] != "interruptible" {
		t.Fatal(p.Spec, h.a.request)
	}
	template.Labels = map[string]string{api.LabelDeprecated: "true"}
	if err := h.mgmt.Update(ctx, template); err != nil {
		t.Fatal(err)
	}
	newer := template.DeepCopy()
	newer.Name = "notebook-v2"
	newer.ResourceVersion = ""
	newer.UID = ""
	newer.Labels = nil
	newer.Spec.Version = "2.0.0"
	newer.Spec.Image = strings.Replace(pinnedImage, "aaaa", "bbbb", 1)
	if err := h.mgmt.Create(ctx, newer); err != nil {
		t.Fatal(err)
	}
	h.p.Spec.Suspended = true
	h.update(t)
	h.step(t)
	h.step(t)
	h.p.Spec.Suspended = false
	h.update(t)
	h.step(t)
	if h.pod(t).Spec.Containers[0].Image != pinnedImage || h.p.Status.Template.Version != "1.0.0" {
		t.Fatal("template changed on restart")
	}
}

func TestMeteringLabelDrift(t *testing.T) {
	h := newHarness(t)
	h.step(t)
	h.step(t)
	p := h.pod(t)
	p.Labels[labelCapacityClass] = "interruptible"
	if err := h.remote.Update(ctx, p); err != nil {
		t.Fatal(err)
	}
	h.step(t)
	h.step(t)
	if h.pod(t).Labels[labelCapacityClass] != "on-demand" {
		t.Fatal("metering label drift not repaired")
	}
}

func testPublicKey(t *testing.T) string {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ssh.NewPublicKey(&priv.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	return string(ssh.MarshalAuthorizedKey(key))
}

func TestSSHKeyRotationDoesNotRestartMainContainer(t *testing.T) {
	h := newHarness(t)
	h.p.Spec.SSHPublicKeys = []string{testPublicKey(t)}
	h.update(t)
	h.step(t)
	h.step(t)
	hash := h.pod(t).Annotations[specHash]
	h.p.Spec.SSHPublicKeys = []string{testPublicKey(t)}
	h.update(t)
	h.step(t)
	if h.a.calls != 1 || h.pod(t).Annotations[specHash] != hash {
		t.Fatal("key rotation restarted compute instead of changing gateway authorization")
	}
}
