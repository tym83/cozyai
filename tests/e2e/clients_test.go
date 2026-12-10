//go:build e2e

package e2e

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

func managementConfig(t *testing.T) *rest.Config {
	t.Helper()
	cfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(&clientcmd.ClientConfigLoadingRules{ExplicitPath: filepath.Join(os.Getenv("HOME"), "workshop.txt")}, &clientcmd.ConfigOverrides{CurrentContext: "admin@workshop"}).ClientConfig()
	if err != nil {
		t.Fatal("cannot read workshop config")
	}
	cfg.Timeout = 20 * time.Second
	return cfg
}

func realIdentity(t *testing.T, ns, role string) *rest.Config {
	t.Helper()
	admin := managementConfig(t)
	if role == "provider-admin" {
		return admin
	}
	switch ns {
	case "tenant-aicust1", "tenant-aicust2", "tenant-aiprov":
	default:
		t.Fatal("identity namespace outside allowlist")
	}
	roles := map[string]string{"tenant-admin": "cozy:tenant:admin", "tenant-viewer": "cozy:tenant:view", "tenant-developer": "cozy:tenant"}
	productRole, ok := roles[role]
	if !ok {
		t.Fatal("unknown tenant role")
	}
	k, err := kubernetes.NewForConfig(admin)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if _, err = k.RbacV1().ClusterRoles().Get(ctx, productRole, metav1.GetOptions{}); err != nil {
		t.Fatalf("product role %s unavailable: %v", productRole, err)
	}
	name := "cozyai-e2e-" + role
	_, err = k.CoreV1().ServiceAccounts(ns).Create(ctx, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{"ai.aenix.io/e2e": "roles"}}}, metav1.CreateOptions{})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatal(err)
	}
	binding := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name}, RoleRef: rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: productRole}, Subjects: []rbacv1.Subject{{Kind: "ServiceAccount", Name: name, Namespace: ns}}}
	_, err = k.RbacV1().RoleBindings(ns).Create(ctx, binding, metav1.CreateOptions{})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatal(err)
	}
	expires := int64(3600)
	token, err := k.CoreV1().ServiceAccounts(ns).CreateToken(ctx, name, &authenticationv1.TokenRequest{Spec: authenticationv1.TokenRequestSpec{ExpirationSeconds: &expires}}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// Preserve the API server audience and add the gateway's explicit audience.
	parts := strings.Split(token.Status.Token, ".")
	if len(parts) != 3 {
		t.Fatal("invalid service account token")
	}
	claimsRaw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatal("invalid token claims")
	}
	var claims struct {
		Audience []string `json:"aud"`
	}
	if json.Unmarshal(claimsRaw, &claims) != nil {
		t.Fatal("invalid token audiences")
	}
	audiences := append(claims.Audience, "cozyai")
	token, err = k.CoreV1().ServiceAccounts(ns).CreateToken(ctx, name, &authenticationv1.TokenRequest{Spec: authenticationv1.TokenRequestSpec{ExpirationSeconds: &expires, Audiences: audiences}}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal("cannot issue multi-audience test token")
	}
	// Do not inherit the management client certificate or exec credential plugin.
	return &rest.Config{Host: admin.Host, TLSClientConfig: rest.TLSClientConfig{CAFile: admin.CAFile, CAData: admin.CAData, ServerName: admin.ServerName}, BearerToken: token.Status.Token, Timeout: 20 * time.Second}
}

// Provider HTTP probes retain a provider-namespace identity. Existing product
// admin rights are bound only in the two explicitly authorized customer scopes.
func providerPublicToken(t *testing.T, tenant string) string {
	t.Helper()
	if tenant != "tenant-aicust1" && tenant != "tenant-aicust2" {
		t.Fatal("provider probe target outside allowlist")
	}
	cfg := realIdentity(t, "tenant-aiprov", "tenant-admin")
	k, err := kubernetes.NewForConfig(managementConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	ctx, c := context.WithTimeout(context.Background(), 20*time.Second)
	defer c()
	name := fmt.Sprintf("e2e-provider-%d", time.Now().UnixNano())
	binding := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name}, RoleRef: rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: "cozy:tenant:admin"}, Subjects: []rbacv1.Subject{{Kind: "ServiceAccount", Name: "cozyai-e2e-tenant-admin", Namespace: "tenant-aiprov"}}}
	if _, err = k.RbacV1().RoleBindings(tenant).Create(ctx, binding, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, c := context.WithTimeout(context.Background(), 20*time.Second)
		defer c()
		if err := k.RbacV1().RoleBindings(tenant).Delete(ctx, name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			t.Error("provider identity binding cleanup failed")
		}
	})
	return cfg.BearerToken
}

func resourceClient(t *testing.T, cfg *rest.Config, ns, resource string) dynamic.ResourceInterface {
	t.Helper()
	c, err := dynamic.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	gvr := schema.GroupVersionResource{Group: "ai.aenix.io", Version: "v1alpha1", Resource: resource}
	switch resource {
	case "clustermodels", "ratecards", "gpuclasses", "gpupodtemplates":
		return c.Resource(gvr)
	}
	return c.Resource(gvr).Namespace(ns)
}

func roleFixture(resource, name, ns string) *unstructured.Unstructured {
	kinds := map[string]string{"models": "Model", "clustermodels": "ClusterModel", "modelapprovals": "ModelApproval", "inferenceendpoints": "InferenceEndpoint", "serverlessendpoints": "ServerlessEndpoint", "gpupods": "GPUPod", "networkvolumes": "NetworkVolume", "sandboxpools": "SandboxPool", "apikeys": "APIKey", "usagepolicies": "UsagePolicy", "ratecards": "RateCard", "gpuclasses": "GPUClass", "gpupodtemplates": "GPUPodTemplate"}
	model := map[string]any{"name": "e2e-absent", "kind": "Model"}
	cpu := map[string]any{"cpu": "100m", "memory": "128Mi"}
	specs := map[string]any{
		"models":              map[string]any{"source": map[string]any{"s3": map[string]any{"url": "s3://cozyai-e2e-absent/empty"}}, "format": "safetensors"},
		"modelapprovals":      map[string]any{"model": model, "digest": "sha256:0000000000000000000000000000000000000000000000000000000000000000", "approvedBy": "e2e"},
		"inferenceendpoints":  map[string]any{"cpu": cpu, "revisions": []any{map[string]any{"name": "base", "model": model, "weight": 100}}, "suspended": true},
		"serverlessendpoints": map[string]any{"cpu": cpu, "image": "registry.k8s.io/pause:3.10", "suspended": true},
		"gpupods":             map[string]any{"cpu": cpu, "image": "registry.k8s.io/pause:3.10", "suspended": true},
		"networkvolumes":      map[string]any{"size": "1Mi"},
		"sandboxpools":        map[string]any{"image": "registry.k8s.io/pause:3.10", "suspended": true},
		"apikeys":             map[string]any{"owner": map[string]any{"kind": "service", "name": "e2e"}, "externalSecretRef": map[string]any{"name": "e2e-absent", "key": "token"}},
		"usagepolicies":       map[string]any{"currency": "USD"},
		"ratecards":           map[string]any{"currency": "USD", "series": "e2e-unused", "effectiveFrom": time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339)},
		"gpuclasses":          map[string]any{"vendor": "nvidia", "model": "e2e-unused", "mode": "passthrough", "source": map[string]any{"devicePlugin": map[string]any{"resourceName": "e2e.aenix.io/gpu"}}},
		"gpupodtemplates":     map[string]any{"id": "e2e-unused", "version": "1", "displayName": "E2E RBAC only", "image": "registry.k8s.io/pause@sha256:0000000000000000000000000000000000000000000000000000000000000000"},
	}
	specs["clustermodels"] = specs["models"]
	metadata := map[string]any{"name": name, "labels": map[string]any{"ai.aenix.io/e2e": "roles"}}
	switch resource {
	case "clustermodels", "ratecards", "gpuclasses", "gpupodtemplates":
	default:
		metadata["namespace"] = ns
	}
	// JSON round-trip normalizes integral values for the unstructured client.
	b, _ := json.Marshal(map[string]any{"apiVersion": "ai.aenix.io/v1alpha1", "kind": kinds[resource], "metadata": metadata, "spec": specs[resource]})
	var obj unstructured.Unstructured
	_ = json.Unmarshal(b, &obj)
	return &obj
}

func crudProbe(t *testing.T, cfg *rest.Config, cell roleCell) (bool, error) {
	t.Helper()
	name := fmt.Sprintf("e2e-r-%d", time.Now().UnixNano())
	admin := resourceClient(t, managementConfig(t), cell.Target, cell.Resource)
	actor := resourceClient(t, cfg, cell.Target, cell.Resource)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	fixture := roleFixture(cell.Resource, name, cell.Target)
	// Seed an existing target so a 404 can never masquerade as authorization denial.
	if cell.Verb != "create" {
		var err error
		fixture, err = admin.Create(ctx, fixture, metav1.CreateOptions{})
		if err != nil {
			return false, fmt.Errorf("fixture creation: %w", err)
		}
	}
	defer func() {
		cleanup, c := context.WithTimeout(context.Background(), 20*time.Second)
		defer c()
		err := admin.Delete(cleanup, name, metav1.DeleteOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			t.Errorf("fixture cleanup failed: %v", err)
		}
	}()
	var err error
	switch cell.Verb {
	case "create":
		_, err = actor.Create(ctx, fixture, metav1.CreateOptions{})
	case "get":
		_, err = actor.Get(ctx, name, metav1.GetOptions{})
	case "update":
		// Controllers add finalizers and status right after creation; update the
		// current version so a stale resourceVersion is not mistaken for authz.
		for attempt := 0; attempt < 5; attempt++ {
			current, getErr := admin.Get(ctx, name, metav1.GetOptions{})
			if getErr != nil {
				return false, fmt.Errorf("fixture read: %w", getErr)
			}
			annotations := current.GetAnnotations()
			if annotations == nil {
				annotations = map[string]string{}
			}
			annotations["ai.aenix.io/e2e-update"] = "true"
			current.SetAnnotations(annotations)
			_, err = actor.Update(ctx, current, metav1.UpdateOptions{})
			if !apierrors.IsConflict(err) {
				break
			}
		}
	case "delete":
		err = actor.Delete(ctx, name, metav1.DeleteOptions{})
	}
	if apierrors.IsForbidden(err) {
		return false, nil
	}
	return err == nil, err
}
