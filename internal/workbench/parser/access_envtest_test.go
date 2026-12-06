package parser

import (
	"context"
	"os"
	"testing"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	nodev1 "k8s.io/api/node/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/tym83/cozyai/internal/workload"
)

// API server processes run only in CI or the workshop builder, never on the Mac.
func TestParserAccessEnvtest(t *testing.T) {
	if os.Getenv("COZYAI_WORKBENCH_ENVTEST") != "1" {
		t.Skip("set COZYAI_WORKBENCH_ENVTEST=1 in CI")
	}
	environment := &envtest.Environment{DownloadBinaryAssets: true, DownloadBinaryAssetsVersion: "1.35.0"}
	cfg, err := environment.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := environment.Stop(); err != nil {
			t.Error(err)
		}
	})
	admin, err := client.New(cfg, client.Options{Scheme: clientgoscheme.Scheme})
	if err != nil {
		t.Fatal(err)
	}
	c := reservationConfig()
	if err := admin.Create(t.Context(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: c.Tenant}}); err != nil {
		t.Fatal(err)
	}
	testRequestAdmission(t, cfg, admin)
	if err := admin.Create(t.Context(), &nodev1.RuntimeClass{ObjectMeta: metav1.ObjectMeta{Name: c.RuntimeClass}, Handler: "runsc"}); err != nil {
		t.Fatal(err)
	}
	resolver := workload.NewFake()
	resolver.Add(c.Tenant, workload.KindAppCluster, admin)
	runner := Runner{Resolver: resolver}
	name, err := runner.Prepare(t.Context(), c)
	if err != nil {
		t.Fatal(err)
	}
	var namespace corev1.Namespace
	if err := admin.Get(t.Context(), client.ObjectKey{Name: name}, &namespace); err != nil {
		t.Fatal(err)
	}
	grant := AccessGrant{Client: admin, Config: c, NamespaceUID: namespace.UID, WorkerServiceAccount: "ingestion"}
	user, err := environment.AddUser(envtest.User{Name: "system:serviceaccount:" + c.Tenant + ":ingestion"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	worker, err := kubernetes.NewForConfig(user.Config())
	if err != nil {
		t.Fatal(err)
	}
	exec := authorizationv1.ResourceAttributes{Namespace: name, Verb: createVerb, Resource: "pods", Subresource: "exec", Name: "stage"}
	awaitAccessDecision(t, worker, exec, false)
	if err := grant.Grant(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := grant.GrantInspection(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, attributes := range []authorizationv1.ResourceAttributes{
		exec,
		{Namespace: name, Verb: getVerb, Resource: "pods", Name: "result"},
		{Namespace: name, Verb: getVerb, Group: "batch", Resource: "jobs", Name: "parse"},
		{Namespace: name, Verb: getVerb, Resource: "persistentvolumeclaims", Name: inputVolumeName},
		{Verb: getVerb, Resource: "namespaces", Name: name},
		{Verb: getVerb, Group: "node.k8s.io", Resource: "runtimeclasses", Name: c.RuntimeClass},
	} {
		awaitAccessDecision(t, worker, attributes, true)
	}
	for _, attributes := range []authorizationv1.ResourceAttributes{
		{Namespace: c.Tenant, Verb: getVerb, Resource: "pods", Name: "stage"},
		{Namespace: name, Verb: "list", Resource: "pods"},
		{Namespace: name, Verb: getVerb, Resource: "pods", Subresource: "log", Name: "stage"},
		{Namespace: name, Verb: createVerb, Resource: "pods", Subresource: "exec", Name: "parse-worker"},
		{Namespace: name, Verb: getVerb, Resource: "secrets", Name: "credentials"},
		{Namespace: name, Verb: createVerb, Group: "networking.k8s.io", Resource: "networkpolicies"},
		{Namespace: name, Verb: createVerb, Group: "rbac.authorization.k8s.io", Resource: "rolebindings"},
		{Verb: "list", Resource: "namespaces"},
		{Verb: getVerb, Resource: "namespaces", Name: c.Tenant},
		{Verb: getVerb, Group: "node.k8s.io", Resource: "runtimeclasses", Name: "other"},
	} {
		awaitAccessDecision(t, worker, attributes, false)
	}
	if err := grant.Revoke(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := grant.RevokeInspection(t.Context()); err != nil {
		t.Fatal(err)
	}
	awaitAccessDecision(t, worker, exec, false)
	awaitAccessDecision(t, worker, authorizationv1.ResourceAttributes{Verb: getVerb, Resource: "namespaces", Name: name}, false)
	// Retire the earlier direct-mode Role before exercising the narrower broker
	// mode. Production retires the entire old attempt on template-version change.
	if err := admin.Delete(t.Context(), &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: accessName, Namespace: name}}); err != nil {
		t.Fatal(err)
	}
	if err := ensureSession(t.Context(), admin, c, namespace.UID); err != nil {
		t.Fatal(err)
	}
	grant.Session = true
	if err := grant.Grant(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, verb := range []string{"create", "update", "patch", "delete", "list"} {
		awaitAccessDecision(t, worker, authorizationv1.ResourceAttributes{Namespace: name, Verb: verb, Resource: "pods", Name: SessionName}, false)
	}
	awaitAccessDecision(t, worker, authorizationv1.ResourceAttributes{Namespace: name, Verb: createVerb, Group: "batch", Resource: "jobs", Name: "parse"}, false)
	awaitAccessDecision(t, worker, authorizationv1.ResourceAttributes{Namespace: name, Verb: getVerb, Resource: "pods", Name: SessionName}, true)
	sessionExec := authorizationv1.ResourceAttributes{Namespace: name, Verb: createVerb, Resource: "pods", Subresource: "exec", Name: SessionName}
	awaitAccessDecision(t, worker, sessionExec, true)
	awaitAccessDecision(t, worker, exec, false)
	if err := grant.Revoke(t.Context()); err != nil {
		t.Fatal(err)
	}
	awaitAccessDecision(t, worker, sessionExec, false)
}

func awaitAccessDecision(t *testing.T, cl *kubernetes.Clientset, attributes authorizationv1.ResourceAttributes, allowed bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	err := waitAccess(ctx, func() (bool, error) {
		decision, err := cl.AuthorizationV1().SelfSubjectAccessReviews().Create(ctx, &authorizationv1.SelfSubjectAccessReview{Spec: authorizationv1.SelfSubjectAccessReviewSpec{ResourceAttributes: &attributes}}, metav1.CreateOptions{})
		if err != nil {
			return false, err
		}
		return decision.Status.Allowed == allowed, nil
	})
	if err != nil {
		t.Fatalf("RBAC %s %s/%s namespace %s name %s: expected allowed=%t: %v", attributes.Verb, attributes.Resource, attributes.Subresource, attributes.Namespace, attributes.Name, allowed, err)
	}
}
