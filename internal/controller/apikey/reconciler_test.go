package apikey

import (
	"bytes"
	"context"
	"errors"
	"testing"

	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	ai "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/keymaterial"
	gwtest "github.com/tym83/cozyai/internal/store/storetest"
	"github.com/tym83/cozyai/internal/workload"
)

func TestIssueRotateExternalAndWorkload(t *testing.T) {
	for _, mode := range []string{"management", "workload", "external"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			scheme := runtime.NewScheme()
			_ = ai.AddToScheme(scheme)
			_ = core.AddToScheme(scheme)
			obj := &ai.APIKey{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-a", Name: "key", UID: types.UID("uid")}, Spec: ai.APIKeySpec{Owner: ai.APIKeyOwner{Kind: "user", Name: "alice"}, SecretTarget: &ai.SecretTarget{Name: "material", Cluster: mode}}}
			if mode == "external" {
				obj.Spec.SecretTarget = nil
				obj.Spec.ExternalSecretRef = &ai.ExternalSecretRef{Name: "material", Key: "OPENAI_API_KEY"}
			}
			cl := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(obj).WithObjects(obj).Build()
			target := client.Client(cl)
			resolver := workload.NewFake()
			if mode == "workload" {
				target = fake.NewClientBuilder().WithScheme(scheme).Build()
				resolver.Add("tenant-a", workload.KindComputePlane, target)
			}
			if mode == "external" {
				if err := target.Create(ctx, &core.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-a", Name: "material"}, Data: map[string][]byte{"OPENAI_API_KEY": []byte("external-material")}}); err != nil {
					t.Fatal(err)
				}
			}
			ring, _ := keymaterial.NewKeyring("1", map[string][]byte{"1": bytes.Repeat([]byte("x"), 32)})
			st := gwtest.NewAPIKeys()
			r := &Reconciler{Client: cl, Store: st, Ring: ring, Resolver: resolver}
			req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(obj)}
			reconcile := func() {
				t.Helper()
				if _, err := r.Reconcile(ctx, req); err != nil {
					t.Fatal(err)
				}
			}
			reconcile()
			var secret core.Secret
			key := types.NamespacedName{Namespace: "tenant-a", Name: "material"}
			if err := target.Get(ctx, key, &secret); err != nil {
				t.Fatal(err)
			}
			old := string(secret.Data["OPENAI_API_KEY"])
			reconcile()
			var again core.Secret
			_ = target.Get(ctx, key, &again)
			if string(again.Data["OPENAI_API_KEY"]) != old {
				t.Fatal("material reissued")
			}
			if mode == "external" {
				secret.Data["OPENAI_API_KEY"] = []byte("rotated-material")
				if err := target.Update(ctx, &secret); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := target.Delete(ctx, &secret); err != nil {
					t.Fatal(err)
				}
			}
			reconcile()
			if _, err := st.GetByHMAC(ctx, ring.Sum("1", old)); err == nil {
				t.Fatal("old material still resolves")
			}
			var updated ai.APIKey
			if err := cl.Get(ctx, req.NamespacedName, &updated); err != nil {
				t.Fatal(err)
			}
			if updated.Status.Phase != ai.APIKeyActive || updated.Status.KeyID == "" {
				t.Fatal(updated.Status)
			}
			if err := cl.Delete(ctx, &updated); err != nil {
				t.Fatal(err)
			}
			reconcile()
			k, err := st.Get(ctx, updated.Status.KeyID)
			if err != nil || k.RevokedAt == nil {
				t.Fatal("deletion did not revoke", err)
			}
		})
	}
}

func TestOrganizationPolicyDeniesBeforeMaterial(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = ai.AddToScheme(scheme)
	_ = core.AddToScheme(scheme)
	key := &ai.APIKey{ObjectMeta: metav1.ObjectMeta{Name: "key", Namespace: "tenant-a-prod"}, Spec: ai.APIKeySpec{Owner: ai.APIKeyOwner{Name: "app"}, SecretTarget: &ai.SecretTarget{Name: "material"}}}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(key).WithObjects(key).Build()
	st := gwtest.NewAPIKeys()
	r := &Reconciler{Client: cl, Store: st, ValidateKey: func(context.Context, string, ai.APIKeySpec) error { return errors.New("policy denied") }}
	if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(key)}); err != nil {
		t.Fatal(err)
	}
	var secrets core.SecretList
	_ = cl.List(t.Context(), &secrets)
	if len(secrets.Items) != 0 {
		t.Fatal("material written before admission")
	}
	rows, _ := st.ListByTenant(t.Context(), key.Namespace)
	if len(rows) != 0 {
		t.Fatal("denied key issued")
	}
	_ = cl.Get(t.Context(), client.ObjectKeyFromObject(key), key)
	if key.Status.Phase != ai.APIKeyFailed {
		t.Fatal(key.Status)
	}
}
