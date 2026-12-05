package parser

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	batchv1 "k8s.io/api/batch/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	netv1 "k8s.io/api/networking/v1"
	nodev1 "k8s.io/api/node/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/tym83/cozyai/internal/workload"
)

type brokerAPIClient struct {
	client.Client
	now time.Time
}

func (c brokerAPIClient) Create(ctx context.Context, obj client.Object, options ...client.CreateOption) error {
	if obj.GetUID() == "" {
		obj.SetUID(types.UID(uuid.NewString()))
	}
	if obj.GetCreationTimestamp().Time.IsZero() {
		obj.SetCreationTimestamp(metav1.NewTime(c.now))
	}
	return c.Client.Create(ctx, obj, options...)
}

func brokerFixture(t *testing.T) (Broker, client.Client, *coordinationv1.Lease, time.Time) {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, coordinationv1.AddToScheme, nodev1.AddToScheme, netv1.AddToScheme, rbacv1.AddToScheme, batchv1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UTC()
	cl := brokerAPIClient{Client: fake.NewClientBuilder().WithScheme(scheme).Build(), now: now}
	config := reservationConfig()
	runtimeClass := &nodev1.RuntimeClass{ObjectMeta: metav1.ObjectMeta{Name: config.RuntimeClass}, Handler: "runsc"}
	if err := cl.Create(t.Context(), runtimeClass); err != nil {
		t.Fatal(err)
	}
	request, err := AccessRequest(config, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := cl.Create(t.Context(), request); err != nil {
		t.Fatal(err)
	}
	resolver := workload.NewFake()
	resolver.Add(config.Tenant, workload.KindAppCluster, cl)
	return Broker{Resolver: resolver, Config: config, WorkerServiceAccount: "ingestion"}, cl, request, now
}

func allocateBrokerFixture(t *testing.T, b Broker, cl client.Client, request *coordinationv1.Lease, now time.Time) {
	t.Helper()
	for range 2 {
		if err := b.Sync(t.Context(), now, BrokerActive); err != nil {
			t.Fatal(err)
		}
	}
	if err := cl.Get(t.Context(), client.ObjectKeyFromObject(request), request); err != nil {
		t.Fatal(err)
	}
	if request.Annotations[NamespaceUIDAnnotation] == "" || !slices.Contains(request.Finalizers, RequestFinalizer) {
		t.Fatal("allocation was not published safely")
	}
}

func TestBrokerAllocationAndDeletion(t *testing.T) {
	b, cl, request, now := brokerFixture(t)
	allocateBrokerFixture(t, b, cl, request, now)
	if err := b.Sync(t.Context(), now, BrokerActive); err != nil {
		t.Fatal("allocation not idempotent", err)
	}
	handle := &Reservation{request: client.ObjectKeyFromObject(request), uid: request.UID, client: cl}
	if ready, err := handle.ready(t.Context(), b.Config); err != nil || !ready {
		t.Fatal("worker could not observe allocation", err)
	}
	var roles rbacv1.ClusterRoleList
	if err := cl.List(t.Context(), &roles); err != nil {
		t.Fatal(err)
	}
	if len(roles.Items) != 1 {
		t.Fatal("unexpected inspection grants")
	}
	rules := roles.Items[0].Rules
	if len(rules) != 2 || len(rules[0].ResourceNames) != 1 || rules[0].ResourceNames[0] != handle.Namespace.Name || len(rules[1].ResourceNames) != 1 || rules[1].ResourceNames[0] != b.Config.RuntimeClass {
		t.Fatal("inspection escaped exact resources")
	}
	for _, rule := range rules {
		if len(rule.Verbs) != 1 || rule.Verbs[0] != getVerb {
			t.Fatal("inspection grants mutation or listing")
		}
	}
	if err := cl.Delete(t.Context(), request); err != nil {
		t.Fatal(err)
	}
	if err := b.Sync(t.Context(), now, BrokerActive); err != nil {
		t.Fatal(err)
	}
	// Request remains until a subsequent API read confirms namespace deletion.
	if err := cl.Get(t.Context(), handle.request, &coordinationv1.Lease{}); err != nil {
		t.Fatal("request disappeared before cleanup confirmation", err)
	}
	if err := b.Sync(t.Context(), now, BrokerActive); err != nil {
		t.Fatal(err)
	}
	if err := cl.Get(t.Context(), handle.request, &coordinationv1.Lease{}); !apierrors.IsNotFound(err) {
		t.Fatal("request finalizer not completed", err)
	}
	var bindings rbacv1.RoleBindingList
	var inspection rbacv1.ClusterRoleBindingList
	if err := cl.List(t.Context(), &bindings); err != nil {
		t.Fatal(err)
	}
	if err := cl.List(t.Context(), &inspection); err != nil {
		t.Fatal(err)
	}
	if len(bindings.Items) != 0 || len(inspection.Items) != 0 {
		t.Fatal("access survived cleanup")
	}
}

func TestBrokerExpiresAndWithdrawsAllocations(t *testing.T) {
	for _, mode := range []string{"expiry", "template", "stop", "pod-security"} {
		t.Run(mode, func(t *testing.T) {
			b, cl, request, now := brokerFixture(t)
			allocateBrokerFixture(t, b, cl, request, now)
			brokerMode := BrokerActive
			if mode == "stop" || mode == "pod-security" {
				brokerMode = BrokerStopping
			}
			switch mode {
			case "expiry":
				now = now.Add(601 * time.Second)
			case "template":
				b.Config.EncryptedStorageClass = "replacement"
			case "pod-security":
				plan, err := Build(b.Config)
				if err != nil {
					t.Fatal(err)
				}
				var namespace corev1.Namespace
				if err := cl.Get(t.Context(), client.ObjectKeyFromObject(plan.Namespace), &namespace); err != nil {
					t.Fatal(err)
				}
				namespace.Labels["pod-security.kubernetes.io/enforce"] = "baseline"
				if err := cl.Update(t.Context(), &namespace); err != nil {
					t.Fatal(err)
				}
			}
			for range 2 {
				if err := b.Sync(t.Context(), now, brokerMode); err != nil {
					t.Fatal(err)
				}
			}
			if err := cl.Get(t.Context(), client.ObjectKeyFromObject(request), &coordinationv1.Lease{}); !apierrors.IsNotFound(err) {
				t.Fatal("withdrawn request survived", err)
			}
		})
	}
}

func TestBrokerRefusesForeignNamespaceAndComputePlane(t *testing.T) {
	b, cl, _, now := brokerFixture(t)
	plan, err := Build(b.Config)
	if err != nil {
		t.Fatal(err)
	}
	plan.Namespace.Annotations = map[string]string{requestUIDAnnotation: "another-request"}
	if err := cl.Create(t.Context(), plan.Namespace); err != nil {
		t.Fatal(err)
	}
	if err := b.Sync(t.Context(), now, BrokerActive); err != nil {
		t.Fatal(err)
	}
	if err := b.Sync(t.Context(), now, BrokerActive); err == nil {
		t.Fatal("foreign namespace adopted")
	}
	if err := b.Sync(t.Context(), now, BrokerStopping); err == nil {
		t.Fatal("foreign namespace deleted")
	}
	if err := cl.Get(t.Context(), client.ObjectKeyFromObject(plan.Namespace), &corev1.Namespace{}); err != nil {
		t.Fatal("foreign namespace disappeared", err)
	}
	resolver := workload.NewFake()
	resolver.Add(b.Config.Tenant, workload.KindComputePlane, cl)
	b.Resolver = resolver
	if err := b.Sync(t.Context(), now, BrokerActive); err == nil {
		t.Fatal("broker ran in compute plane")
	}
}

func TestBrokerInvalidSlotDoesNotBlockSiblingCleanup(t *testing.T) {
	b, cl, first, now := brokerFixture(t)
	if err := cl.Delete(t.Context(), first); err != nil {
		t.Fatal(err)
	}
	request, err := AccessRequest(b.Config, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := cl.Create(t.Context(), request); err != nil {
		t.Fatal(err)
	}
	allocateBrokerFixture(t, b, cl, request, now)
	first.UID = ""
	first.ResourceVersion = ""
	first.Spec.HolderIdentity = new("invalid-attempt")
	if err := cl.Create(t.Context(), first); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := b.Sync(t.Context(), now, BrokerStopping); err == nil {
			t.Fatal("invalid request was not reported")
		}
	}
	if err := cl.Get(t.Context(), client.ObjectKeyFromObject(request), &coordinationv1.Lease{}); !apierrors.IsNotFound(err) {
		t.Fatal("invalid sibling blocked cleanup", err)
	}
}

func TestBrokerGrantsOnlyControllerCreatedSession(t *testing.T) {
	b, cl, request, now := brokerFixture(t)
	allocateBrokerFixture(t, b, cl, request, now)
	plan, err := Build(b.Config)
	if err != nil {
		t.Fatal(err)
	}
	var role rbacv1.Role
	if err := cl.Get(t.Context(), client.ObjectKey{Namespace: plan.Namespace.Name, Name: accessName}, &role); err != nil {
		t.Fatal(err)
	}
	for _, rule := range role.Rules {
		for _, resource := range rule.Resources {
			if resource == "jobs" {
				t.Fatal("worker received Job access")
			}
			if resource == "pods" && (!slices.Equal(rule.Verbs, []string{getVerb}) || !slices.Equal(rule.ResourceNames, []string{SessionName})) {
				t.Fatal("worker received Pod mutation rights")
			}
			if resource == "pods/exec" && !slices.Equal(rule.ResourceNames, []string{SessionName}) {
				t.Fatal("worker can exec another Pod")
			}
		}
	}
	var pod corev1.Pod
	if err := cl.Get(t.Context(), client.ObjectKey{Namespace: plan.Namespace.Name, Name: SessionName}, &pod); err != nil {
		t.Fatal("controller did not create session", err)
	}
}
