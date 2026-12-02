package routing

import (
	"context"
	ai "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/store"
	coord "k8s.io/api/coordination/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sync"
	"testing"
	"time"
)

func endpoint(ns, name, published string) *ai.InferenceEndpoint {
	return &ai.InferenceEndpoint{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}, Spec: ai.InferenceEndpointSpec{Publish: &ai.Publish{Name: published, Visibility: ai.VisibilityPublic}, Revisions: []ai.EndpointRevision{{Name: "a", Weight: 90}, {Name: "b", Weight: 10}, {Name: "shadow", Mirror: true}}, LoRAAdapters: []ai.LoRAAdapter{{Name: "adapter"}}}, Status: ai.InferenceEndpointStatus{State: ai.EndpointReady, Revisions: []ai.RevisionStatus{{Name: "a", ServiceURL: "http://a"}, {Name: "b", ServiceURL: "http://b"}, {Name: "shadow", ServiceURL: "http://shadow"}}}}
}
func TestVisibilityWeightsAndAdapters(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = ai.AddToScheme(scheme)
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(endpoint("tenant-a", "local", "model"), endpoint("provider", "public", "model"), endpoint("tenant-b", "private", "private")).Build()
	r := &Router{Client: cl, ProviderTenant: "provider"}
	pick := int32(0)
	r.Pick = func(n int32) int32 { v := pick % n; pick++; return v }
	k := store.APIKey{Tenant: "tenant-a"}
	count := 0
	for range 1000 {
		v, e := r.Resolve(context.Background(), k, "model")
		if e != nil || v.Endpoint.Namespace != "tenant-a" || len(v.Mirrors) != 1 {
			t.Fatalf("resolve %+v %v", v, e)
		}
		if v.Revision == "b" {
			count++
		}
	}
	if count < 70 || count > 130 {
		t.Fatalf("90/10 split: %d", count)
	}
	for _, model := range []string{"adapter", "tenant-a/local"} {
		v, e := r.Resolve(context.Background(), k, model)
		if e != nil || v.Endpoint.Namespace != "tenant-a" {
			t.Fatal(model, e)
		}
	}
	if _, e := r.Resolve(context.Background(), k, "tenant-b/private"); e == nil {
		t.Fatal("tenant isolation broken")
	}
	k.AllowedModels = []string{"adapter"}
	list, e := r.List(context.Background(), k)
	if e != nil || len(list) != 1 || list[0] != "adapter" {
		t.Fatal(list, e)
	}
	if _, e = r.Resolve(context.Background(), k, "model"); e == nil {
		t.Fatal("key restriction ignored")
	}
}
func TestFiftyColdRequestsOneLease(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = ai.AddToScheme(scheme)
	_ = coord.AddToScheme(scheme)
	ep := endpoint("tenant-a", "cold", "cold")
	ep.Status.State = ai.EndpointIdle
	cl := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(ep).WithObjects(ep).Build()
	a := &Activator{Client: cl, Namespace: "cozy-ai", Replica: "a", Wait: 3 * time.Second, QueueLimit: 60}
	target := Target{Endpoint: *ep, Revision: "a"}
	var wg sync.WaitGroup
	for range 50 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, e := a.Ready(context.Background(), target); e != nil {
				t.Error(e)
			}
		}()
	}
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		var ls coord.LeaseList
		if e := cl.List(context.Background(), &ls); e != nil {
			t.Fatal(e)
		}
		if len(ls.Items) == 1 {
			if ls.Items[0].Name != LeaseName("tenant-a/cold") {
				t.Fatal(ls.Items)
			}
			break
		}
		time.Sleep(time.Millisecond)
	}
	var ls coord.LeaseList
	_ = cl.List(context.Background(), &ls)
	if len(ls.Items) != 1 {
		t.Fatal("expected one activation", len(ls.Items))
	}
	var latest ai.InferenceEndpoint
	_ = cl.Get(context.Background(), client.ObjectKeyFromObject(ep), &latest)
	latest.Status.State = ai.EndpointReady
	if e := cl.Status().Update(context.Background(), &latest); e != nil {
		t.Fatal(e)
	}
	wg.Wait()
}
func TestErrorsAndExternalDeny(t *testing.T) {
	e := endpoint("t", "e", "m")
	for _, reason := range []ai.EndpointFailureReason{ai.ReasonNoCapacity, ai.ReasonQuotaExceeded, ai.ReasonUnapproved, ai.ReasonImagePull, ai.ReasonModelLoad} {
		e.Status.State = ai.EndpointFailed
		e.Status.Reason = reason
		if StateError(*e) == nil {
			t.Fatal(reason)
		}
	}
	r := &Router{AllowedRegions: []string{"eu"}}
	p := External{URL: "https://example.com", Region: "eu", Tenants: []string{"a"}}
	if !r.externalAllowed(p, "a") || r.externalAllowed(p, "b") {
		t.Fatal("external policy")
	}
	p.URL = "http://example.com"
	if r.externalAllowed(p, "a") {
		t.Fatal("insecure external allowed")
	}
}
