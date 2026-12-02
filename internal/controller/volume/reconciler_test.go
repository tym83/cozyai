package volume

import (
	"context"
	"testing"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/workload"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestVolumeLifecycle(t *testing.T) {
	ctx := context.Background()
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := api.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	v := &api.NetworkVolume{ObjectMeta: metav1.ObjectMeta{Name: "data", Namespace: "tenant-a", UID: types.UID("123"), Generation: 1}, Spec: api.NetworkVolumeSpec{Size: resource.MustParse("10Gi"), StorageClass: "shared"}}
	mgmt := fake.NewClientBuilder().WithScheme(s).WithStatusSubresource(v).WithObjects(v).Build()
	remote := fake.NewClientBuilder().WithScheme(s).WithStatusSubresource(&corev1.PersistentVolumeClaim{}).WithReturnManagedFields().Build()
	resolver := workload.NewFake()
	resolver.Add(v.Namespace, workload.KindComputePlane, remote)
	r := &Reconciler{Client: mgmt, Resolver: resolver}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(v)}
	reconcile := func() {
		t.Helper()
		if _, err := r.Reconcile(ctx, req); err != nil {
			t.Fatal(err)
		}
	}
	reconcile()
	var claim corev1.PersistentVolumeClaim
	key := client.ObjectKey{Namespace: v.Namespace, Name: ClaimName(v)}
	if err := remote.Get(ctx, key, &claim); err != nil {
		t.Fatal(err)
	}
	if claim.Spec.AccessModes[0] != corev1.ReadWriteMany || *claim.Spec.StorageClassName != "shared" {
		t.Fatalf("invalid claim: %+v", claim.Spec)
	}
	if err := mgmt.Get(ctx, key, &corev1.PersistentVolumeClaim{}); err == nil {
		t.Fatal("PVC placed in management cluster")
	}
	claim.Status.Phase = corev1.ClaimBound
	claim.Status.Capacity = corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("10Gi")}
	if err := remote.Status().Update(ctx, &claim); err != nil {
		t.Fatal(err)
	}
	reconcile()
	if err := mgmt.Get(ctx, req.NamespacedName, v); err != nil {
		t.Fatal(err)
	}
	if v.Status.Phase != api.VolumeBound || v.Status.ObservedGeneration != 1 {
		t.Fatalf("status: %+v", v.Status)
	}
	v.Spec.Size = resource.MustParse("20Gi")
	if err := mgmt.Update(ctx, v); err != nil {
		t.Fatal(err)
	}
	reconcile()
	if err := mgmt.Get(ctx, req.NamespacedName, v); err != nil {
		t.Fatal(err)
	}
	if v.Status.Phase != api.VolumeResizing {
		t.Fatalf("want resizing: %+v", v.Status)
	}
	if err := mgmt.Delete(ctx, v); err != nil {
		t.Fatal(err)
	}
	reconcile()
	reconcile()
	if err := remote.Get(ctx, key, &claim); err == nil {
		t.Fatal("claim leaked")
	}
	if err := mgmt.Get(ctx, req.NamespacedName, v); err == nil {
		t.Fatal("finalizer not released")
	}
}

func TestMissingClusterDoesNotCreateClaim(t *testing.T) {
	s := runtime.NewScheme()
	_ = api.AddToScheme(s)
	_ = clientgoscheme.AddToScheme(s)
	v := &api.NetworkVolume{ObjectMeta: metav1.ObjectMeta{Name: "data", Namespace: "tenant-a"}}
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(v).WithStatusSubresource(v).Build()
	r := &Reconciler{Client: c, Resolver: workload.NewFake()}
	result, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(v)})
	if err != nil || result.RequeueAfter == 0 {
		t.Fatalf("%+v %v", result, err)
	}
	var claims corev1.PersistentVolumeClaimList
	if err := c.List(context.Background(), &claims); err != nil || len(claims.Items) != 0 {
		t.Fatal("unexpected management claim", err)
	}
}
