package bootstrap

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/yaml"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/controller/core"
	"github.com/tym83/cozyai/internal/workload"
)

func config() Config {
	c := Config{APIVersion: ConfigAPIVersion, Tenant: "tenant-one", MeterURL: "https://ai.example.com/internal/meter/v1/intervals", MeterCredentialsSecret: "meter", Budgets: []Budget{{Class: "h100", Nominal: 2, Hard: 2}}, Charts: map[string]Chart{}}
	for _, n := range []string{"kueue", "agent-sandbox", "meter-agent", "spegel"} {
		c.Charts[n] = Chart{URL: "https://example.com/" + n, Revision: strings.Repeat("a", 40), Path: "charts/" + n, Version: "0.1.0"}
	}
	return c
}

func cm(c Config) *corev1.ConfigMap {
	b, _ := json.Marshal(c)
	return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: c.Tenant, Namespace: "cozy-ai", Labels: map[string]string{Label: "true"}}, Data: map[string]string{"config.json": string(b)}}
}

func catalog() map[string]api.GPUClass {
	return map[string]api.GPUClass{"h100": {ObjectMeta: metav1.ObjectMeta{Name: "h100"}, Spec: api.GPUClassSpec{Source: api.GPUClassSource{DevicePlugin: &api.DevicePluginSource{ResourceName: "nvidia.com/gpu"}}}}}
}

func TestParse(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*Config)
	}{
		{"negative", func(c *Config) { c.Budgets[0].Nominal = -1 }},
		{"hard below nominal", func(c *Config) { c.Budgets[0].Hard = 1 }},
		{"duplicate", func(c *Config) { c.Budgets = append(c.Budgets, c.Budgets[0]) }},
		{"borrowing without cohort", func(c *Config) { c.Budgets[0].Hard = 3 }},
		{"internal meter", func(c *Config) { c.MeterURL = "http://meter.cozy-ai.svc/internal/v1/intervals" }},
		{"unpinned", func(c *Config) { ch := c.Charts["spegel"]; ch.Revision = "main"; c.Charts["spegel"] = ch }},
		{"missing component", func(c *Config) { delete(c.Charts, "kueue") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := config()
			tc.change(&c)
			if _, err := Parse(cm(c)); err == nil {
				t.Fatal("invalid config accepted")
			}
		})
	}
	if _, err := Parse(cm(config())); err != nil {
		t.Fatal(err)
	}
}

func TestReleases(t *testing.T) {
	c := config()
	original := config()
	items, err := Releases(c, workload.DefaultSources()[1], "tenant-one/apps")
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 8 {
		t.Fatal(len(items))
	}
	if !reflect.DeepEqual(c, original) {
		t.Fatal("mutated config")
	}
	for _, o := range items {
		if o.GetNamespace() != c.Tenant {
			t.Fatal("wrong cluster scope")
		}
		if o.GetKind() != "HelmRelease" {
			continue
		}
		if o.GetLabels()["sharding.fluxcd.io/key"] != "tenants" {
			t.Fatal("workload release must use the tenant Flux shard")
		}
		secret, _, _ := unstructured.NestedString(o.Object, "spec", "kubeConfig", "secretRef", "name")
		if secret != workload.AppClusterSecretName {
			t.Fatal(secret)
		}
		if o.GetName() == "cozyai-meter-agent" {
			url, _, _ := unstructured.NestedString(o.Object, "spec", "values", "meterURL")
			if url != c.MeterURL {
				t.Fatal(url)
			}
		}
		if o.GetName() == "cozyai-agent-sandbox" {
			chartLabel, _, _ := unstructured.NestedString(o.Object, "spec", "commonMetadata", "labels", "helm.sh/chart")
			if chartLabel != "cozyai-agent-sandbox" {
				t.Fatal("agent-sandbox must normalize the Flux build-metadata chart label")
			}
			extensions, _, _ := unstructured.NestedBool(o.Object, "spec", "values", "controller", "extensions")
			if !extensions {
				t.Fatal("extensions disabled")
			}
		}
	}

	for _, o := range items {
		if o.GetName() == "cozyai-kueue" && o.GetKind() == "HelmRelease" {
			raw, _, _ := unstructured.NestedString(o.Object, "spec", "values", "managerConfig", "controllerManagerConfigYaml")
			var v map[string]any
			if err := yaml.Unmarshal([]byte(raw), &v); err != nil {
				t.Fatal(err)
			}
			selector := v["managedJobsNamespaceSelector"].(map[string]any)["matchLabels"].(map[string]any)
			if selector[api.LabelManaged] != "true" || v["manageJobsWithoutQueueName"] != false {
				t.Fatal("Kueue namespace boundary lost")
			}
		}
	}
	if bootstrapNamespace(SystemNamespace, c.Tenant).Labels[api.LabelManaged] != "" {
		t.Fatal("Kueue may manage system namespace")
	}
}

func TestQuotaBudgetChange(t *testing.T) {
	for _, n := range []int64{0, 1, 8} {
		c := config()
		c.Budgets[0].Nominal = n
		c.Budgets[0].Hard = n
		objects, err := Quotas(c, catalog())
		if err != nil {
			t.Fatal(err)
		}
		quota := objects[0].(*unstructured.Unstructured)
		hard, _, _ := unstructured.NestedStringMap(quota.Object, "spec", "hard")
		if hard["requests.nvidia.com/gpu"] != fmtInt(n) {
			t.Fatal(hard)
		}
		cq := objects[2].(*unstructured.Unstructured)
		groups, _, _ := unstructured.NestedSlice(cq.Object, "spec", "resourceGroups")
		nominal := groups[0].(map[string]any)["flavors"].([]any)[0].(map[string]any)["resources"].([]any)[0].(map[string]any)["nominalQuota"]
		if nominal != n {
			t.Fatalf("queue %v != quota %d", nominal, n)
		}
	}
	c := config()
	c.Cohort = "shared"
	c.Budgets[0].Hard = 4
	if _, err := Quotas(c, catalog()); err != nil {
		t.Fatal(err)
	}
	if _, err := Quotas(c, map[string]api.GPUClass{}); err == nil {
		t.Fatal("unknown class accepted")
	}
}
func fmtInt(n int64) string { b, _ := json.Marshal(n); return string(b) }
func TestReconcileAndCredentials(t *testing.T) {
	for _, kind := range []workload.Kind{workload.KindComputePlane, workload.KindAppCluster} {
		t.Run(string(kind), func(t *testing.T) { testReconcileAndCredentials(t, kind) })
	}
}

func testReconcileAndCredentials(t *testing.T, kind workload.Kind) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = api.AddToScheme(scheme)
	for _, gvk := range []schema.GroupVersionKind{{Group: "source.toolkit.fluxcd.io", Version: "v1", Kind: "GitRepository"}, {Group: "helm.toolkit.fluxcd.io", Version: "v2", Kind: "HelmRelease"}, {Group: "kueue.x-k8s.io", Version: "v1beta2", Kind: "ResourceFlavor"}, {Group: "kueue.x-k8s.io", Version: "v1beta2", Kind: "ClusterQueue"}, {Group: "kueue.x-k8s.io", Version: "v1beta2", Kind: "LocalQueue"}} {
		scheme.AddKnownTypeWithName(gvk, &unstructured.Unstructured{})
		scheme.AddKnownTypeWithName(gvk.GroupVersion().WithKind(gvk.Kind+"List"), &unstructured.UnstructuredList{})
	}
	cfg := config()
	key := []byte(strings.Repeat("k", 32))
	clz := catalog()["h100"]
	enrolled := cm(cfg)
	enrolled.Annotations = map[string]string{api.AnnotationManagedBy: api.ManagedByGitOps}
	enrolled.Data["config.json"] = `{"apiVersion":"bootstrap.ai.aenix.io/v1alpha1","budgets":[{"class":"h100","nominal":2,"hard":2}]}`
	management := fake.NewClientBuilder().WithScheme(scheme).WithObjects(enrolled, platformDefaults(t), &clz, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "meter", Namespace: "cozy-ai"}, Data: map[string][]byte{"hmacKey": key}}).Build()
	remote := fake.NewClientBuilder().WithScheme(scheme).Build()
	resolver := workload.NewFake()
	cl := resolver.Add(cfg.Tenant, kind, remote)
	cl.Name = cfg.Tenant + "/" + workload.ComputePlaneSecretName
	if kind == workload.KindAppCluster {
		cl.Name = cfg.Tenant + "/" + workload.AppClusterSecretName
	}
	applied := []string{}
	apply := func(ctx context.Context, c client.Client, o client.Object) error {
		applied = append(applied, o.GetName())
		u, err := core.ToUnstructured(scheme, o)
		if err != nil {
			return err
		}
		old := u.DeepCopy()
		err = c.Get(ctx, client.ObjectKeyFromObject(u), old)
		if apierrors.IsNotFound(err) {
			if u.GetKind() == "HelmRelease" {
				u.Object["status"] = map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": "True", "observedGeneration": int64(0)}}}
			}
			return c.Create(ctx, u)
		}
		if err != nil {
			return err
		}
		u.SetResourceVersion(old.GetResourceVersion())
		if st, ok := old.Object["status"]; ok {
			u.Object["status"] = st
		}
		return c.Update(ctx, u)
	}
	r := &Reconciler{Client: management, Resolver: resolver, Namespace: "cozy-ai", Apply: apply}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cm(cfg))}
	if queued := r.defaultsChanged(ctx, platformDefaults(t)); len(queued) != 1 || queued[0] != req {
		t.Fatal("defaults update did not enqueue enrolled tenant", queued)
	}
	for i := 0; i < 2; i++ {
		if _, err := r.Reconcile(ctx, req); err != nil {
			t.Fatal(err)
		}
	}
	var token, registration corev1.Secret
	if err := remote.Get(ctx, client.ObjectKey{Namespace: SystemNamespace, Name: "cozyai-meter-agent"}, &token); err != nil {
		t.Fatal(err)
	}
	if err := management.Get(ctx, client.ObjectKey{Namespace: "cozy-ai", Name: "meter-" + cfg.Tenant}, &registration); err != nil {
		t.Fatal(err)
	}
	mac := hmac.New(sha256.New, key)
	mac.Write(token.Data["token"])
	if string(registration.Data["tokenHMAC"]) != hex.EncodeToString(mac.Sum(nil)) {
		t.Fatal("wrong registration")
	}
	if _, ok := registration.Data["token"]; ok {
		t.Fatal("plaintext token on management")
	}
	before := string(token.Data["token"])
	if err := r.credentials(ctx, cfg, cl); err != nil {
		t.Fatal(err)
	}
	_ = remote.Get(ctx, client.ObjectKeyFromObject(&token), &token)
	if before != string(token.Data["token"]) {
		t.Fatal("token rotated during reconcile")
	}
	var quota corev1.ResourceQuota
	if err := remote.Get(ctx, client.ObjectKey{Namespace: cfg.Tenant, Name: "cozyai-gpu"}, &quota); err != nil {
		t.Fatal(err)
	}
	if len(applied) == 0 {
		t.Fatal("no writes")
	}

	// Removing a budget keeps a zero hard limit and prunes its queues/flavors.
	cfg.Budgets = []Budget{}
	current := &corev1.ConfigMap{}
	if err := management.Get(ctx, req.NamespacedName, current); err != nil {
		t.Fatal(err)
	}
	if current.Annotations["ai.aenix.io/bootstrap-state"] != "Ready" || current.Annotations[ObservedConfigAnnotation] != EnrollmentRevision(current, platformDefaults(t)) {
		t.Fatal("readiness does not identify applied inputs")
	}
	current.Data = cm(cfg).Data
	if current.Annotations[ObservedConfigAnnotation] == EnrollmentRevision(current, platformDefaults(t)) {
		t.Fatal("stale Ready could acknowledge a new budget")
	}
	if err := management.Update(ctx, current); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatal(err)
	}
	if err := management.Get(ctx, req.NamespacedName, current); err != nil {
		t.Fatal(err)
	}
	if current.Annotations[ObservedConfigAnnotation] != EnrollmentRevision(current, platformDefaults(t)) {
		t.Fatal("new budget was not acknowledged")
	}
	if err := remote.Get(ctx, client.ObjectKeyFromObject(&quota), &quota); err != nil {
		t.Fatal(err)
	}
	q := quota.Spec.Hard["requests.nvidia.com/gpu"]
	if !q.IsZero() {
		t.Fatal("removed budget opened GPU access")
	}
	queue := core.Object(schema.GroupVersionKind{Group: "kueue.x-k8s.io", Version: "v1beta2", Kind: "LocalQueue"}, cfg.Tenant, "cozyai")
	if err := remote.Get(ctx, client.ObjectKeyFromObject(queue), queue); !apierrors.IsNotFound(err) {
		t.Fatal("stale queue retained", err)
	}
	// Cleanup revokes authentication before waiting for Flux finalizers.
	done, err := r.cleanup(ctx, cfg.Tenant)
	if err != nil || done {
		t.Fatal(done, err)
	}
	if err := management.Get(ctx, client.ObjectKeyFromObject(&registration), &registration); !apierrors.IsNotFound(err) {
		t.Fatal("credential not revoked", err)
	}
	done, err = r.cleanup(ctx, cfg.Tenant)
	if err != nil || !done {
		t.Fatal(done, err)
	}
	// Restore the quota to check isolation on missing-cluster reconcile below.
	if err := remote.Create(ctx, &corev1.ResourceQuota{ObjectMeta: metav1.ObjectMeta{Name: quota.Name, Namespace: quota.Namespace}}); err != nil {
		t.Fatal(err)
	}
	// Missing resolver mapping never falls back to management.
	r.Resolver = workload.NewFake()
	if _, err := r.Reconcile(ctx, req); err == nil {
		t.Fatal("missing cluster accepted")
	}
	var managementQuota corev1.ResourceQuota
	if err := management.Get(ctx, client.ObjectKeyFromObject(&quota), &managementQuota); !apierrors.IsNotFound(err) {
		t.Fatal("workload quota reached management")
	}
}

func TestCohortFlavorIdentity(t *testing.T) {
	c := config()
	c.Cohort = "shared"
	c.Budgets[0].Hard = 4
	first, err := Quotas(c, catalog())
	if err != nil {
		t.Fatal(err)
	}
	c.Tenant = "tenant-two"
	c.Budgets[0].Nominal = 1
	second, err := Quotas(c, catalog())
	if err != nil {
		t.Fatal(err)
	}
	if first[1].GetName() != second[1].GetName() {
		t.Fatal("cohort members cannot borrow across different flavor names")
	}
	cq := first[2].(*unstructured.Unstructured)
	cohort, _, _ := unstructured.NestedString(cq.Object, "spec", "cohortName")
	if cohort != "shared" {
		t.Fatal("wrong v1beta2 cohort field")
	}
	c.Budgets[0].NodeLabels = map[string]string{"hardware": "other"}
	different, err := Quotas(c, catalog())
	if err != nil {
		t.Fatal(err)
	}
	if different[1].GetName() == first[1].GetName() {
		t.Fatal("incompatible placements share a flavor")
	}
	classes := catalog()
	classes["alias"] = classes["h100"]
	c.Budgets = append(c.Budgets, Budget{Class: "alias", Nominal: 1, Hard: 1})
	if _, err := Quotas(c, classes); err == nil {
		t.Fatal("independent hard budgets for aliases accepted")
	}
}

func TestMeterAgentCorporatePolicy(t *testing.T) {
	t.Setenv("COZYAI_WORKLOAD_HTTPS_PROXY", "http://proxy.bank.internal:3128")
	t.Setenv("COZYAI_WORKLOAD_CA_FILE", "/configured/bank.pem")
	t.Setenv("COZYAI_PRIVATE_ONLY", "true")
	t.Setenv("COZYAI_INTERNAL_INGRESS_CLASS", "bank-internal")
	t.Setenv("COZYAI_PRIVATE_EGRESS_CIDRS", "10.0.0.0/8")
	items, err := Releases(config(), workload.DefaultSources()[1], "tenant-one/apps")
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range items {
		if o.GetKind() != "HelmRelease" || o.GetName() != "cozyai-meter-agent" {
			continue
		}
		values, _, err := unstructured.NestedMap(o.Object, "spec", "values", "hardening")
		if err != nil || values["caBundleConfigMap"] != "cozyai-corporate-ca" || values["httpsProxy"] != "http://proxy.bank.internal:3128" || values["privateOnly"] != true {
			t.Fatal(values, err)
		}
		return
	}
	t.Fatal("meter-agent HelmRelease missing")
}
