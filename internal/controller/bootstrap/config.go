// Package bootstrap installs the workload service set and projects GPU budgets.
package bootstrap

import (
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	api "github.com/tym83/cozyai/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/yaml"
)

const Label = "ai.aenix.io/bootstrap"
const SystemNamespace = "cozy-ai-system"

// Chart selects an immutable upstream Git revision and chart directory.
type Chart struct {
	URL      string         `json:"url"`
	Revision string         `json:"revision"`
	Path     string         `json:"path"`
	Version  string         `json:"version"`
	Values   map[string]any `json:"values,omitempty"`
}

// Budget is the sole input to both Kueue and the namespace hard quota.
// Borrowing fits inside Hard; on-demand pods share that same ceiling.
type Budget struct {
	Class      string            `json:"class"`
	Nominal    int64             `json:"nominal"`
	Hard       int64             `json:"hard"`
	NodeLabels map[string]string `json:"nodeLabels,omitempty"`
}
type Config struct {
	Tenant                 string           `json:"tenant"`
	MeterURL               string           `json:"meterURL"`
	MeterCredentialsSecret string           `json:"meterCredentialsSecret"`
	Cohort                 string           `json:"cohort,omitempty"`
	Budgets                []Budget         `json:"budgets"`
	Charts                 map[string]Chart `json:"charts"`
}

func Parse(cm *corev1.ConfigMap) (Config, error) {
	var c Config
	d := json.NewDecoder(strings.NewReader(cm.Data["config.json"]))
	d.DisallowUnknownFields()
	if err := d.Decode(&c); err != nil {
		return c, err
	}
	if len(validation.IsDNS1123Label(c.Tenant)) != 0 {
		return c, fmt.Errorf("invalid tenant namespace")
	}
	if cm.Name != c.Tenant {
		return c, fmt.Errorf("bootstrap ConfigMap name must equal tenant")
	}
	u, parseErr := url.Parse(c.MeterURL)
	if parseErr != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Path != "/internal/meter/v1/intervals" {
		return c, fmt.Errorf("meterURL must use the public HTTPS ingest path")
	}
	if c.MeterCredentialsSecret == "" {
		return c, fmt.Errorf("meterCredentialsSecret is required")
	}
	seen := map[string]bool{}
	for _, b := range c.Budgets {
		if len(validation.IsDNS1123Label(b.Class)) != 0 || seen[b.Class] || b.Nominal < 0 || b.Hard < b.Nominal {
			return c, fmt.Errorf("invalid or duplicate budget %q", b.Class)
		}
		seen[b.Class] = true
		if b.Hard > b.Nominal && c.Cohort == "" {
			return c, fmt.Errorf("borrowing requires a cohort")
		}
	}
	for _, name := range []string{"kueue", "agent-sandbox", "meter-agent", "spegel"} {
		ch, ok := c.Charts[name]
		if !ok || ch.URL == "" || !regexp.MustCompile(`^[a-f0-9]{40}$`).MatchString(ch.Revision) || ch.Path == "" || ch.Version == "" {
			return c, fmt.Errorf("%s requires a pinned Git chart source, path and version", name)
		}
	}
	if cfg, ok := c.Charts["kueue"].Values["managerConfig"].(map[string]any); ok {
		if raw, exists := cfg["controllerManagerConfigYaml"]; exists {
			text, ok := raw.(string)
			if !ok {
				return c, fmt.Errorf("Kueue controllerManagerConfigYaml must be a YAML string")
			}
			parsed := map[string]any{}
			if err := yaml.UnmarshalStrict([]byte(text), &parsed); err != nil {
				return c, fmt.Errorf("Kueue configuration: %w", err)
			}
		}
	}
	return c, nil
}
func labels(tenant string) map[string]string {
	return map[string]string{api.LabelManaged: "true", api.LabelTenant: tenant, Label: "true"}
}
