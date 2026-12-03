package sandboxapi

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/controller/core"
	sb "github.com/tym83/cozyai/internal/sandbox"
	"github.com/tym83/cozyai/internal/workload"
	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

type authFake struct{}

func (authFake) Tenant(_ context.Context, token, _ string) (string, error) {
	if token == "sk-cozy-tenant-a" {
		return "tenant-a", nil
	}
	if token == "sk-cozy-tenant-b" {
		return "tenant-b", nil
	}
	return "", ErrUnauthorized
}

type execFake struct {
	command []string
	host    string
	input   string
	called  bool
}

func (e *execFake) Exec(_ context.Context, cfg *rest.Config, _, _ string, command []string, in io.Reader, out, stderr io.Writer) error {
	e.called = true
	e.host = cfg.Host
	e.command = command
	if in != nil {
		b, _ := io.ReadAll(in)
		e.input = string(b)
	}
	_, _ = out.Write([]byte("hello\n"))
	_, _ = stderr.Write([]byte("warning\n"))
	return nil
}

type denyAdmission struct{}

func (denyAdmission) Admit(context.Context, core.AdmissionRequest) (core.AdmissionResponse, error) {
	return core.AdmissionResponse{Reason: "Blocked"}, nil
}
func setup(t *testing.T) (*Server, client.Client, *api.SandboxPool) {
	t.Helper()
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = api.AddToScheme(scheme)
	for _, kind := range []string{"SandboxClaim", "Sandbox"} {
		scheme.AddKnownTypeWithName(sb.GVK(kind), &unstructured.Unstructured{})
		scheme.AddKnownTypeWithName(sb.GVK(kind+"List"), &unstructured.UnstructuredList{})
	}
	p := &api.SandboxPool{ObjectMeta: metav1.ObjectMeta{Name: "python", Namespace: "tenant-a", UID: "pool-uid", Generation: 1}, Spec: api.SandboxPoolSpec{Image: "python", WarmPool: api.WarmPool{ReplenishPerMinute: 3}}, Status: api.SandboxPoolStatus{Conditions: []metav1.Condition{{Type: api.ConditionReady, Status: metav1.ConditionTrue, ObservedGeneration: 1, Reason: "Provisioned"}}}}
	mgmt := fake.NewClientBuilder().WithScheme(scheme).WithObjects(p).Build()
	remote := fake.NewClientBuilder().WithScheme(scheme).Build()
	resolver := workload.NewFake()
	resolver.Add("tenant-a", workload.KindComputePlane, remote)
	resolver.Add("tenant-b", workload.KindComputePlane, fake.NewClientBuilder().WithScheme(scheme).Build())
	return &Server{Management: mgmt, Resolver: resolver, Auth: authFake{}, Admitter: core.AllowAll{}, Executor: &execFake{}}, remote, p
}
func request(s *Server, method, url, token, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, url, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	return w
}
func create(t *testing.T, s *Server) map[string]string {
	t.Helper()
	w := request(s, "POST", "/v1/sandboxes", "sk-cozy-tenant-a", `{"pool":"python"}`)
	if w.Code != 202 {
		t.Fatalf("create %d: %s", w.Code, w.Body)
	}
	var out map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out
}
func ready(t *testing.T, c client.Client, out map[string]string, p *api.SandboxPool) {
	t.Helper()
	ctx := context.Background()
	claim := sb.Object("SandboxClaim", p.Namespace, out["id"])
	if err := c.Get(ctx, client.ObjectKeyFromObject(claim), claim); err != nil {
		t.Fatal(err)
	}
	claim.SetUID(types.UID(out["id"]))
	claim.Object["status"] = map[string]any{"sandbox": map[string]any{"name": out["id"]}}
	if err := c.Update(ctx, claim); err != nil {
		t.Fatal(err)
	}
	sandbox := sb.Object("Sandbox", p.Namespace, out["id"])
	sandbox.SetUID(types.UID("owner-" + out["id"]))
	sandbox.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: sb.GVK("SandboxClaim").GroupVersion().String(), Kind: "SandboxClaim", Name: out["id"], UID: claim.GetUID()}})
	sandbox.Object["spec"] = map[string]any{"podTemplate": map[string]any{"metadata": map[string]any{"labels": map[string]any{sb.PoolUID: string(p.UID)}}}}
	if err := c.Create(ctx, sandbox); err != nil {
		t.Fatal(err)
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: out["id"], Namespace: p.Namespace, Labels: map[string]string{sb.PoolUID: string(p.UID), api.LabelProduct: "sandbox-warm", "agents.x-k8s.io/claim-uid": string(claim.GetUID())}, OwnerReferences: []metav1.OwnerReference{{APIVersion: sb.GVK("Sandbox").GroupVersion().String(), Kind: "Sandbox", Name: sandbox.GetName(), UID: sandbox.GetUID()}}}, Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}}
	if err := c.Create(ctx, pod); err != nil {
		t.Fatal(err)
	}
}
func TestCreateTokensAndStreaming(t *testing.T) {
	s, c, p := setup(t)
	a := create(t, s)
	b := create(t, s)
	ready(t, c, a, p)
	claim := sb.Object("SandboxClaim", p.Namespace, a["id"])
	_ = c.Get(context.Background(), client.ObjectKeyFromObject(claim), claim)
	encoded, _ := json.Marshal(claim.Object)
	if strings.Contains(string(encoded), a["token"]) {
		t.Fatal("plaintext token persisted")
	}
	ref, _, _ := unstructured.NestedString(claim.Object, "spec", "warmPoolRef", "name")
	if ref != sb.Name(p) {
		t.Fatal("claim does not target v1beta1 warmPoolRef")
	}
	for _, tc := range []struct {
		name, url, token string
		want             int
	}{{"cross sandbox", b["url"], a["token"], 401}, {"cross tenant", a["url"], "sk-cozy-tenant-b", 401}, {"no token", a["url"], "", 401}, {"pending", b["url"], b["token"], 503}, {"ready", a["url"], a["token"], 200}} {
		t.Run(tc.name, func(t *testing.T) {
			w := request(s, "GET", tc.url, tc.token, "")
			if w.Code != tc.want {
				t.Fatalf("%d %s", w.Code, w.Body)
			}
		})
	}
	// A second API replica uses only Kubernetes state and the same resolver.
	replica := *s
	w := request(&replica, "POST", a["url"]+"/exec", a["token"], `{"command":["python","-c","print(1)"]}`)
	if w.Code != 200 || !w.Flushed || !strings.Contains(w.Body.String(), `"type":"stdout"`) || !strings.Contains(w.Body.String(), `"type":"stderr"`) || !strings.Contains(w.Body.String(), `"type":"exit"`) {
		t.Fatalf("stream: %d %s", w.Code, w.Body)
	}
	ex := s.Executor.(*execFake)
	if ex.host != "https://fake.invalid" {
		t.Fatal("exec did not use workload API")
	}
	w = request(s, "DELETE", a["url"], a["token"], "")
	if w.Code != 204 {
		t.Fatal(w.Code, w.Body)
	}
	w = request(s, "GET", a["url"], a["token"], "")
	if w.Code != 404 {
		t.Fatal("deleted token accepted")
	}
}
func TestAdmissionSuspensionExpiryAndGitOps(t *testing.T) {
	for _, test := range []string{"meter", "suspended", "expired", "idle", "gitops"} {
		t.Run(test, func(t *testing.T) {
			s, c, p := setup(t)
			if test == "meter" {
				s.Admitter = denyAdmission{}
				w := request(s, "POST", "/v1/sandboxes", "sk-cozy-tenant-a", `{"pool":"python"}`)
				if w.Code != 402 {
					t.Fatal(w.Code)
				}
				list := sb.List("SandboxClaim")
				_ = c.List(context.Background(), list)
				if len(list.Items) > 0 {
					t.Fatal("admission bypass")
				}
				return
			}
			out := create(t, s)
			claim := sb.Object("SandboxClaim", p.Namespace, out["id"])
			_ = c.Get(context.Background(), client.ObjectKeyFromObject(claim), claim)
			want := 410
			switch test {
			case "suspended":
				p.Spec.Suspended = true
				_ = s.Management.Update(context.Background(), p)
				want = 409
			case "expired":
				a := claim.GetAnnotations()
				a[sb.ExpiresAt] = time.Now().Add(-time.Minute).Format(time.RFC3339)
				claim.SetAnnotations(a)
			case "idle":
				a := claim.GetAnnotations()
				a[sb.LastActivity] = time.Now().Add(-time.Hour).Format(time.RFC3339Nano)
				claim.SetAnnotations(a)
			case "gitops":
				a := claim.GetAnnotations()
				a[api.AnnotationManagedBy] = api.ManagedByGitOps
				claim.SetAnnotations(a)
				want = 409
			}
			_ = c.Update(context.Background(), claim)
			w := request(s, "DELETE", out["url"], out["token"], "")
			if w.Code != want {
				t.Fatalf("%d %s", w.Code, w.Body)
			}
		})
	}
}
func TestFilesUseArgvAndRejectTraversal(t *testing.T) {
	s, c, p := setup(t)
	out := create(t, s)
	ready(t, c, out, p)
	for _, name := range []string{"/etc/passwd", "/workspace/../etc/passwd", "relative", "/workspace/a/../../etc"} {
		w := request(s, "GET", out["url"]+"/files?path="+name, out["token"], "")
		if w.Code != 400 {
			t.Fatalf("unsafe path %s: %d", name, w.Code)
		}
	}
	w := request(s, "PUT", out["url"]+"/files?path=/workspace/a.txt", out["token"], "content")
	if w.Code != 204 {
		t.Fatal(w.Code, w.Body)
	}
	ex := s.Executor.(*execFake)
	if ex.input != "content" || ex.command[len(ex.command)-1] != "/workspace/a.txt" {
		t.Fatal("file content/path lost")
	}
	w = request(s, "GET", out["url"]+"/files?path=/workspace/a.txt", out["token"], "")
	if w.Code != 200 || w.Body.String() != "hello\n" {
		t.Fatal(w.Code, w.Body)
	}
}
func TestRefillWebhookSharedRollingLimit(t *testing.T) {
	s, _, p := setup(t)
	ctx := context.Background()
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: sb.WebhookSecret, Namespace: p.Namespace}, Data: map[string][]byte{"token": []byte("webhook-token")}}
	if err := s.Management.Create(ctx, secret); err != nil {
		t.Fatal(err)
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{api.LabelSandboxPool: p.Name, sb.PoolUID: string(p.UID)}}}
	raw, _ := json.Marshal(pod)
	review := admissionv1.AdmissionReview{Request: &admissionv1.AdmissionRequest{UID: "request", Namespace: p.Namespace, Operation: admissionv1.Create, Resource: metav1.GroupVersionResource{Version: "v1", Resource: "pods"}, Object: runtime.RawExtension{Raw: raw}}}
	data, _ := json.Marshal(review)
	var mu sync.Mutex
	allowed := 0
	var wg sync.WaitGroup
	for range 12 {
		wg.Go(func() {
			replica := *s
			r := httptest.NewRequest("POST", "/internal/sandbox/admission/"+p.Namespace+"/webhook-token", bytes.NewReader(data))
			w := httptest.NewRecorder()
			replica.Handler().ServeHTTP(w, r)
			if w.Code != http.StatusOK {
				t.Errorf("%d", w.Code)
				return
			}
			var got admissionv1.AdmissionReview
			if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
				t.Error(err)
				return
			}
			if got.Response.Allowed {
				mu.Lock()
				allowed++
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if allowed != 3 {
		t.Fatalf("allowed %d, want rate 3", allowed)
	}
	w := request(s, "POST", "/internal/sandbox/admission/"+p.Namespace+"/wrong", "", string(data))
	if w.Code != 401 {
		t.Fatal("unauthenticated admission")
	}
}
