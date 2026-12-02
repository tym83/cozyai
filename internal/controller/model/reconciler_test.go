package model

import (
	"context"
	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/controller/core"
	"github.com/tym83/cozyai/internal/workload"
	batchv1 "k8s.io/api/batch/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"strings"
	"testing"
)

func TestPlacement(t *testing.T) {
	for _, cluster := range []bool{false, true} {
		t.Run(map[bool]string{false: "tenant", true: "provider"}[cluster], func(t *testing.T) {
			s := runtime.NewScheme()
			_ = clientgoscheme.AddToScheme(s)
			_ = api.AddToScheme(s)
			metadata := metav1.ObjectMeta{Name: "model", Namespace: "tenant-a", UID: types.UID("abc")}
			spec := api.ModelSpec{Format: "safetensors", Source: api.ModelSource{HuggingFace: &api.HuggingFaceSource{Repo: "org/model", Revision: strings.Repeat("a", 40)}}}
			var obj client.Object = &api.Model{ObjectMeta: metadata, Spec: spec}
			if cluster {
				metadata.Namespace = ""
				obj = &api.ClusterModel{ObjectMeta: metadata, Spec: spec}
			}
			mgmt := fake.NewClientBuilder().WithScheme(s).WithObjects(obj).WithStatusSubresource(obj).Build()
			remote := fake.NewClientBuilder().WithScheme(s).Build()
			resolver := workload.NewFake()
			resolver.Add("tenant-a", workload.KindComputePlane, remote)
			opts := core.Options{Resolver: resolver, ProviderNamespace: "tenant-aiprov", Images: core.Images{Downloader: "registry/downloader@sha256:" + strings.Repeat("a", 64)}}
			r := &Reconciler{Client: mgmt, Options: opts, ClusterScoped: cluster}
			if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(obj)}); err != nil {
				t.Fatal(err)
			}
			destination := remote
			ns := "tenant-a"
			other := mgmt
			if cluster {
				destination = mgmt
				other = remote
				ns = "tenant-aiprov"
			}
			var jobs batchv1.JobList
			if err := destination.List(context.Background(), &jobs); err != nil {
				t.Fatal(err)
			}
			if len(jobs.Items) != 1 || jobs.Items[0].Namespace != ns {
				t.Fatalf("wrong placement: %+v", jobs.Items)
			}
			pod := jobs.Items[0].Spec.Template.Spec
			if pod.AutomountServiceAccountToken == nil || *pod.AutomountServiceAccountToken {
				t.Fatal("download job has API token")
			}
			if err := other.List(context.Background(), &jobs); err != nil {
				t.Fatal(err)
			}
			if len(jobs.Items) != 0 {
				t.Fatal("job leaked into other cluster")
			}
		})
	}
}

func TestImagePinRequired(t *testing.T) {
	if _, err := RenderJob("x", "tenant", "tenant", "image:latest", api.ModelSpec{}); err == nil {
		t.Fatal("mutable image accepted")
	}
}
