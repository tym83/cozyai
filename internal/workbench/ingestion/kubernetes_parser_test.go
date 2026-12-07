package ingestion

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	coordinationv1 "k8s.io/api/coordination/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/types"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	netv1 "k8s.io/api/networking/v1"
	nodev1 "k8s.io/api/node/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/tym83/cozyai/internal/workbench/parser"
	"github.com/tym83/cozyai/internal/workload"
)

type completingParserClient struct {
	broker *parser.Broker
	client.Client
	failJob bool
	mutate  string
	pods    []*corev1.Pod
}

func (c *completingParserClient) Create(ctx context.Context, o client.Object, opts ...client.CreateOption) error {
	if o.GetUID() == "" {
		o.SetUID(types.UID(uuid.NewString()))
	}
	if o.GetCreationTimestamp().Time.IsZero() {
		o.SetCreationTimestamp(metav1.Now())
	}

	if p, ok := o.(*corev1.Pod); ok {
		if err := c.preparePod(ctx, p); err != nil {
			return err
		}
	}
	if j, ok := o.(*batchv1.Job); ok {
		kind := batchv1.JobComplete
		if c.failJob {
			kind = batchv1.JobFailed
		}
		if c.mutate == "job" {
			j.Spec.Template.Spec.Containers[0].Image = "untrusted:latest"
		}
		j.Status.Conditions = []batchv1.JobCondition{{Type: kind, Status: corev1.ConditionTrue}}
	}
	if err := c.Client.Create(ctx, o, opts...); err != nil {
		return err
	}
	if _, ok := o.(*coordinationv1.Lease); ok && c.broker != nil {
		for range 2 {
			if err := c.broker.Sync(ctx, time.Now().UTC(), parser.BrokerActive); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c *completingParserClient) Delete(ctx context.Context, o client.Object, opts ...client.DeleteOption) error {
	if err := c.Client.Delete(ctx, o, opts...); err != nil {
		return err
	}
	if _, ok := o.(*coordinationv1.Lease); ok && c.broker != nil {
		for range 2 {
			if err := c.broker.Sync(ctx, time.Now().UTC(), parser.BrokerActive); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c *completingParserClient) preparePod(ctx context.Context, p *corev1.Pod) error {
	c.pods = append(c.pods, p.DeepCopy())
	p.Status.Phase = corev1.PodRunning
	if c.mutate == "stage" && p.Name == "stage" {
		p.Spec.Containers[0].EnvFrom = []corev1.EnvFromSource{{SecretRef: &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "injected-secret"}}}}
	}
	if c.mutate != p.Name+"-egress" {
		return nil
	}
	policy := &netv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: "injected-egress", Namespace: p.Namespace}, Spec: netv1.NetworkPolicySpec{PolicyTypes: []netv1.PolicyType{netv1.PolicyTypeEgress}, Egress: []netv1.NetworkPolicyEgressRule{{}}}}
	return c.Client.Create(ctx, policy)
}

type parserExecFunc func(context.Context, *rest.Config, ParserExec) error

func (f parserExecFunc) Exec(c context.Context, r *rest.Config, transfer ParserExec) error {
	return f(c, r, transfer)
}

func TestKubernetesParserTransfersOnlyOverExec(t *testing.T) {
	for _, mode := range []string{"success", "broker", "broker-parse-failed", "broker-egress", "broker-recreated", "stage-failed", "job-failed", "read-failed", "oversized-output", "existing-namespace", "compute-plane", "bad-digest", "stage-mutated", "job-mutated", "stage-egress", "result-egress"} {
		t.Run(mode, func(t *testing.T) {
			brokerMode := strings.HasPrefix(mode, "broker")
			scheme := runtime.NewScheme()
			_ = corev1.AddToScheme(scheme)
			_ = coordinationv1.AddToScheme(scheme)
			_ = rbacv1.AddToScheme(scheme)
			_ = batchv1.AddToScheme(scheme)
			_ = netv1.AddToScheme(scheme)
			_ = nodev1.AddToScheme(scheme)
			cl := &completingParserClient{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(&nodev1.RuntimeClass{ObjectMeta: metav1.ObjectMeta{Name: "sandbox"}, Handler: "runsc"}).Build(), failJob: mode == "job-failed"}
			if mode == "stage-egress" || mode == "result-egress" {
				cl.mutate = mode
			}
			if mode == "stage-mutated" {
				cl.mutate = "stage"
			}
			if mode == "job-mutated" {
				cl.mutate = "job"
			}
			data := []byte("private-source-never-in-pod-metadata")
			sum := sha256.Sum256(data)
			digest := hex.EncodeToString(sum[:])
			cfg := parser.Config{Tenant: "tenant-bank", KnowledgeUID: "uid", Attempt: "attempt-1", Image: "registry.example/parser@sha256:" + strings.Repeat("a", 64), RuntimeClass: "sandbox", EncryptedStorageClass: "encrypted", Format: "md", InputSHA256: digest}
			if brokerMode {
				cfg.Attempt = "1c845b63-4f37-4f8f-bbb0-2ed636ad47b4"
			}
			plan, err := parser.Build(cfg)
			if err != nil {
				t.Fatal(err)
			}
			if mode == "existing-namespace" {
				if err = cl.Create(t.Context(), plan.Namespace.DeepCopy()); err != nil {
					t.Fatal(err)
				}
			}
			kind := workload.KindAppCluster
			if mode == "compute-plane" {
				kind = workload.KindComputePlane
			}
			cluster := &workload.Cluster{Name: "app", Kind: kind, TenantNamespace: cfg.Tenant, Config: &rest.Config{Host: "https://app.example"}, Client: cl}
			calls := 0
			exec := parserExecFunc(func(ctx context.Context, r *rest.Config, transfer ParserExec) error {
				ns, pod, args, in, out := transfer.Namespace, transfer.Pod, transfer.Command, transfer.Stdin, transfer.Stdout
				calls++
				if r.Host != "https://app.example" || ns != plan.Namespace.Name || len(args) < 3 || (args[1] != "/transfer.py" && (!brokerMode || args[1] != "/worker.py")) {
					t.Fatal("transfer escaped pinned destination")
				}
				if brokerMode && args[1] == "/worker.py" {
					if mode == "broker-parse-failed" {
						return errors.New("private parser failure")
					}
					return nil
				}
				if pod == "stage" || (brokerMode && args[2] == "stage") {
					body, _ := io.ReadAll(in)
					if string(body) != string(data) {
						t.Fatal("source was not streamed")
					}
					if mode == "stage-failed" {
						return errors.New("private exec error")
					}
					mutateSessionDuringExec(ctx, t, cl.Client, mode, ns, pod)
					return nil
				}
				if in != nil || args[2] != "read" {
					t.Fatal("invalid output transfer")
				}
				if mode == "read-failed" {
					return errors.New("private result error")
				}
				if mode == "oversized-output" {
					_, e := out.Write(make([]byte, parser.MaxResultBytes+1))
					return e
				}
				return json.NewEncoder(out).Encode(map[string]any{"schema": 1, "attempt": cfg.Attempt, "input_sha256": digest, "text": "parsed private text"})
			})
			p := KubernetesParser{Resolver: pinnedCluster{cluster: cluster}, Config: cfg, Executor: exec}
			if brokerMode {
				cl.broker = &parser.Broker{Resolver: pinnedCluster{cluster: cluster}, Config: cfg, WorkerServiceAccount: "ingestion"}
				p.Access = parser.LeaseAccess{Client: cl}
			}
			input := ParseInput{Attempt: cfg.Attempt, Format: "md", SHA256: digest, Bytes: data}
			if mode == "bad-digest" {
				input.SHA256 = strings.Repeat("0", 64)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			output, err := p.Parse(ctx, input)
			if mode == "success" || mode == "broker" {
				expectedCalls := calls
				if brokerMode {
					expectedCalls--
				}
				assertParserSuccess(t, output, err, expectedCalls)
			} else if err == nil || output != nil {
				t.Fatal("failed sandbox accepted", mode)
			}
			if (mode == "stage-egress" || mode == "stage-mutated" || mode == "existing-namespace" || mode == "compute-plane" || mode == "bad-digest") && calls != 0 {
				t.Fatal("rejected sandbox received document bytes")
			}
			if (mode == "result-egress" || mode == "broker-egress" || mode == "broker-recreated") && calls != 1 {
				t.Fatal("output escaped after isolation drift")
			}
			var namespaces corev1.NamespaceList
			if err = cl.List(t.Context(), &namespaces); err != nil {
				t.Fatal(err)
			}
			expected := 0
			if mode == "existing-namespace" {
				expected = 1
			}
			if len(namespaces.Items) != expected {
				t.Fatal("cleanup removed foreign namespace or leaked staging", len(namespaces.Items))
			}
			for _, pod := range cl.pods {
				b, _ := json.Marshal(pod)
				if strings.Contains(string(b), string(data)) || strings.Contains(string(b), "/transfer.py") || *pod.Spec.AutomountServiceAccountToken || (len(pod.Spec.Volumes) != 1 && (!brokerMode || len(pod.Spec.Volumes) != 3)) || len(pod.Spec.Containers) != 1 {
					t.Fatal("unsafe transfer pod")
				}
				if pod.Name == "result" && !pod.Spec.Containers[0].VolumeMounts[0].ReadOnly {
					t.Fatal("output mounted writable")
				}
			}
			if err != nil && strings.Contains(err.Error(), "private") {
				t.Fatal("private diagnostic returned")
			}
		})
	}
}

func assertParserSuccess(t *testing.T, output io.ReadCloser, err error, calls int) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	body, e := io.ReadAll(output)
	if e != nil || !strings.Contains(string(body), "parsed private text") {
		t.Fatal("result missing", e)
	}
	if err = output.Close(); err != nil {
		t.Fatal(err)
	}
	if err = output.Close(); err != nil {
		t.Fatal("close not idempotent", err)
	}
	if calls != 2 {
		t.Fatal("unexpected transfer count", calls)
	}
}

func mutateSessionDuringExec(ctx context.Context, t *testing.T, cl client.Client, mode, ns, pod string) {
	t.Helper()
	if mode == "broker-egress" {
		policy := &netv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: "injected-egress", Namespace: ns}, Spec: netv1.NetworkPolicySpec{PolicyTypes: []netv1.PolicyType{netv1.PolicyTypeEgress}, Egress: []netv1.NetworkPolicyEgressRule{{}}}}
		if err := cl.Create(ctx, policy); err != nil {
			t.Fatal(err)
		}
	}
	if mode == "broker-recreated" {
		var replaced corev1.Pod
		if err := cl.Get(ctx, client.ObjectKey{Namespace: ns, Name: pod}, &replaced); err != nil {
			t.Fatal(err)
		}
		if err := cl.Delete(ctx, &replaced); err != nil {
			t.Fatal(err)
		}
		replaced.UID = "recreated-pod"
		replaced.ResourceVersion = ""
		if err := cl.Create(ctx, &replaced); err != nil {
			t.Fatal(err)
		}
	}
}
