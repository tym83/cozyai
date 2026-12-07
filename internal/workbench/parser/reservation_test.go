package parser

import (
	"context"
	"errors"
	"testing"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func reservationConfig() Config {
	c := fixture()
	c.Attempt = "1c845b63-4f37-4f8f-bbb0-2ed636ad47b4"
	return c
}

func TestParserRequestContainsOnlyBoundedMetadata(t *testing.T) {
	c := reservationConfig()
	for slot := range 2 {
		request, err := AccessRequest(c, slot)
		if err != nil {
			t.Fatal(err)
		}
		if request.Namespace != c.Tenant || request.Name != AccessRequestNames(c.KnowledgeUID)[slot] || *request.Spec.LeaseDurationSeconds != 600 || len(request.Annotations) != 1 || len(request.Finalizers) != 0 {
			t.Fatal("invalid reservation contract")
		}
	}
	if _, err := AccessRequest(c, 2); err == nil {
		t.Fatal("unbounded slot accepted")
	}
	original := AccessTemplateDigest(c)
	c.Attempt = "52ec6b65-aab7-4878-9f74-1519a9800d42"
	c.Format = "pdf"
	c.InputSHA256 = "private document fingerprint"
	if AccessTemplateDigest(c) != original {
		t.Fatal("document identity entered provider template")
	}
	c.EncryptedStorageClass = "other"
	if AccessTemplateDigest(c) == original {
		t.Fatal("storage change did not invalidate template")
	}
}

func reservationClient(t *testing.T) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := coordinationv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return fake.NewClientBuilder().WithScheme(scheme).Build()
}

func TestParserReservationReadinessBindsRequestAndNamespaceUID(t *testing.T) {
	for _, mode := range []string{"ready", "pending", "request-uid", "namespace-uid", "template", "finalizer", "holder"} {
		t.Run(mode, func(t *testing.T) {
			c := reservationConfig()
			cl := reservationClient(t)
			request, err := AccessRequest(c, 0)
			if err != nil {
				t.Fatal(err)
			}
			request.UID = "request-uid"
			request.Finalizers = []string{RequestFinalizer}
			request.Annotations[NamespaceUIDAnnotation] = "namespace-uid"
			plan, err := Build(c)
			if err != nil {
				t.Fatal(err)
			}
			plan.Namespace.UID = "namespace-uid"
			handle := &Reservation{request: client.ObjectKeyFromObject(request), uid: request.UID, client: cl}
			switch mode {
			case "pending":
				delete(request.Annotations, NamespaceUIDAnnotation)
			case "request-uid":
				request.UID = "replacement"
			case "namespace-uid":
				plan.Namespace.UID = "replacement"
			case "template":
				request.Annotations[RequestTemplateAnnotation] = "other"
			case "finalizer":
				request.Finalizers = nil
			case "holder":
				request.Spec.HolderIdentity = new("other")
			}
			if err := cl.Create(t.Context(), request); err != nil {
				t.Fatal(err)
			}
			if err := cl.Create(t.Context(), plan.Namespace); err != nil {
				t.Fatal(err)
			}
			ready, err := handle.ready(t.Context(), c)
			switch mode {
			case "ready":
				if err != nil || !ready || handle.Namespace.UID != plan.Namespace.UID {
					t.Fatal("valid reservation rejected", err)
				}
			case "pending":
				if err != nil || ready {
					t.Fatal("pending reservation accepted", err)
				}
			default:
				if err == nil || ready {
					t.Fatal("changed reservation accepted")
				}
			}
		})
	}
}

func TestParserReservationReleaseDoesNotDeleteReusedSlot(t *testing.T) {
	cl := reservationClient(t)
	c := reservationConfig()
	request, err := AccessRequest(c, 0)
	if err != nil {
		t.Fatal(err)
	}
	request.UID = "new-request"
	if err := cl.Create(t.Context(), request); err != nil {
		t.Fatal(err)
	}
	handle := &Reservation{request: client.ObjectKeyFromObject(request), uid: "old-request", client: cl}
	if err := handle.Release(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := cl.Get(t.Context(), handle.request, &coordinationv1.Lease{}); err != nil {
		t.Fatal("new request deleted", err)
	}
	handle.uid = request.UID
	if err := handle.Release(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := handle.Release(t.Context()); err != nil {
		t.Fatal("release not idempotent", err)
	}
}

type reservationUIDClient struct{ client.Client }

func (c reservationUIDClient) Create(ctx context.Context, obj client.Object, options ...client.CreateOption) error {
	obj.SetUID("server-request-uid")
	return c.Client.Create(ctx, obj, options...)
}

func TestParserReservationSlotsAndCancellation(t *testing.T) {
	cl := reservationUIDClient{Client: reservationClient(t)}
	c := reservationConfig()
	access := LeaseAccess{Client: cl}
	for range 2 {
		if _, err := access.claim(t.Context(), c); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := access.claim(t.Context(), c); err == nil {
		t.Fatal("occupied slots adopted")
	}
	// Releasing one slot permits a new request; cancelling before readiness rolls
	// back only that new request, preserving the other occupied slot.
	names := AccessRequestNames(c.KnowledgeUID)
	if err := cl.Delete(t.Context(), &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Name: names[0], Namespace: c.Tenant}}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := access.Reserve(ctx, c); !errors.Is(err, context.Canceled) {
		t.Fatal("cancelled reservation did not stop", err)
	}
	var pending coordinationv1.LeaseList
	if err := cl.List(t.Context(), &pending); err != nil {
		t.Fatal(err)
	}
	if len(pending.Items) != 1 || pending.Items[0].Name != names[1] {
		t.Fatal("cancellation affected another slot")
	}
}
