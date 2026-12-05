package workbench

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/workload"
)

func notebook() *api.AINotebooks {
	image := api.PinnedImage("registry.example/hub@sha256:" + strings.Repeat("a", 64))
	return &api.AINotebooks{ObjectMeta: metav1.ObjectMeta{Name: "science", UID: "notebook-uid", Namespace: "tenant-bank", Generation: 1}, Spec: api.AINotebooksSpec{
		Chart: api.NotebookChart{RepositoryName: "jupyter", Version: "4.3.1"}, OIDC: api.NotebookOIDC{IssuerURL: "https://id.example/realms/bank", ClientID: "notebooks", SecretName: "oidc", AllowedGroups: []string{"research"}},
		Host: "notebooks.example", GatewayURL: "https://ai.example/v1", TLSSecretName: "tls", HubImage: image, ProxyImage: image, EncryptedStorageClass: "encrypted", Profiles: []api.NotebookProfile{{Name: "gpu", Image: image, GPU: api.GPURequest{Class: "h100", Count: 1}}},
	}}
}

func TestNotebookReconcile(t *testing.T) {
	for _, kind := range []workload.Kind{workload.KindAppCluster, workload.KindComputePlane} {
		t.Run(string(kind), func(t *testing.T) {
			s := runtime.NewScheme()
			_ = api.AddToScheme(s)
			_ = corev1.AddToScheme(s)
			n := notebook()
			gpu := &api.GPUClass{ObjectMeta: metav1.ObjectMeta{Name: "h100"}, Spec: api.GPUClassSpec{Source: api.GPUClassSource{DevicePlugin: &api.DevicePluginSource{ResourceName: "nvidia.com/gpu"}}}}
			management := fake.NewClientBuilder().WithScheme(s).WithObjects(n, gpu).WithStatusSubresource(n).Build()
			remote := fake.NewClientBuilder().WithScheme(s).Build()
			applied := 0
			resolver := workload.NewFake()
			resolver.Add(n.Namespace, kind, remote)
			r := NotebookReconciler{Client: management, Resolver: resolver, Apply: func(ctx context.Context, c client.Client, o client.Object) error {
				if _, ok := o.(*corev1.Namespace); ok {
					return c.Create(ctx, o)
				}
				applied++
				u := o.(*unstructured.Unstructured)
				u.SetGeneration(1)
				u.Object["status"] = map[string]any{"observedGeneration": int64(1), "conditions": []any{map[string]any{"type": "Ready", "status": "True"}}}
				return c.Create(ctx, u)
			}}
			req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(n)}
			for range 2 {
				if _, err := r.Reconcile(t.Context(), req); err != nil {
					t.Fatal(err)
				}
			}
			if err := management.Get(t.Context(), req.NamespacedName, n); err != nil {
				t.Fatal(err)
			}
			if kind == workload.KindComputePlane {
				if applied != 0 {
					t.Fatal("workload escaped application cluster")
				}
				return
			}
			if applied != 1 || n.Status.Conditions[0].Status != metav1.ConditionTrue {
				t.Fatalf("not ready: %#v", n.Status)
			}
			n.Spec.Suspended = true
			if err := management.Update(t.Context(), n); err != nil {
				t.Fatal(err)
			}
			if _, err := r.Reconcile(t.Context(), req); err != nil {
				t.Fatal(err)
			}
			if applied != 1 {
				t.Fatal("suspension installed release")
			}
		})
	}
}

func TestNotebookValues(t *testing.T) {
	n := notebook()
	v := notebookValues(n, []any{})
	hub := v["hub"].(map[string]any)
	image := hub["image"].(map[string]any)
	if image["name"].(string)+":"+image["tag"].(string) != string(n.Spec.HubImage) {
		t.Fatal("image is not pinned")
	}
	hook := hub["extraConfig"].(map[string]any)["gateway"].(string)
	if !strings.Contains(hook, `state.get("access_token")`) || strings.Contains(hook, "admin:auth_state") {
		t.Fatal(hook)
	}
	config := hub["config"].(map[string]any)["GenericOAuthenticator"].(map[string]any)
	if config["allow_all"] != false || config["enable_pkce"] != true {
		t.Fatal(config)
	}
	if v["cull"].(map[string]any)["timeout"] != int64(900) {
		t.Fatal("no idle culling")
	}
}

func TestReadinessMustAcknowledgeGeneration(t *testing.T) {
	u := &unstructured.Unstructured{Object: map[string]any{"status": map[string]any{"observedGeneration": int64(1), "conditions": []any{map[string]any{"type": "Ready", "status": "True"}}}}}
	u.SetGeneration(2)
	if releaseReady(u) {
		t.Fatal("stale Ready accepted")
	}
}

func TestNotebookDoesNotAdoptForeignRelease(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = api.AddToScheme(scheme)
	n := notebook()
	management := fake.NewClientBuilder().WithScheme(scheme).WithObjects(n).WithStatusSubresource(n).Build()
	release := &unstructured.Unstructured{}
	release.SetGroupVersionKind(releaseGVK)
	release.SetName("notebooks-" + n.Name)
	release.SetNamespace(n.Namespace)
	release.SetAnnotations(map[string]string{finalizer: "another-uid"})
	remote := fake.NewClientBuilder().WithScheme(scheme).WithObjects(release).Build()
	resolver := workload.NewFake()
	resolver.Add(n.Namespace, workload.KindAppCluster, remote)
	r := NotebookReconciler{Client: management, Resolver: resolver, Apply: func(context.Context, client.Client, client.Object) error {
		t.Fatal("foreign resource modified")
		return nil
	}}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(n)}
	if _, err := r.Reconcile(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	if err := management.Get(t.Context(), req.NamespacedName, n); err != nil {
		t.Fatal(err)
	}
	if len(n.Status.Conditions) != 1 || n.Status.Conditions[0].Reason != "OwnershipConflict" {
		t.Fatal(n.Status)
	}
}

func TestNotebookMissingClusterFailsClosed(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = api.AddToScheme(scheme)
	n := notebook()
	management := fake.NewClientBuilder().WithScheme(scheme).WithObjects(n).WithStatusSubresource(n).Build()
	r := NotebookReconciler{Client: management, Resolver: workload.NewFake(), Apply: func(context.Context, client.Client, client.Object) error { t.Fatal("management fallback"); return nil }}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(n)}
	if _, err := r.Reconcile(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	if err := management.Get(t.Context(), req.NamespacedName, n); err != nil {
		t.Fatal(err)
	}
	if n.Status.Conditions[0].Reason != "NoAppCluster" {
		t.Fatal(n.Status)
	}
}
