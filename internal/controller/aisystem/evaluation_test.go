package aisystem

import (
	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/controller/inference"
	"github.com/tym83/cozyai/internal/workload"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"strings"
	"testing"
)

func evaluation() *api.Evaluation {
	return &api.Evaluation{ObjectMeta: metav1.ObjectMeta{Name: "eval", Namespace: "tenant-bank-nonprod", UID: "eval-uid", Finalizers: []string{evaluationFinalizer}}, Spec: api.EvaluationSpec{AISystem: "credit", Endpoint: "ep", Revision: "r1", Digest: "sha256:" + strings.Repeat("a", 64), Suite: api.EvaluationSuite{Kind: "golden", Bucket: "models", Key: "suites/credit.json", VersionID: "v1", SHA256: strings.Repeat("a", 64), Judge: "judge", JudgeDigest: "sha256:" + strings.Repeat("b", 64)}, GatewayURL: "https://ai.example/v1", Credentials: "evaluation-key", BucketEndpoint: "https://s3.example"}}
}
func scheme() *runtime.Scheme {
	s := runtime.NewScheme()
	_ = api.AddToScheme(s)
	_ = corev1.AddToScheme(s)
	_ = batchv1.AddToScheme(s)
	_ = networkingv1.AddToScheme(s)
	return s
}
func TestBuildJob(t *testing.T) {
	e := evaluation()
	job, err := BuildJob(e, "runner@sha256:abc", "http://revision/v1", "model")
	if err != nil {
		t.Fatal(err)
	}
	pod := job.Spec.Template.Spec
	if *pod.AutomountServiceAccountToken || pod.Containers[0].EnvFrom[0].SecretRef.Name != "evaluation-key" || !(*pod.Containers[0].SecurityContext.ReadOnlyRootFilesystem) || job.Namespace != e.Namespace || job.Spec.ActiveDeadlineSeconds == nil {
		t.Fatal("unsafe job")
	}
	e.Spec.Suite.VersionID = ""
	if _, err = BuildJob(e, "image", "target", "m"); err == nil {
		t.Fatal("unversioned suite accepted")
	}
}
func TestParseScores(t *testing.T) {
	for _, c := range []struct {
		body, kind string
		ok         bool
	}{{`{"scores":{"score":0.8}}`, "golden", true}, {`{"scores":{"score":2}}`, "golden", false}, {`{"scores":{"faithfulness":0.9,"context_recall":0.7}}`, "rag", true}, {`{"scores":{"faithfulness":0.9}}`, "rag", false}, {`{"scores":{"failure_rate":0.01}}`, "safety", true}, {`{"scores":{"score":"0.9"}}`, "golden", false}, {`{"scores":{}}`, "general", false}} {
		_, err := ParseScores(c.body, c.kind)
		if (err == nil) != c.ok {
			t.Errorf("%s: %v", c.body, err)
		}
	}
}
func TestEvaluationCollectsRemoteResults(t *testing.T) {
	s := scheme()
	e := evaluation()
	ep := &api.InferenceEndpoint{ObjectMeta: metav1.ObjectMeta{Name: "ep", Namespace: e.Namespace}, Spec: api.InferenceEndpointSpec{Revisions: []api.EndpointRevision{{Name: "r1", Digest: e.Spec.Digest, Model: api.ModelReference{Name: "target"}, Weight: 100}}}, Status: api.InferenceEndpointStatus{State: api.EndpointReady, ServiceURL: "http://target/v1", Revisions: []api.RevisionStatus{{Name: e.Spec.Revision, Digest: e.Spec.Digest}}}}
	judge := ep.DeepCopy()
	judge.Name = "judge"
	judge.Spec.Publish = &api.Publish{Name: "judge"}
	judge.Spec.Revisions = []api.EndpointRevision{{Name: "judge", Digest: e.Spec.Suite.JudgeDigest, Weight: 100}}
	judge.Status.Revisions = []api.RevisionStatus{{Name: "judge", Digest: e.Spec.Suite.JudgeDigest}}
	management := fake.NewClientBuilder().WithScheme(s).WithObjects(e, ep, judge).WithStatusSubresource(e).Build()
	job, _ := BuildJob(e, "image", "target", "model")
	job.UID = "job-uid"
	job.Status.Succeeded = 1
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: e.Namespace, Labels: map[string]string{"job-name": job.Name}, OwnerReferences: []metav1.OwnerReference{{Kind: "Job", UID: job.UID}}}, Status: corev1.PodStatus{Phase: corev1.PodSucceeded, ContainerStatuses: []corev1.ContainerStatus{{Name: "runner", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Message: `{"scores":{"score":0.85}}`}}}}}}
	remote := fake.NewClientBuilder().WithScheme(s).WithObjects(job, pod).Build()
	resolver := workload.NewFake()
	resolver.Add(e.Namespace, workload.KindAppCluster, remote)
	r := &EvaluationReconciler{Client: management, Resolver: resolver, Image: "runner@sha256:" + strings.Repeat("a", 64)}
	if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: e.Namespace, Name: e.Name}}); err != nil {
		t.Fatal(err)
	}
	var got api.Evaluation
	if err := management.Get(t.Context(), client.ObjectKeyFromObject(e), &got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != "Complete" || got.Status.Scores["score"] != 0.85 {
		t.Fatalf("%+v", got.Status)
	}
	var jobs batchv1.JobList
	_ = management.List(t.Context(), &jobs)
	if len(jobs.Items) != 0 {
		t.Fatal("job on management cluster")
	}
}
func TestRegression(t *testing.T) {
	for _, c := range []struct {
		b, v        float64
		p           int32
		lower, want bool
	}{{100, 90, 10, false, false}, {100, 89, 10, false, true}, {0, 0.1, 0, true, true}, {0, 0, 10, false, false}, {0.1, 0.2, 10, true, true}} {
		if Regressed(c.b, c.v, c.p, c.lower) != c.want {
			t.Fatalf("%+v", c)
		}
	}
}

func TestJudgeNameMustResolveUnambiguously(t *testing.T) {
	s := scheme()
	e := evaluation()
	target := &api.InferenceEndpoint{ObjectMeta: metav1.ObjectMeta{Name: e.Spec.Endpoint, Namespace: e.Namespace}, Spec: api.InferenceEndpointSpec{Revisions: []api.EndpointRevision{{Name: e.Spec.Revision, Digest: e.Spec.Digest}}}, Status: api.InferenceEndpointStatus{State: api.EndpointReady, ServiceURL: "http://revision/v1", Revisions: []api.RevisionStatus{{Name: e.Spec.Revision, Digest: e.Spec.Digest}}}}
	judge := target.DeepCopy()
	judge.Name = "judge"
	judge.Spec.Publish = &api.Publish{Name: e.Spec.Suite.Judge}
	judge.Spec.Revisions = []api.EndpointRevision{{Name: "j", Digest: e.Spec.Suite.JudgeDigest}}
	judge.Status.Revisions = []api.RevisionStatus{{Name: "j", Digest: e.Spec.Suite.JudgeDigest}}
	duplicate := judge.DeepCopy()
	duplicate.Name = "another"
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(target, judge, duplicate).Build()
	r := &EvaluationReconciler{Client: c}
	if _, _, err := r.target(t.Context(), e); err == nil {
		t.Fatal("ambiguous judge accepted")
	}
	if err := c.Delete(t.Context(), duplicate); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.target(t.Context(), e); err != nil {
		t.Fatal(err)
	}
}

func TestTargetUsesWorkloadRevisionService(t *testing.T) {
	e := evaluation()
	e.Spec.Suite.Kind = "general"
	ep := &api.InferenceEndpoint{ObjectMeta: metav1.ObjectMeta{Name: e.Spec.Endpoint, Namespace: e.Namespace, UID: "endpoint-uid"},
		Spec:   api.InferenceEndpointSpec{Revisions: []api.EndpointRevision{{Name: e.Spec.Revision, Digest: e.Spec.Digest}}},
		Status: api.InferenceEndpointStatus{State: api.EndpointReady, Revisions: []api.RevisionStatus{{Name: e.Spec.Revision, Digest: e.Spec.Digest, ServiceURL: "https://authenticated.example/v1"}}}}
	r := &EvaluationReconciler{Client: fake.NewClientBuilder().WithScheme(scheme()).WithObjects(ep).Build()}
	target, _, err := r.target(t.Context(), e)
	if err != nil {
		t.Fatal(err)
	}
	want := "http://" + inference.RevisionName(ep, e.Spec.Revision) + "." + e.Namespace + ".svc:8000/v1"
	if target != want {
		t.Fatalf("target = %s, want %s", target, want)
	}
}
