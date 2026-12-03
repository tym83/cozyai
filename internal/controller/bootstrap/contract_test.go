package bootstrap

import (
	"encoding/json"
	"errors"
	"io"
	"os/exec"
	"strings"
	"testing"

	api "github.com/tym83/cozyai/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kyaml "k8s.io/apimachinery/pkg/util/yaml"
)

func platformDefaults(t *testing.T) *corev1.ConfigMap {
	t.Helper()
	c := config()
	b, err := json.Marshal(map[string]any{"apiVersion": ConfigAPIVersion, "meterURL": c.MeterURL, "meterCredentialsSecret": c.MeterCredentialsSecret, "charts": c.Charts})
	if err != nil {
		t.Fatal(err)
	}
	return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: DefaultsName, Namespace: "cozy-ai"}, Data: map[string]string{"defaults.json": string(b)}}
}
func enrollment(raw string) *corev1.ConfigMap {
	return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "tenant-acme-prod", Namespace: "cozy-ai", Annotations: map[string]string{api.AnnotationManagedBy: api.ManagedByGitOps}}, Data: map[string]string{"config.json": raw}}
}
func TestVersionedEnrollment(t *testing.T) {
	defaults := platformDefaults(t)
	minimal := `{"apiVersion":"bootstrap.ai.aenix.io/v1alpha1","budgets":[{"class":"h100","nominal":2,"hard":2}]}`
	c, err := Parse(enrollment(minimal), defaults)
	if err != nil {
		t.Fatal(err)
	}
	if c.Tenant != "tenant-acme-prod" || c.Charts["spegel"].Revision == "" || c.MeterURL != config().MeterURL {
		t.Fatalf("defaults not inherited: %+v", c)
	}
	for _, tc := range []struct{ name, raw, code string }{
		{"missing version", `{"budgets":[]}`, "unsupported_version"},
		{"future version", `{"apiVersion":"bootstrap.ai.aenix.io/v2","budgets":[]}`, "unsupported_version"},
		{"missing budget", `{"apiVersion":"bootstrap.ai.aenix.io/v1alpha1"}`, "invalid_budget"},
		{"null budget", `{"apiVersion":"bootstrap.ai.aenix.io/v1alpha1","budgets":null}`, "invalid_budget"},
		{"unknown field", `{"apiVersion":"bootstrap.ai.aenix.io/v1alpha1","budgets":[],"gpu":4}`, "invalid_config"},
		{"fractional units", `{"apiVersion":"bootstrap.ai.aenix.io/v1alpha1","budgets":[{"class":"h100","nominal":1.5,"hard":2}]}`, "invalid_config"},
		{"missing hard", `{"apiVersion":"bootstrap.ai.aenix.io/v1alpha1","budgets":[{"class":"h100","nominal":1}]}`, "invalid_config"},
		{"wrong tenant", `{"apiVersion":"bootstrap.ai.aenix.io/v1alpha1","budgets":[],"tenant":"tenant-other"}`, "invalid_tenant"},
		{"hard below nominal", `{"apiVersion":"bootstrap.ai.aenix.io/v1alpha1","budgets":[{"class":"h100","nominal":2,"hard":1}]}`, "invalid_budget"},
		{"duplicate class", `{"apiVersion":"bootstrap.ai.aenix.io/v1alpha1","budgets":[{"class":"h100","nominal":1,"hard":1},{"class":"h100","nominal":1,"hard":1}]}`, "duplicate_class"},
		{"borrow without cohort", `{"apiVersion":"bootstrap.ai.aenix.io/v1alpha1","budgets":[{"class":"h100","nominal":1,"hard":2}]}`, "missing_cohort"},
		{"erase source", `{"apiVersion":"bootstrap.ai.aenix.io/v1alpha1","budgets":[],"charts":{"kueue":null}}`, "invalid_config"},
		{"unknown source", `{"apiVersion":"bootstrap.ai.aenix.io/v1alpha1","budgets":[],"charts":{"typo":{}}}`, "invalid_config"},
		{"null Kueue YAML", `{"apiVersion":"bootstrap.ai.aenix.io/v1alpha1","budgets":[],"charts":{"kueue":{"values":{"managerConfig":{"controllerManagerConfigYaml":"null"}}}}}`, "invalid_kueue_config"},
		{"second JSON", minimal + ` {}`, "invalid_json"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse(enrollment(tc.raw), defaults)
			var ve *ValidationError
			if !errors.As(err, &ve) || ve.Code != tc.code {
				t.Fatalf("want %s, got %v", tc.code, err)
			}
		})
	}
	if _, err := Parse(enrollment(`{"apiVersion":"bootstrap.ai.aenix.io/v1alpha1","budgets":[]}`), defaults); err != nil {
		t.Fatal("CPU-only enrollment rejected", err)
	}
}
func TestMirrorOverridesAreIsolated(t *testing.T) {
	defaults := platformDefaults(t)
	before := defaults.Data["defaults.json"]
	raw := `{"apiVersion":"bootstrap.ai.aenix.io/v1alpha1","budgets":[],"charts":{"agent-sandbox":{"url":"https://mirror.example/git/sandbox","values":{"image":{"repository":"mirror.example/sandbox"}}}}}`
	c, err := Parse(enrollment(raw), defaults)
	if err != nil {
		t.Fatal(err)
	}
	ch := c.Charts["agent-sandbox"]
	if ch.URL != "https://mirror.example/git/sandbox" || ch.Revision != config().Charts["agent-sandbox"].Revision || ch.Values["image"].(map[string]any)["repository"] != "mirror.example/sandbox" {
		t.Fatal(ch)
	}
	if defaults.Data["defaults.json"] != before {
		t.Fatal("mutated platform defaults")
	}
	other, err := Parse(enrollment(`{"apiVersion":"bootstrap.ai.aenix.io/v1alpha1","budgets":[]}`), defaults)
	if err != nil {
		t.Fatal(err)
	}
	if other.Charts["agent-sandbox"].URL == ch.URL {
		t.Fatal("mirror override leaked to another enrollment")
	}
}
func TestHelmEnrollmentDefaults(t *testing.T) {
	helm, err := exec.LookPath("helm")
	if err != nil {
		t.Skip("helm required; exercised by charts CI job")
	}
	cmd := exec.Command(helm, "template", "test", "../../../charts/cozyai-platform", "--namespace", "cozy-ai", "--show-only", "templates/controller-bootstrap.yaml", "--set-json", `bootstrap.tenants.tenant-acme-prod={"budgets":[{"class":"h100","nominal":4,"hard":4}]}`, "--set", "bootstrap.defaults.charts.spegel.url=https://mirror.example/spegel")
	data, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("helm: %v\n%s", err, data)
	}
	var defaults, tenant *corev1.ConfigMap
	decoder := kyaml.NewYAMLOrJSONDecoder(strings.NewReader(string(data)), 4096)
	for {
		var cm corev1.ConfigMap
		err := decoder.Decode(&cm)
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		switch cm.Name {
		case DefaultsName:
			defaults = &cm
		case "tenant-acme-prod":
			tenant = &cm
		}
	}
	if defaults == nil || tenant == nil {
		t.Fatalf("missing rendered ConfigMaps: %s", data)
	}
	if tenant.Annotations[api.AnnotationManagedBy] != api.ManagedByGitOps || defaults.Annotations[api.AnnotationManagedBy] != api.ManagedByGitOps {
		t.Fatal("GitOps ownership missing")
	}
	// AEP writes the same minimal payload outside Helm; both inherit these defaults.
	c, err := Parse(tenant, defaults)
	if err != nil {
		t.Fatal(err)
	}
	aep, err := Parse(enrollment(`{"apiVersion":"bootstrap.ai.aenix.io/v1alpha1","budgets":[{"class":"h100","nominal":4,"hard":4}]}`), defaults)
	if err != nil {
		t.Fatal(err)
	}
	if c.Tenant != aep.Tenant || c.Budgets[0].Hard != aep.Budgets[0].Hard {
		t.Fatal("AEP and Helm budgets differ")
	}
	for name, ch := range c.Charts {
		if !revisionPattern.MatchString(ch.Revision) || ch.Path == "" || ch.Version == "" {
			t.Fatal(name, ch)
		}
	}
	sandbox := c.Charts["agent-sandbox"]
	if sandbox.Version != "0.1.5" || sandbox.Values["image"].(map[string]any)["tag"] != "v1.0.12" || sandbox.Values["controller"].(map[string]any)["extensions"] != true {
		t.Fatal("sandbox core/extensions defaults missing", sandbox)
	}
	if c.Charts["spegel"].URL != "https://mirror.example/spegel" {
		t.Fatal("global mirror override ignored")
	}
	if c.MeterURL != "https://ai.workshop.aenix.io/internal/meter/v1/intervals" || c.MeterCredentialsSecret != "cozyai-meter" {
		t.Fatal("public meter defaults missing")
	}
}

func TestEnrollmentRevisionTracksDefaults(t *testing.T) {
	cm := enrollment(`{"apiVersion":"bootstrap.ai.aenix.io/v1alpha1","budgets":[]}`)
	defaults := platformDefaults(t)
	old := EnrollmentRevision(cm, defaults)
	if old != EnrollmentRevision(cm, defaults) {
		t.Fatal("revision is not deterministic")
	}
	defaults.Data["defaults.json"] += "\n"
	if old == EnrollmentRevision(cm, defaults) {
		t.Fatal("defaults change did not invalidate readiness")
	}
	if EnrollmentRevision(cm, nil) != EnrollmentRevision(cm, &corev1.ConfigMap{}) {
		t.Fatal("absent defaults must use empty bytes")
	}
}
