package parser

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	netv1 "k8s.io/api/networking/v1"
	nodev1 "k8s.io/api/node/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/tym83/cozyai/internal/workbench/rag"
	"github.com/tym83/cozyai/internal/workload"
)

func fixture() Config {
	return Config{Tenant: "tenant-bank", KnowledgeUID: "knowledge-one", Attempt: "attempt-one", Image: "registry.example/parser@sha256:" + strings.Repeat("a", 64), RuntimeClass: "gvisor", EncryptedStorageClass: "encrypted", Format: "md", InputSHA256: strings.Repeat("b", 64)}
}

func TestParserIsolation(t *testing.T) {
	c := fixture()
	p, err := Build(c)
	if err != nil {
		t.Fatal(err)
	}
	pod := p.Job.Spec.Template.Spec
	if pod.HostNetwork || pod.HostPID || pod.HostIPC || *pod.AutomountServiceAccountToken || *pod.EnableServiceLinks || *pod.RuntimeClassName != "gvisor" || len(pod.Containers) != 1 || len(pod.InitContainers) != 0 || *p.Job.Spec.ActiveDeadlineSeconds != 180 {
		t.Fatal("unsafe parser pod")
	}
	if len(pod.Containers[0].Env) != 0 || len(pod.Containers[0].EnvFrom) != 0 || !*pod.Containers[0].SecurityContext.ReadOnlyRootFilesystem {
		t.Fatal("credential or filesystem boundary violated")
	}
	for _, v := range pod.Volumes {
		if v.Secret != nil || v.Projected != nil || v.HostPath != nil {
			t.Fatal("privileged volume")
		}
	}
	if !pod.Volumes[0].PersistentVolumeClaim.ReadOnly || !pod.Containers[0].VolumeMounts[0].ReadOnly {
		t.Fatal("input writable")
	}
	network := p.Prepare[0].(*netv1.NetworkPolicy)
	if len(network.Spec.Ingress) != 0 || len(network.Spec.Egress) != 0 || len(network.Spec.PodSelector.MatchLabels) != 0 || len(network.Spec.PolicyTypes) != 2 {
		t.Fatal("network not deny-all")
	}
	c.Attempt = "another"
	other, _ := Build(c)
	if other.Namespace.Name == p.Namespace.Name {
		t.Fatal("attempts share sandbox")
	}
}

func TestReadResultRejectsPrivilegeAndStaleContent(t *testing.T) {
	now := time.Now()
	c := fixture()
	acl := rag.ACL{Tenant: c.Tenant, KnowledgeBase: "kb", Document: "d", Groups: []string{"allowed"}, CheckedAt: now}
	for _, scenario := range []string{"valid", "acl-injection", "digest-mismatch", "attempt-mismatch", "expired", "future", "unknown-schema", "trailing", "null-text", "oversized-text"} {
		t.Run(scenario, func(t *testing.T) {
			sourceACL := acl
			result := map[string]any{"schema": 1, "attempt": c.Attempt, "input_sha256": c.InputSHA256, "text": "құжат"}
			switch scenario {
			case "acl-injection":
				result["groups"] = []string{"everyone"}
			case "digest-mismatch":
				result["input_sha256"] = strings.Repeat("c", 64)
			case "attempt-mismatch":
				result["attempt"] = "old"
			case "expired":
				sourceACL.CheckedAt = now.Add(-rag.MaxACLAge)
			case "future":
				sourceACL.CheckedAt = now.Add(time.Second)
			case "unknown-schema":
				result["schema"] = 2
			case "null-text":
				result["text"] = nil
			case "oversized-text":
				result["text"] = strings.Repeat("a", MaxTextBytes+1)
			}
			data, _ := json.Marshal(result)
			if scenario == "trailing" {
				data = append(data, []byte("{}")...)
			}
			doc, err := ReadResult(strings.NewReader(string(data)), c.Attempt, c.InputSHA256, sourceACL, now)
			if scenario != "valid" {
				if err == nil {
					t.Fatal("unsafe result accepted")
				}
				return
			}
			if err != nil || doc.Text != "құжат" || doc.ACL.CheckedAt != acl.CheckedAt {
				t.Fatal("lost trusted binding", err)
			}
			doc.ACL.Groups[0] = "changed"
			if acl.Groups[0] != "allowed" {
				t.Fatal("ACL aliasing")
			}
		})
	}
}

func TestRunnerFailsClosedOnIsolationDrift(t *testing.T) {
	for _, scenario := range []string{"valid", "compute", "tenant", "runtime", "policy", "second-policy", "credentials", "foreign-pvc"} {
		t.Run(scenario, func(t *testing.T) {
			c := fixture()
			scheme := runtime.NewScheme()
			_ = corev1.AddToScheme(scheme)
			_ = netv1.AddToScheme(scheme)
			_ = nodev1.AddToScheme(scheme)
			_ = batchv1.AddToScheme(scheme)
			rt := &nodev1.RuntimeClass{ObjectMeta: metav1.ObjectMeta{Name: c.RuntimeClass}, Handler: "runsc"}
			if scenario == "runtime" {
				rt.Handler = "runc"
			}
			cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(rt).Build()
			resolver := workload.NewFake()
			kind := workload.KindAppCluster
			if scenario == "compute" {
				kind = workload.KindComputePlane
			}
			resolver.Add(c.Tenant, kind, cl)
			if scenario == "tenant" {
				cluster, _ := resolver.Resolve(t.Context(), c.Tenant)
				cluster.TenantNamespace = "foreign"
			}
			runner := Runner{Resolver: resolver}
			ns, err := runner.Prepare(t.Context(), c)
			if scenario == "compute" || scenario == "tenant" || scenario == "runtime" {
				if err == nil {
					t.Fatal("wrong destination accepted")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			switch scenario {
			case "policy":
				var p netv1.NetworkPolicy
				_ = cl.Get(t.Context(), client.ObjectKey{Namespace: ns, Name: "isolation"}, &p)
				p.Spec.Egress = []netv1.NetworkPolicyEgressRule{{}}
				_ = cl.Update(t.Context(), &p)
			case "second-policy":
				_ = cl.Create(t.Context(), &netv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "allow-all"}})
			case "credentials":
				var sa corev1.ServiceAccount
				_ = cl.Get(t.Context(), client.ObjectKey{Namespace: ns, Name: "parser"}, &sa)
				sa.Secrets = []corev1.ObjectReference{{Name: "credential"}}
				_ = cl.Update(t.Context(), &sa)
			case "foreign-pvc":
				var pvc corev1.PersistentVolumeClaim
				_ = cl.Get(t.Context(), client.ObjectKey{Namespace: ns, Name: "input"}, &pvc)
				pvc.Labels[OwnerLabel] = "foreign"
				_ = cl.Update(t.Context(), &pvc)
			}
			_, err = runner.Start(t.Context(), c)
			if scenario == "valid" {
				if err != nil {
					t.Fatal(err)
				}
				if _, err = runner.Start(t.Context(), c); err == nil {
					t.Fatal("attempt silently rerun")
				}
				return
			}
			if err == nil {
				t.Fatal("isolation drift accepted")
			}
			var jobs batchv1.JobList
			_ = cl.List(t.Context(), &jobs)
			if len(jobs.Items) != 0 {
				t.Fatal("unsafe parser started")
			}
		})
	}
}

type unreadable struct{ t *testing.T }

func (r unreadable) Read([]byte) (int, error) {
	r.t.Fatal("read output of incomplete attempt")
	return 0, nil
}

func TestResultAndCleanupLifecycle(t *testing.T) {
	c := fixture()
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = netv1.AddToScheme(scheme)
	_ = nodev1.AddToScheme(scheme)
	_ = batchv1.AddToScheme(scheme)
	rt := &nodev1.RuntimeClass{ObjectMeta: metav1.ObjectMeta{Name: c.RuntimeClass}, Handler: "runsc"}
	organization := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: c.Tenant}}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(rt, organization).WithStatusSubresource(&batchv1.Job{}).Build()
	resolver := workload.NewFake()
	resolver.Add(c.Tenant, workload.KindAppCluster, cl)
	runner := Runner{Resolver: resolver}
	ns, err := runner.Prepare(t.Context(), c)
	if err != nil {
		t.Fatal(err)
	}
	job, err := runner.Start(t.Context(), c)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	acl := rag.ACL{Tenant: c.Tenant, KnowledgeBase: "kb", Document: "doc", CheckedAt: now, Groups: []string{"readers"}}
	if _, err := runner.Result(t.Context(), c, unreadable{t}, acl, now); err == nil {
		t.Fatal("incomplete attempt accepted")
	}
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	if err := cl.Status().Update(t.Context(), job); err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(map[string]any{"schema": 1, "attempt": c.Attempt, "input_sha256": c.InputSHA256, "text": "public fixture"})
	doc, err := runner.Result(t.Context(), c, strings.NewReader(string(data)), acl, now)
	if err != nil || doc.ACL.Document != "doc" {
		t.Fatal(err)
	}
	job.Status.Conditions = append(job.Status.Conditions, batchv1.JobCondition{Type: batchv1.JobFailed, Status: corev1.ConditionTrue})
	if err := cl.Status().Update(t.Context(), job); err != nil {
		t.Fatal(err)
	}
	if _, err := runner.Result(t.Context(), c, unreadable{t}, acl, now); err == nil {
		t.Fatal("failed attempt accepted")
	}
	// Removal of the runtime class must not strand plaintext staging claims.
	if err := cl.Delete(t.Context(), rt); err != nil {
		t.Fatal(err)
	}
	if err := runner.Cleanup(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	if err := cl.Get(t.Context(), client.ObjectKey{Name: ns}, &corev1.Namespace{}); err == nil {
		t.Fatal("attempt namespace retained")
	}
	if err := cl.Get(t.Context(), client.ObjectKey{Name: c.Tenant}, &corev1.Namespace{}); err != nil {
		t.Fatal("organization deleted")
	}
}

func TestAttemptMustBeKubernetesLabelCompatible(t *testing.T) {
	for _, attempt := range []string{"ends-with-", "-starts-with", strings.Repeat("a", 64), "Upper"} {
		c := fixture()
		c.Attempt = attempt
		if _, err := Build(c); err == nil {
			t.Fatal("invalid attempt accepted", attempt)
		}
	}
	for _, attempt := range []string{"a", strings.Repeat("a", 63), "valid-2"} {
		c := fixture()
		c.Attempt = attempt
		if _, err := Build(c); err != nil {
			t.Fatal(err)
		}
	}
}
