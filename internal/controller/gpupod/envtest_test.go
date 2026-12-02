package gpupod

import (
	"os"
	"testing"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/controller/core"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// This test runs only in CI, never launching control-plane processes on the
// developer Mac. Unit tests use fake clients for both cluster boundaries.
func TestEnvtestApply(t *testing.T) {
	if os.Getenv("COZYAI_GPUPOD_ENVTEST") != "1" {
		t.Skip("set COZYAI_GPUPOD_ENVTEST=1 in CI")
	}
	env := &envtest.Environment{DownloadBinaryAssets: true, DownloadBinaryAssetsVersion: "1.35.0"}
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
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	remote, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "tenant-test"}}
	if err := core.Apply(ctx, remote, ns); err != nil {
		t.Fatal(err)
	}
	p := &api.GPUPod{ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: ns.Name, UID: "12345678"}, Spec: api.GPUPodSpec{Image: pinnedImage, CPU: &api.CPURequest{}, SSHPublicKeys: []string{testPublicKey(t)}, Ports: []api.PodPort{{Port: 8888, Protocol: "http"}, {Port: 9000, Protocol: "tcp"}}}}
	compute, err := core.ResolveCompute(ctx, remote, nil, p.Spec.CPU)
	if err != nil {
		t.Fatal(err)
	}
	pod, objects, err := Render(p, p.Spec, compute, "", ns.Name, Config{ProxyDomain: "example.test", ClusterIssuer: "letsencrypt", SSHAddress: "ssh.example.test:2222", TCPDomain: "tcp.example.test"})
	if err != nil {
		t.Fatal(err)
	}
	// envtest has no service-account controller; an explicit account allows Pod admission.
	if err := remote.Create(ctx, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: ns.Name}}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		for _, obj := range append(objects, pod) {
			if err := core.Apply(ctx, remote, obj); err != nil {
				t.Fatal(err)
			}
		}
	}
	var actual corev1.Pod
	if err := remote.Get(ctx, client.ObjectKeyFromObject(pod), &actual); err != nil {
		t.Fatal(err)
	}
	if len(actual.ManagedFields) == 0 || actual.ManagedFields[0].Manager != api.FieldManagerController {
		t.Fatal("missing SSA ownership")
	}
	// Services retain their allocated clusterIP across repeated SSA.
	var services corev1.ServiceList
	if err := remote.List(ctx, &services, client.InNamespace(ns.Name)); err != nil {
		t.Fatal(err)
	}
	for _, svc := range services.Items {
		if svc.Spec.ClusterIP == "" {
			t.Fatal("service did not get a cluster IP")
		}
	}
}
