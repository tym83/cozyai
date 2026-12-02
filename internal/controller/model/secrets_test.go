package model

import (
	"context"
	api "github.com/tym83/cozyai/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"testing"
)

func TestCredentialProjection(t *testing.T) {
	s := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(s)
	source := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "hf", Namespace: "tenant"}, Data: map[string][]byte{"token": []byte("test-token"), "unrelated": []byte("private")}}
	management := fake.NewClientBuilder().WithScheme(s).WithObjects(source).Build()
	destination := fake.NewClientBuilder().WithScheme(s).Build()
	spec := api.ModelSpec{Source: api.ModelSource{HuggingFace: &api.HuggingFaceSource{TokenSecretRef: &api.SecretKeyRef{Name: "hf", Key: "token"}}}}
	if err := ProjectSourceSecrets(context.Background(), management, destination, "tenant", spec); err != nil {
		t.Fatal(err)
	}
	var got corev1.Secret
	if err := destination.Get(context.Background(), client.ObjectKeyFromObject(source), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Data) != 1 || string(got.Data["token"]) != "test-token" {
		t.Fatal("unrelated data projected")
	}
	if err := ProjectSourceSecrets(context.Background(), management, destination, "other-tenant", spec); err == nil {
		t.Fatal("cross-tenant secret resolved")
	}
	source.Data["super-admin.svc"] = []byte("kubeconfig")
	if err := management.Update(context.Background(), source); err != nil {
		t.Fatal(err)
	}
	if err := ProjectSourceSecrets(context.Background(), management, destination, "tenant", spec); err == nil {
		t.Fatal("kubeconfig accepted")
	}
}
