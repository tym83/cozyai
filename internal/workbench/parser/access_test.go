package parser

import (
	"context"
	"errors"
	"testing"

	nodev1 "k8s.io/api/node/v1"

	"github.com/tym83/cozyai/internal/workload"

	corev1 "k8s.io/api/core/v1"
	netv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

type grantTestClient struct {
	client.Client
	mutate         string
	namespaceReads int
}

func (c *grantTestClient) Create(ctx context.Context, obj client.Object, options ...client.CreateOption) error {
	switch value := obj.(type) {
	case *rbacv1.Role:
		value.UID = "role-uid"
		if c.mutate == "role" {
			value.Rules = append(value.Rules, rbacv1.PolicyRule{APIGroups: []string{"*"}, Resources: []string{"*"}, Verbs: []string{"*"}})
		}
	case *rbacv1.RoleBinding:
		value.UID = "binding-uid"
		if c.mutate == "binding" {
			value.Subjects = append(value.Subjects, rbacv1.Subject{Kind: "Group", Name: "everyone"})
		}
		if c.mutate == "session" {
			var pod corev1.Pod
			if err := c.Client.Get(ctx, client.ObjectKey{Namespace: value.Namespace, Name: SessionName}, &pod); err != nil {
				return err
			}
			pod.Spec.Containers[0].Image = "untrusted:latest"
			if err := c.Update(ctx, &pod); err != nil {
				return err
			}
		}
	}
	return c.Client.Create(ctx, obj, options...)
}

func (c *grantTestClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, options ...client.GetOption) error {
	if _, ok := obj.(*corev1.Namespace); ok {
		c.namespaceReads++
		if c.mutate == "late-read" && c.namespaceReads == 4 {
			return errors.New("namespace API unavailable")
		}
	}
	return c.Client.Get(ctx, key, obj, options...)
}

func accessFixture(t *testing.T) (AccessGrant, *grantTestClient, Plan) {
	t.Helper()
	config := fixture()
	plan, err := Build(config)
	if err != nil {
		t.Fatal(err)
	}
	plan.Namespace.UID = "namespace-uid"
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, netv1.AddToScheme, rbacv1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	objects := append([]client.Object{plan.Namespace}, plan.Prepare...)
	cl := &grantTestClient{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()}
	return AccessGrant{Client: cl, Config: config, NamespaceUID: plan.Namespace.UID, WorkerServiceAccount: "ingestion"}, cl, plan
}

func TestParserAccessIsNamespacedAndRevocable(t *testing.T) {
	grant, cl, plan := accessFixture(t)
	for range 2 {
		if err := grant.Grant(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	_, role, binding, err := grant.plan()
	if err != nil {
		t.Fatal(err)
	}
	if err := cl.Get(t.Context(), client.ObjectKeyFromObject(binding), binding); err != nil {
		t.Fatal(err)
	}
	if binding.RoleRef.Kind != "Role" || len(binding.Subjects) != 1 || binding.Subjects[0].Namespace != grant.Config.Tenant || binding.Namespace != plan.Namespace.Name {
		t.Fatal("access escaped parser namespace")
	}
	for _, rule := range role.Rules {
		for _, resource := range rule.Resources {
			switch resource {
			case "pods", "pods/exec", "jobs", "persistentvolumeclaims", "serviceaccounts", "networkpolicies":
			default:
				t.Fatalf("unexpected resource %s", resource)
			}
		}
		for _, verb := range rule.Verbs {
			if verb == "*" || verb == "update" || verb == "patch" || verb == "bind" || verb == "escalate" {
				t.Fatalf("unexpected verb %s", verb)
			}
		}
	}
	if err := grant.Revoke(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := grant.Revoke(t.Context()); err != nil {
		t.Fatal("revocation not idempotent", err)
	}
	if err := cl.Get(t.Context(), client.ObjectKeyFromObject(plan.Namespace), &corev1.Namespace{}); err != nil {
		t.Fatal("revocation deleted namespace", err)
	}
	var bindings rbacv1.RoleBindingList
	if err := cl.List(t.Context(), &bindings); err != nil {
		t.Fatal(err)
	}
	if len(bindings.Items) != 0 {
		t.Fatal("binding survived revocation")
	}
}

func TestParserGrantRejectsNamespaceAndIsolationDrift(t *testing.T) {
	for _, mode := range []string{"uid", "tenant", "attempt", "pod-security", "policy", "missing-volume"} {
		t.Run(mode, func(t *testing.T) {
			grant, cl, plan := accessFixture(t)
			switch mode {
			case "uid":
				grant.NamespaceUID = types.UID("replacement")
			case "tenant":
				grant.Config.Tenant = "another-tenant"
			case "attempt":
				grant.Config.Attempt = "another-attempt"
			case "pod-security":
				plan.Namespace.Labels["pod-security.kubernetes.io/enforce"] = "baseline"
				if err := cl.Update(t.Context(), plan.Namespace); err != nil {
					t.Fatal(err)
				}
			case "policy":
				policy := plan.Prepare[0].(*netv1.NetworkPolicy)
				policy.Spec.Egress = []netv1.NetworkPolicyEgressRule{{}}
				if err := cl.Update(t.Context(), policy); err != nil {
					t.Fatal(err)
				}
			case "missing-volume":
				if err := cl.Delete(t.Context(), plan.Prepare[2]); err != nil {
					t.Fatal(err)
				}
			}
			if err := grant.Grant(t.Context()); err == nil {
				t.Fatal("unsafe namespace received access")
			}
			var bindings rbacv1.RoleBindingList
			if err := cl.List(t.Context(), &bindings); err != nil {
				t.Fatal(err)
			}
			if len(bindings.Items) != 0 {
				t.Fatal("failed grant left access")
			}
		})
	}
}

func TestParserGrantRejectsAdmissionMutation(t *testing.T) {
	for _, mode := range []string{"role", "binding", "late-read"} {
		t.Run(mode, func(t *testing.T) {
			grant, cl, _ := accessFixture(t)
			cl.mutate = mode
			if err := grant.Grant(t.Context()); err == nil {
				t.Fatal("mutated or unverifiable grant accepted")
			}
			var bindings rbacv1.RoleBindingList
			if err := cl.List(t.Context(), &bindings); err != nil {
				t.Fatal(err)
			}
			if len(bindings.Items) != 0 {
				t.Fatal("failed grant retained access")
			}
		})
	}
}

func TestParserGrantDoesNotAdoptForeignRBAC(t *testing.T) {
	grant, cl, _ := accessFixture(t)
	_, role, binding, err := grant.plan()
	if err != nil {
		t.Fatal(err)
	}
	binding.OwnerReferences = nil
	if err := cl.Create(t.Context(), role); err != nil {
		t.Fatal(err)
	}
	if err := cl.Create(t.Context(), binding); err != nil {
		t.Fatal(err)
	}
	if err := grant.Grant(t.Context()); err == nil {
		t.Fatal("foreign binding adopted")
	}
	if err := grant.Revoke(t.Context()); err == nil {
		t.Fatal("foreign binding revoked")
	}
	if err := cl.Get(t.Context(), client.ObjectKeyFromObject(binding), &rbacv1.RoleBinding{}); err != nil {
		t.Fatal("foreign binding removed", err)
	}
}

type readOnlyPreparation struct{ client.Client }

func (c readOnlyPreparation) Create(ctx context.Context, obj client.Object, options ...client.CreateOption) error {
	switch obj.(type) {
	case *corev1.Namespace, *corev1.ServiceAccount, *corev1.PersistentVolumeClaim, *netv1.NetworkPolicy:
		return errors.New("worker cannot provision isolation resources")
	}
	return c.Client.Create(ctx, obj, options...)
}

func TestRunnerUsesPreprovisionedIsolationWithoutWriteAccess(t *testing.T) {
	grant, cl, plan := accessFixture(t)
	if err := nodev1.AddToScheme(cl.Scheme()); err != nil {
		t.Fatal(err)
	}
	runtimeClass := &nodev1.RuntimeClass{Handler: "runsc"}
	runtimeClass.Name = grant.Config.RuntimeClass
	if err := cl.Create(t.Context(), runtimeClass); err != nil {
		t.Fatal(err)
	}
	resolver := workload.NewFake()
	resolver.Add(grant.Config.Tenant, workload.KindAppCluster, readOnlyPreparation{Client: cl})
	runner := Runner{Resolver: resolver}
	name, err := runner.Prepare(t.Context(), grant.Config)
	if err != nil || name != plan.Namespace.Name {
		t.Fatal("preprovisioned attempt required write access", err)
	}
	if err := runner.ValidateIsolation(t.Context(), grant.Config); err != nil {
		t.Fatal(err)
	}
	if err := cl.Delete(t.Context(), plan.Prepare[2]); err != nil {
		t.Fatal(err)
	}
	if _, err := runner.Prepare(t.Context(), grant.Config); err == nil {
		t.Fatal("worker repaired missing isolation without authority")
	}
}

func TestSessionGrantRollsBackAfterPodMutation(t *testing.T) {
	grant, cl, plan := accessFixture(t)
	grant.Session = true
	pod, err := SessionPod(grant.Config, grant.NamespaceUID)
	if err != nil {
		t.Fatal(err)
	}
	pod.UID = "session-uid"
	if err := cl.Create(t.Context(), pod); err != nil {
		t.Fatal(err)
	}
	cl.mutate = "session"
	if err := grant.Grant(t.Context()); err == nil {
		t.Fatal("session mutation during grant was accepted")
	}
	var binding rbacv1.RoleBinding
	if err := cl.Get(t.Context(), client.ObjectKey{Namespace: plan.Namespace.Name, Name: accessName}, &binding); !apierrors.IsNotFound(err) {
		t.Fatalf("mutated session retained exec permission: %v", err)
	}
}
