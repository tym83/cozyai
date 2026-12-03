package workload

import (
	"errors"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func kubeconfig(server string) []byte {
	return []byte(`apiVersion: v1
kind: Config
clusters:
- name: c
  cluster: {server: "` + server + `"}
users:
- name: u
  user: {token: t}
contexts:
- name: c
  context: {cluster: c, user: u}
current-context: c
`)
}

func secret(ns, name, key string, data []byte, rv string) *corev1.Secret {
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, ResourceVersion: rv}, Data: map[string][]byte{key: data}}
}

func TestSecretResolver(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name     string
		objects  []client.Object
		wantKind Kind
		wantHost string
		wantErr  error
		errText  bool
	}{
		{name: "computeplane", objects: []client.Object{secret("tenant-a", ComputePlaneSecretName, KubeconfigKey, kubeconfig("https://cp.a:6443"), "1")}, wantKind: KindComputePlane, wantHost: "https://cp.a:6443"},
		{name: "app cluster", objects: []client.Object{secret("tenant-a", AppClusterSecretName, KubeconfigKey, kubeconfig("https://apps.a:6443"), "1")}, wantKind: KindAppCluster, wantHost: "https://apps.a:6443"},
		{name: "computeplane wins", objects: []client.Object{
			secret("tenant-a", AppClusterSecretName, KubeconfigKey, kubeconfig("https://apps.a:6443"), "1"),
			secret("tenant-a", ComputePlaneSecretName, KubeconfigKey, kubeconfig("https://cp.a:6443"), "1"),
		}, wantKind: KindComputePlane, wantHost: "https://cp.a:6443"},
		{name: "none", wantErr: ErrNoWorkloadCluster},
		{name: "other tenant only", objects: []client.Object{secret("tenant-b", ComputePlaneSecretName, KubeconfigKey, kubeconfig("https://cp.b"), "1")}, wantErr: ErrNoWorkloadCluster},
		{name: "wrong key", objects: []client.Object{secret("tenant-a", ComputePlaneSecretName, "admin.conf", kubeconfig("https://cp.a"), "1")}, errText: true},
		{name: "garbage", objects: []client.Object{secret("tenant-a", ComputePlaneSecretName, KubeconfigKey, []byte("{not yaml"), "1")}, errText: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			mgmt := fake.NewClientBuilder().WithScheme(scheme).WithObjects(c.objects...).Build()
			r := &SecretResolver{Management: mgmt, Scheme: scheme, NewClient: func(*rest.Config) (client.Client, error) {
				return fake.NewClientBuilder().WithScheme(scheme).Build(), nil
			}}
			got, err := r.Resolve(t.Context(), "tenant-a")
			switch {
			case c.wantErr != nil:
				if !errors.Is(err, c.wantErr) {
					t.Fatalf("want %v, got %v", c.wantErr, err)
				}
			case c.errText:
				if err == nil {
					t.Fatal("want an error")
				}
			default:
				if err != nil {
					t.Fatal(err)
				}
				if got.Kind != c.wantKind || got.Config.Host != c.wantHost || got.TenantNamespace != "tenant-a" || got.Client == nil {
					t.Fatalf("unexpected cluster %+v", got)
				}
			}
		})
	}
}

func TestSecretResolverCachesByResourceVersion(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	s := secret("tenant-a", ComputePlaneSecretName, KubeconfigKey, kubeconfig("https://cp.a"), "")
	mgmt := fake.NewClientBuilder().WithScheme(scheme).WithObjects(s).Build()
	built := 0
	r := &SecretResolver{Management: mgmt, Scheme: scheme, NewClient: func(*rest.Config) (client.Client, error) {
		built++
		return fake.NewClientBuilder().WithScheme(scheme).Build(), nil
	}}
	first, err := r.Resolve(t.Context(), "tenant-a")
	if err != nil {
		t.Fatal(err)
	}
	second, _ := r.Resolve(t.Context(), "tenant-a")
	if first != second || built != 1 {
		t.Fatalf("expected a cached client, built %d", built)
	}
	// Rotation: a new kubeconfig changes the resourceVersion.
	var cur corev1.Secret
	if err := mgmt.Get(t.Context(), client.ObjectKeyFromObject(s), &cur); err != nil {
		t.Fatal(err)
	}
	cur.Data[KubeconfigKey] = kubeconfig("https://cp.a.rotated")
	if err := mgmt.Update(t.Context(), &cur); err != nil {
		t.Fatal(err)
	}
	third, err := r.Resolve(t.Context(), "tenant-a")
	if err != nil {
		t.Fatal(err)
	}
	if built != 2 || third.Config.Host != "https://cp.a.rotated" {
		t.Fatalf("rotation not picked up: built %d host %s", built, third.Config.Host)
	}
}

func TestFake(t *testing.T) {
	f := NewFake()
	c := fake.NewClientBuilder().Build()
	f.Add("tenant-a", KindComputePlane, c)
	if got, err := f.Resolve(t.Context(), "tenant-a"); err != nil || got.Client != c {
		t.Fatalf("got %+v, %v", got, err)
	}
	if _, err := f.Resolve(t.Context(), "tenant-b"); !errors.Is(err, ErrNoWorkloadCluster) {
		t.Fatalf("want ErrNoWorkloadCluster, got %v", err)
	}
}

func TestAEPTierIsolation(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	management := fake.NewClientBuilder().WithScheme(scheme).WithObjects(secret("tenant-bank-prod", AppClusterSecretName, KubeconfigKey, kubeconfig("https://prod.example"), "1"), secret("tenant-bank-nonprod", AppClusterSecretName, KubeconfigKey, kubeconfig("https://nonprod.example"), "1")).Build()
	r := &SecretResolver{Management: management, Scheme: scheme, NewClient: func(*rest.Config) (client.Client, error) {
		return fake.NewClientBuilder().WithScheme(scheme).Build(), nil
	}}
	prod, err := r.Resolve(t.Context(), "tenant-bank-prod")
	if err != nil {
		t.Fatal(err)
	}
	nonprod, err := r.Resolve(t.Context(), "tenant-bank-nonprod")
	if err != nil {
		t.Fatal(err)
	}
	if prod.Kind != KindAppCluster || prod.Config.Host == nonprod.Config.Host {
		t.Fatal("tier isolation lost")
	}
	if _, err = r.Resolve(t.Context(), "tenant-bank"); !errors.Is(err, ErrNoWorkloadCluster) {
		t.Fatal("unexpected fallback")
	}
}
