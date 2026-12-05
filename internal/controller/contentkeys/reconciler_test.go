package contentkeys

import (
	"context"
	"errors"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

type destroyer struct {
	uid string
	err error
}

func (d *destroyer) Destroy(_ context.Context, uid string) error { d.uid = uid; return d.err }
func TestDeletionWaitsForKeyDestruction(t *testing.T) {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(gvk)
	obj.SetName("system")
	obj.SetNamespace("tenant")
	obj.SetUID("uid-1")
	obj.SetFinalizers([]string{Finalizer})
	now := metav1.Now()
	obj.SetDeletionTimestamp(&now)
	s := runtime.NewScheme()
	s.AddKnownTypeWithName(gvk, &unstructured.Unstructured{})
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(obj).Build()
	d := &destroyer{err: errors.New("bao unavailable")}
	r := Reconciler{Client: c, Keys: d}
	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "tenant", Name: "system"}}
	if _, err := r.Reconcile(t.Context(), req); err == nil {
		t.Fatal("must retain finalizer")
	}
	if err := c.Get(t.Context(), req.NamespacedName, obj); err != nil {
		t.Fatal(err)
	}
	if len(obj.GetFinalizers()) != 1 {
		t.Fatal("finalizer removed too soon")
	}
	d.err = nil
	if _, err := r.Reconcile(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(t.Context(), req.NamespacedName, obj); client.IgnoreNotFound(err) != nil {
		t.Fatal(err)
	}
	if d.uid != "uid-1" {
		t.Fatal(d.uid)
	}
}
