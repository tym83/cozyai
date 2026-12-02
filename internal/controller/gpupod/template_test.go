package gpupod

import (
	"os"
	"testing"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/controller/core"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"
)

func TestCatalog(t *testing.T) {
	data, err := os.ReadFile("../../../charts/cozyai-platform/files/gpupod-templates.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var entries []api.GPUPodTemplateSpec
	if err := yaml.UnmarshalStrict(data, &entries); err != nil {
		t.Fatal(err)
	}
	if len(entries) != 5 {
		t.Fatalf("want five catalog entries, got %d", len(entries))
	}
	h := newHarness(t)
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: CatalogName, Namespace: core.DefaultControllerNamespace}, Data: map[string]string{"templates.yaml": string(data)}}
	if err := h.mgmt.Create(ctx, cm); err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		got, err := ResolveTemplate(ctx, h.mgmt, cm.Namespace, api.TemplateRef{ID: entry.ID}, false)
		if err != nil {
			t.Fatal(err)
		}
		if got.Image != entry.Image || !digestImage.MatchString(got.Image) {
			t.Fatal(got)
		}
	}
}

func TestTemplateResolution(t *testing.T) {
	for _, tc := range []struct {
		name       string
		versions   []string
		deprecated bool
		pinned     bool
		ref        string
		want       string
		fail       bool
	}{
		{name: "numeric latest", versions: []string{"2.9.0", "2.10.0"}, want: "2.10.0"},
		{name: "explicit", versions: []string{"1.0.0", "2.0.0"}, ref: "1.0.0", want: "1.0.0"},
		{name: "hidden", versions: []string{"1.0.0"}, deprecated: true, fail: true},
		{name: "existing hidden", versions: []string{"1.0.0"}, deprecated: true, pinned: true, ref: "1.0.0", want: "1.0.0"},
		{name: "duplicate", versions: []string{"1.0.0", "1.0.0"}, fail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			for i, v := range tc.versions {
				entry := &api.GPUPodTemplate{ObjectMeta: metav1.ObjectMeta{Name: []string{"one", "two"}[i]}, Spec: api.GPUPodTemplateSpec{ID: "test", Version: v, Image: pinnedImage}}
				if tc.deprecated {
					entry.Labels = map[string]string{api.LabelDeprecated: "true"}
				}
				if err := h.mgmt.Create(ctx, entry); err != nil {
					t.Fatal(err)
				}
			}
			got, err := ResolveTemplate(ctx, h.mgmt, "cozy-ai", api.TemplateRef{ID: "test", Version: tc.ref}, tc.pinned)
			if tc.fail {
				if err == nil {
					t.Fatal("expected resolution failure")
				}
				return
			}
			if err != nil || got.Version != tc.want {
				t.Fatal(got, err)
			}
		})
	}
}

func TestRenderValidationAndOverrides(t *testing.T) {
	h := newHarness(t)
	value := "override"
	h.p.Spec.Env = []api.EnvVar{{Name: "A", Value: &value}, {Name: "SECRET", SecretKeyRef: &api.SecretKeyRef{Name: "remote-secret", Key: "token"}}}
	spec := effectiveSpec(h.p, &api.GPUPodTemplateSpec{Image: pinnedImage, Env: []api.TemplateEnv{{Name: "A", Value: "default"}, {Name: "B", Value: "kept"}}, Command: []string{"sleep"}, Args: []string{"infinity"}})
	compute, err := core.ResolveCompute(ctx, h.mgmt, nil, h.p.Spec.CPU)
	if err != nil {
		t.Fatal(err)
	}
	pod, _, err := Render(h.p, spec, compute, "", h.p.Namespace, h.r.Config)
	if err != nil {
		t.Fatal(err)
	}
	env := pod.Spec.Containers[0].Env
	if len(env) != 3 || env[1].Value != "override" || env[2].ValueFrom.SecretKeyRef.Name != "remote-secret" {
		t.Fatal(env)
	}
	for _, tc := range []struct {
		name   string
		modify func(*api.GPUPodSpec, *Config)
	}{
		{"missing tls", func(s *api.GPUPodSpec, c *Config) { c.ClusterIssuer = "" }},
		{"invalid host", func(s *api.GPUPodSpec, c *Config) { c.ProxyDomain = "https://wrong" }},
		{"duplicate port", func(s *api.GPUPodSpec, c *Config) { s.Ports = append(s.Ports, s.Ports[0]) }},
		{"missing shared SSH address", func(s *api.GPUPodSpec, c *Config) {
			s.SSHPublicKeys = []string{"ssh-ed25519 key"}
			c.SSHAddress = ""
		}},
		{"ssh newline", func(s *api.GPUPodSpec, c *Config) { s.SSHPublicKeys = []string{"ssh-ed25519 key\ncommand=bad"} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := *spec.DeepCopy()
			c := h.r.Config
			tc.modify(&s, &c)
			if _, _, err := Render(h.p, s, compute, "", h.p.Namespace, c); err == nil {
				t.Fatal("expected validation failure")
			}
		})
	}
}
