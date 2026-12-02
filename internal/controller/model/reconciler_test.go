package model

import (
	"context"
	"encoding/json"
	"fmt"
	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/controller/core"
	"github.com/tym83/cozyai/internal/workload"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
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

func TestAcquisitionApprovalLifecycle(t *testing.T) {
	for _, cluster := range []bool{false, true} {
		t.Run(fmt.Sprintf("cluster=%v", cluster), func(t *testing.T) {
			ctx := context.Background()
			scheme := runtime.NewScheme()
			_ = clientgoscheme.AddToScheme(scheme)
			_ = api.AddToScheme(scheme)
			metadata := metav1.ObjectMeta{Name: "m", Namespace: "tenant", UID: "uid"}
			var object client.Object = &api.Model{ObjectMeta: metadata}
			namespace := "tenant"
			kind := "Model"
			if cluster {
				metadata.Namespace = ""
				object = &api.ClusterModel{ObjectMeta: metadata}
				namespace = "provider"
				kind = "ClusterModel"
			}
			digest := "sha256:" + strings.Repeat("a", 64)
			prefix := "s3://models/models/sha256/" + digest[7:] + "/"
			result, _ := json.Marshal(map[string]any{"digest": digest, "storageURI": prefix + "weights/", "manifestURI": prefix + "manifest.json", "aibomURI": prefix + "bom.json", "sizeBytes": 1, "scan": map[string]any{"result": "Passed", "scanner": "modelscan"}})
			job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "model-uid", Namespace: namespace, UID: "job"}, Status: batchv1.JobStatus{Succeeded: 1}}
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "download", Namespace: namespace, Labels: map[string]string{"batch.kubernetes.io/job-name": job.Name}, OwnerReferences: []metav1.OwnerReference{{Kind: "Job", UID: job.UID, Controller: core.Ptr(true)}}}, Status: corev1.PodStatus{Phase: corev1.PodSucceeded, ContainerStatuses: []corev1.ContainerStatus{{Name: "download", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Message: string(result)}}}}}}
			builder := fake.NewClientBuilder().WithScheme(scheme).WithObjects(object).WithStatusSubresource(object)
			if cluster {
				builder = builder.WithObjects(job, pod)
			}
			mgmt := builder.Build()
			remote := fake.NewClientBuilder().WithScheme(scheme).WithObjects(job, pod).Build()
			resolver := workload.NewFake()
			resolver.Add("tenant", workload.KindComputePlane, remote)
			r := &Reconciler{Client: mgmt, ClusterScoped: cluster, Options: core.Options{ModelBucket: "models", ProviderNamespace: "provider", Resolver: resolver}}
			reconcile := func(want api.ModelPhase) {
				t.Helper()
				if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(object)}); err != nil {
					t.Fatal(err)
				}
				if err := mgmt.Get(ctx, client.ObjectKeyFromObject(object), object); err != nil {
					t.Fatal(err)
				}
				var status api.ModelStatus
				switch m := object.(type) {
				case *api.Model:
					status = m.Status
				case *api.ClusterModel:
					status = m.Status
				}
				if status.Phase != want || status.Digest != digest {
					t.Fatalf("status %+v", status)
				}
			}
			reconcile(api.ModelScanning)
			approval := &api.ModelApproval{ObjectMeta: metav1.ObjectMeta{Name: "approval", Namespace: namespace}, Spec: api.ModelApprovalSpec{Model: api.ModelReference{Kind: kind, Name: "m"}, Digest: digest}}
			if err := mgmt.Create(ctx, approval); err != nil {
				t.Fatal(err)
			}
			reconcile(api.ModelReady)
			destination := client.Client(remote)
			if cluster {
				destination = mgmt
			}
			if err := destination.Delete(ctx, pod); err != nil {
				t.Fatal(err)
			}
			if err := destination.Delete(ctx, job); err != nil {
				t.Fatal(err)
			}
			reconcile(api.ModelReady)
			var jobs batchv1.JobList
			if err := destination.List(ctx, &jobs); err != nil {
				t.Fatal(err)
			}
			if len(jobs.Items) != 0 {
				t.Fatal("completed model was downloaded again after Job GC")
			}
			if err := mgmt.Delete(ctx, approval); err != nil {
				t.Fatal(err)
			}
			reconcile(api.ModelScanning)
		})
	}
}

func TestProviderWorkloadsUseDirectClient(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = api.AddToScheme(scheme)
	model := &api.ClusterModel{ObjectMeta: metav1.ObjectMeta{Name: "m", UID: "uid"}, Spec: api.ModelSpec{Format: "safetensors", Source: api.ModelSource{HuggingFace: &api.HuggingFaceSource{Repo: "org/model", Revision: strings.Repeat("a", 40)}}}}
	cached := fake.NewClientBuilder().WithScheme(scheme).WithObjects(model).WithStatusSubresource(model).Build()
	direct := fake.NewClientBuilder().WithScheme(scheme).Build()
	reconciler := &Reconciler{Client: cached, ClusterScoped: true, Options: core.Options{Management: direct, ProviderNamespace: "provider", Images: core.Images{Downloader: "image@sha256:" + strings.Repeat("a", 64)}}}
	if _, err := reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(model)}); err != nil {
		t.Fatal(err)
	}
	var jobs batchv1.JobList
	if err := direct.List(context.Background(), &jobs); err != nil || len(jobs.Items) != 1 {
		t.Fatalf("direct client jobs=%d error=%v", len(jobs.Items), err)
	}
	if err := cached.List(context.Background(), &jobs); err != nil || len(jobs.Items) != 0 {
		t.Fatal("provider workloads went through the globally scoped manager cache")
	}
}
