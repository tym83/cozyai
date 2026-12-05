package podaccess

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"testing"

	"golang.org/x/crypto/ssh"
	authn "k8s.io/api/authentication/v1"
	authz "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ktesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	cfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/workload"
)

func signer(t *testing.T) ssh.Signer {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestTenantIdentity(t *testing.T) {
	c := fake.NewClientset()
	var reviews int
	c.PrependReactor("create", "tokenreviews", func(a ktesting.Action) (bool, runtime.Object, error) {
		tr := a.(ktesting.CreateAction).GetObject().(*authn.TokenReview)
		return true, &authn.TokenReview{Status: authn.TokenReviewStatus{Authenticated: tr.Spec.Token == "tenant-a-token", User: authn.UserInfo{Username: "alice", Groups: []string{"tenant-a"}}}}, nil
	})
	c.PrependReactor("create", "subjectaccessreviews", func(a ktesting.Action) (bool, runtime.Object, error) {
		reviews++
		sar := a.(ktesting.CreateAction).GetObject().(*authz.SubjectAccessReview)
		r := sar.Spec.ResourceAttributes
		if sar.Spec.User != "alice" || r.Verb != "create" || r.Resource != "gpupods" || r.Subresource != "exec" || r.Name != "demo" {
			t.Fatal(sar.Spec)
		}
		return true, &authz.SubjectAccessReview{Status: authz.SubjectAccessReviewStatus{Allowed: r.Namespace == "tenant-a"}}, nil
	})
	k := KubernetesIdentity{Client: c}
	for _, tc := range []struct {
		token, tenant string
		ok            bool
	}{{"tenant-a-token", "tenant-a", true}, {"tenant-a-token", "tenant-b", false}, {"bad", "tenant-a", false}, {"", "tenant-a", false}} {
		user, err := k.Authorize(context.Background(), tc.token, tc.tenant, "demo")
		if (err == nil) != tc.ok {
			t.Fatal(tc, err)
		}
		if tc.ok && user != "alice" {
			t.Fatal(user)
		}
	}
	if reviews != 2 {
		t.Fatal("unauthenticated user reached authorization", reviews)
	}
}

func TestTargetIsolationAndRevocation(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	_ = api.AddToScheme(scheme)
	_ = clientgoscheme.AddToScheme(scheme)
	key := signer(t)
	uid := "12345678-1234-1234-1234-123456789abc"
	p := &api.GPUPod{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-a", Name: "demo", UID: types.UID(uid)}, Spec: api.GPUPodSpec{SSHPublicKeys: []string{string(ssh.MarshalAuthorizedKey(key.PublicKey()))}}, Status: api.GPUPodStatus{Phase: api.GPUPodRunning, PodName: "gpupod-" + uid, Workload: api.WorkloadRef{Cluster: "tenant-a/fake", Namespace: "tenant-a"}, Endpoints: []api.PortEndpoint{{Port: 9000, URL: "tls://" + uid + "-9000.tcp.example:443"}}}}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-a", Name: p.Status.PodName, UID: "pod-uid", Labels: map[string]string{api.LabelManaged: "true", api.LabelTenant: "tenant-a", "ai.aenix.io/gpupod-uid": uid}}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "workload"}}}, Status: corev1.PodStatus{Phase: corev1.PodRunning}}
	mgmt := cfake.NewClientBuilder().WithScheme(scheme).WithObjects(p).Build()
	remote := cfake.NewClientBuilder().WithScheme(scheme).WithObjects(pod).Build()
	resolver := workload.NewFake()
	resolver.Add("tenant-a", workload.KindComputePlane, remote)
	k := KubernetesTargets{Management: mgmt, Resolver: resolver}
	if _, err := k.Key(ctx, "tenant-a", "demo", key.PublicKey()); err != nil {
		t.Fatal(err)
	}
	if _, err := k.Key(ctx, "tenant-b", "demo", key.PublicKey()); err == nil {
		t.Fatal("cross tenant SSH")
	}
	if _, err := k.Key(ctx, "tenant-a", "demo", signer(t).PublicKey()); err == nil {
		t.Fatal("wrong SSH key")
	}
	if _, err := k.TCP(ctx, uid, 9000); err != nil {
		t.Fatal(err)
	}
	if _, err := k.TCP(ctx, uid, 22); err == nil {
		t.Fatal("undeclared TCP port")
	}
	var current api.GPUPod
	_ = mgmt.Get(ctx, client.ObjectKeyFromObject(p), &current)
	current.Spec.Suspended = true
	_ = mgmt.Update(ctx, &current)
	if _, err := k.Get(ctx, "tenant-a", "demo"); err == nil {
		t.Fatal("suspended pod accessible")
	}
}

func TestRouting(t *testing.T) {
	uid := "12345678-1234-1234-1234-123456789abc"
	for _, tc := range []struct {
		sni string
		ok  bool
	}{{uid + "-9000.tcp.example", true}, {uid + "-9000.attacker.example", false}, {uid + "-0.tcp.example", false}, {"localhost-22.tcp.example", false}, {uid + "-65536.tcp.example", false}} {
		_, _, err := TCPRoute(tc.sni, "tcp.example")
		if (err == nil) != tc.ok {
			t.Fatal(tc, err)
		}
	}
}
