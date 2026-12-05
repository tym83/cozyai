// Package bootstrap installs the workload service set and projects GPU budgets.
package bootstrap

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"strings"
	"sync"

	"github.com/santhosh-tekuri/jsonschema/v6"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/yaml"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/docs"
)

// Bootstrap enrollment resource identifiers.
const (
	Label                    = "ai.aenix.io/bootstrap"
	SystemNamespace          = "cozy-ai-system"
	ConfigAPIVersion         = "bootstrap.ai.aenix.io/v1alpha1"
	DefaultsName             = "cozyai-bootstrap-defaults"
	ObservedConfigAnnotation = "ai.aenix.io/bootstrap-observed-config"
)

// EnrollmentRevision identifies the exact enrollment and defaults bytes. AEP
// checks this alongside Ready to avoid observing readiness for an older budget.
func EnrollmentRevision(cm, defaults *corev1.ConfigMap) string {
	inherited := ""
	if defaults != nil {
		inherited = defaults.Data["defaults.json"]
	}
	digest := sha256.Sum256([]byte(cm.Data["config.json"] + "\x00" + inherited))
	return fmt.Sprintf("%x", digest)
}

var (
	chartNames      = []string{kueueChart, sandboxChart, meterAgentChart, spegelChart}
	revisionPattern = regexp.MustCompile(`^[a-f0-9]{40}$`)
)

var enrollmentSchema = sync.OnceValues(func() (*jsonschema.Schema, error) {
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(docs.BootstrapEnrollmentSchema))
	if err != nil {
		return nil, err
	}
	compiler := jsonschema.NewCompiler()
	if err := compiler.AddResource("bootstrap-enrollment.schema.json", doc); err != nil {
		return nil, err
	}
	return compiler.Compile("bootstrap-enrollment.schema.json")
})

func validateSchema(obj map[string]any) error {
	schema, err := enrollmentSchema()
	if err != nil {
		return invalid("invalid_defaults", "schema", err.Error())
	}
	if err := schema.Validate(obj); err != nil {
		return invalid("invalid_config", "config.json", err.Error())
	}
	return nil
}

// ValidationError is a stable machine-readable configuration failure. It is
// reported in bootstrap-state and Events before any remote writes occur.
type ValidationError struct{ Code, Field, Message string }

func (e *ValidationError) Error() string { return e.Code + ": " + e.Field + ": " + e.Message }
func invalid(code, field, message string) error {
	return &ValidationError{Code: code, Field: field, Message: message}
}

// Chart selects an immutable upstream Git revision and chart directory.
type Chart struct {
	URL      string         `json:"url"`
	Revision string         `json:"revision"`
	Path     string         `json:"path"`
	Version  string         `json:"version"`
	Values   map[string]any `json:"values,omitempty"`
}

// Budget is the sole input to both Kueue and the namespace hard quota.
type Budget struct {
	Class      string            `json:"class"`
	Nominal    int64             `json:"nominal"`
	Hard       int64             `json:"hard"`
	NodeLabels map[string]string `json:"nodeLabels,omitempty"`
}
type Config struct {
	APIVersion             string           `json:"apiVersion"`
	Tenant                 string           `json:"tenant,omitempty"`
	MeterURL               string           `json:"meterURL,omitempty"`
	MeterCredentialsSecret string           `json:"meterCredentialsSecret,omitempty"`
	Cohort                 string           `json:"cohort,omitempty"`
	Budgets                []Budget         `json:"budgets"`
	Charts                 map[string]Chart `json:"charts,omitempty"`
}

func decode(raw string) (map[string]any, error) {
	var obj map[string]any
	d := json.NewDecoder(strings.NewReader(raw))
	d.UseNumber()
	if err := d.Decode(&obj); err != nil {
		return nil, invalid("invalid_json", "config.json", err.Error())
	}
	if obj == nil {
		return nil, invalid("invalid_json", "config.json", "must be an object")
	}
	var extra any
	if err := d.Decode(&extra); err != io.EOF {
		return nil, invalid("invalid_json", "config.json", "must contain exactly one JSON object")
	}
	return obj, nil
}

// merge recursively overlays maps. Explicit null/empty values are never silently
// replaced with defaults; validation rejects them. Arrays replace as a whole.
func merge(base, overlay map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range base {
		if m, ok := v.(map[string]any); ok {
			out[k] = merge(m, nil)
		} else {
			out[k] = v
		}
	}
	for k, v := range overlay {
		m, ok := v.(map[string]any)
		b, bok := out[k].(map[string]any)
		if ok && bok {
			out[k] = merge(b, m)
		} else {
			out[k] = v
		}
	}
	return out
}

// Parse validates a versioned enrollment, optionally inheriting platform defaults.
// Defaults never supply tenant identity, budgets or cohort. They are read from
// the provider-owned defaults ConfigMap, not inferred from another tenant.
func Parse(cm *corev1.ConfigMap, defaults ...*corev1.ConfigMap) (Config, error) {
	var c Config
	raw, err := decode(cm.Data["config.json"])
	if err != nil {
		return c, err
	}
	if raw[apiVersionField] != ConfigAPIVersion {
		return c, invalid("unsupported_version", apiVersionField, "expected "+ConfigAPIVersion)
	}
	if _, ok := raw["budgets"].([]any); !ok {
		return c, invalid("invalid_budget", "budgets", "an explicit array is required (empty means no GPU allocation)")
	}
	if err := validateSchema(raw); err != nil {
		return c, err
	}
	effective := map[string]any{}
	if len(defaults) > 0 && defaults[0] != nil {
		base, e := decode(defaults[0].Data["defaults.json"])
		if e != nil {
			return c, invalid("invalid_defaults", DefaultsName, e.Error())
		}
		if base[apiVersionField] != ConfigAPIVersion {
			return c, invalid("invalid_defaults", DefaultsName, "unsupported apiVersion")
		}
		for k := range base {
			if k != apiVersionField && k != "charts" && k != "meterURL" && k != "meterCredentialsSecret" {
				return c, invalid("invalid_defaults", k, "not a platform default")
			}
		}
		effective = base
	}
	effective = merge(effective, raw)
	if _, ok := effective["tenant"]; !ok {
		effective["tenant"] = cm.Name
	}
	if err := validateSchema(effective); err != nil {
		return c, err
	}
	data, err := json.Marshal(effective)
	if err != nil {
		return c, err
	}
	d := json.NewDecoder(strings.NewReader(string(data)))
	d.DisallowUnknownFields()
	if err := d.Decode(&c); err != nil {
		return c, invalid("invalid_json", "config.json", err.Error())
	}
	if len(validation.IsDNS1123Label(c.Tenant)) != 0 || c.Tenant != cm.Name || c.Tenant == DefaultsName {
		return c, invalid("invalid_tenant", "tenant", "must equal the ConfigMap name and be a tenant DNS label")
	}
	u, err := url.Parse(c.MeterURL)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Path != "/internal/meter/v1/intervals" {
		return c, invalid("invalid_meter_url", "meterURL", "must use the public HTTPS ingest path")
	}
	if c.MeterCredentialsSecret == "" || len(validation.IsDNS1123Subdomain(c.MeterCredentialsSecret)) != 0 {
		return c, invalid("invalid_meter_secret", "meterCredentialsSecret", "must name the provider meter credentials Secret")
	}
	if c.Cohort != "" && len(validation.IsDNS1123Subdomain(c.Cohort)) != 0 {
		return c, invalid("invalid_cohort", "cohort", "must be a DNS subdomain")
	}
	seen := map[string]bool{}
	for i, b := range c.Budgets {
		field := fmt.Sprintf("budgets[%d]", i)
		// JSON integer fields must be present, not implicitly zero or null.
		item, ok := raw["budgets"].([]any)[i].(map[string]any)
		if !ok || item["nominal"] == nil || item["hard"] == nil || len(validation.IsDNS1123Label(b.Class)) != 0 || b.Nominal < 0 || b.Hard < b.Nominal {
			return c, invalid("invalid_budget", field, "class, nominal and hard are required; 0 <= nominal <= hard")
		}
		if seen[b.Class] {
			return c, invalid("duplicate_class", field+".class", "class must be unique")
		}
		seen[b.Class] = true
		if b.Hard > b.Nominal && c.Cohort == "" {
			return c, invalid("missing_cohort", field, "borrowing requires a cohort")
		}
		for k, v := range b.NodeLabels {
			if len(validation.IsQualifiedName(k)) > 0 || len(validation.IsValidLabelValue(v)) > 0 {
				return c, invalid("invalid_budget", field+".nodeLabels", "invalid Kubernetes label")
			}
		}
	}
	for name := range c.Charts {
		known := false
		for _, n := range chartNames {
			known = known || n == name
		}
		if !known {
			return c, invalid("invalid_source", "charts."+name, "unknown service")
		}
	}
	for _, name := range chartNames {
		ch, ok := c.Charts[name]
		source, parseErr := url.Parse(ch.URL)
		if !ok || parseErr != nil || source.Scheme != "https" || source.Host == "" || source.User != nil || !revisionPattern.MatchString(ch.Revision) || ch.Path == "" || strings.HasPrefix(ch.Path, "/") || strings.Contains(ch.Path, "..") || ch.Version == "" {
			return c, invalid("invalid_source", "charts."+name, "requires HTTPS Git URL, 40-hex commit, relative chart path and version")
		}
	}
	if err := validateKueueConfig(c.Charts[kueueChart].Values); err != nil {
		return c, err
	}
	return c, nil
}

func labels(tenant string) map[string]string {
	return map[string]string{api.LabelManaged: "true", api.LabelTenant: tenant, Label: "true"}
}

func validateKueueConfig(values map[string]any) error {
	cfg, _ := values["managerConfig"].(map[string]any)
	raw, exists := cfg["controllerManagerConfigYaml"]
	if !exists {
		return nil
	}
	text, ok := raw.(string)
	if !ok {
		return invalid("invalid_kueue_config", "charts.kueue.values", "controllerManagerConfigYaml must be a YAML string")
	}
	var parsed map[string]any
	if err := yaml.UnmarshalStrict([]byte(text), &parsed); err != nil {
		return invalid("invalid_kueue_config", "charts.kueue.values", err.Error())
	}
	if parsed == nil {
		return invalid("invalid_kueue_config", "charts.kueue.values", "manager configuration must be a YAML mapping")
	}
	return nil
}
