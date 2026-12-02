// Package gpupod reconciles interactive workloads in tenant clusters.
package gpupod

import (
	"context"
	"fmt"
	"regexp"
	"sort"

	api "github.com/tym83/cozyai/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/version"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"
)

const CatalogName = "cozyai-gpupod-templates"

var digestImage = regexp.MustCompile(`^[^@\s]+@sha256:[0-9a-f]{64}$`)

// ResolveTemplate prefers provider CRs over ConfigMap entries with the same
// identity. Once pinned, even a deprecated version remains usable on restart.
func ResolveTemplate(ctx context.Context, c client.Reader, namespace string, ref api.TemplateRef, pinned bool) (*api.GPUPodTemplateSpec, error) {
	var list api.GPUPodTemplateList
	if err := c.List(ctx, &list); err != nil {
		return nil, err
	}
	entries := map[string]api.GPUPodTemplateSpec{}
	hidden := map[string]bool{}
	var cm corev1.ConfigMap
	if err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: CatalogName}, &cm); err == nil {
		var catalog []api.GPUPodTemplateSpec
		if err := yaml.UnmarshalStrict([]byte(cm.Data["templates.yaml"]), &catalog); err != nil {
			return nil, fmt.Errorf("decode catalog: %w", err)
		}
		for _, t := range catalog {
			if t.ID == ref.ID {
				if _, ok := entries[t.Version]; ok {
					return nil, fmt.Errorf("duplicate catalog template %s/%s", t.ID, t.Version)
				}
				entries[t.Version] = t
			}
		}
	} else if client.IgnoreNotFound(err) != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for _, t := range list.Items {
		if t.Spec.ID != ref.ID {
			continue
		}
		if seen[t.Spec.Version] {
			return nil, fmt.Errorf("ambiguous template %s/%s", ref.ID, t.Spec.Version)
		}
		seen[t.Spec.Version] = true
		entries[t.Spec.Version] = t.Spec
		hidden[t.Spec.Version] = t.Labels[api.LabelDeprecated] == "true"
	}
	var candidates []api.GPUPodTemplateSpec
	for v, t := range entries {
		if (ref.Version == "" || ref.Version == v) && (pinned || !hidden[v]) {
			candidates = append(candidates, t)
		}
	}
	if len(candidates) == 0 {
		return nil, fmt.Errorf("template %s/%s unavailable", ref.ID, ref.Version)
	}
	sort.Slice(candidates, func(i, j int) bool {
		a, ea := version.ParseGeneric(candidates[i].Version)
		b, eb := version.ParseGeneric(candidates[j].Version)
		if ea == nil && eb == nil && !a.EqualTo(b) {
			return b.LessThan(a)
		}
		return candidates[i].Version > candidates[j].Version
	})
	t := candidates[0]
	if !digestImage.MatchString(t.Image) {
		return nil, fmt.Errorf("template %s/%s image must be pinned by sha256", t.ID, t.Version)
	}
	return &t, nil
}

func effectiveSpec(p *api.GPUPod, t *api.GPUPodTemplateSpec) api.GPUPodSpec {
	s := *p.Spec.DeepCopy()
	if t == nil {
		return s
	}
	s.Image = t.Image
	if s.Command == nil {
		s.Command = append([]string(nil), t.Command...)
	}
	if s.Args == nil {
		s.Args = append([]string(nil), t.Args...)
	}
	if s.Ports == nil {
		s.Ports = append([]api.PodPort(nil), t.Ports...)
	}
	if s.ContainerDisk.IsZero() && t.ContainerDisk != nil {
		s.ContainerDisk = t.ContainerDisk.DeepCopy()
	}
	if s.NetworkVolume != nil && s.NetworkVolume.MountPath == "" {
		s.NetworkVolume.MountPath = t.VolumeMountPath
	}
	env := make([]api.EnvVar, 0, len(t.Env)+len(s.Env))
	overrides := map[string]bool{}
	for _, e := range s.Env {
		overrides[e.Name] = true
	}
	for _, e := range t.Env {
		if !overrides[e.Name] {
			v := e.Value
			env = append(env, api.EnvVar{Name: e.Name, Value: &v})
		}
	}
	s.Env = append(env, s.Env...)
	return s
}
