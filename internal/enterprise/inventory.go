// Package enterprise builds tenant-scoped inventory views from Kubernetes.
package enterprise

import (
	"context"
	api "github.com/tym83/cozyai/api/v1alpha1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sort"
)

type ShadowAI struct {
	Keys   []string `json:"keys"`
	Models []string `json:"models"`
}
type Inventory struct {
	Systems []api.AISystem `json:"systems"`
	Shadow  ShadowAI       `json:"shadow"`
}

// Discover never crosses tenant namespaces. Missing optional RAG/fine-tune APIs
// are allowed; authorization and transport failures are returned to the caller.
func Discover(ctx context.Context, c client.Reader, ns string) (Inventory, error) {
	out := Inventory{Shadow: ShadowAI{Keys: []string{}, Models: []string{}}}
	var systems api.AISystemList
	var keys api.APIKeyList
	var endpoints api.InferenceEndpointList
	var models api.ModelList
	var evaluations api.EvaluationList
	for _, list := range []client.ObjectList{&systems, &keys, &endpoints, &models, &evaluations} {
		if err := c.List(ctx, list, client.InNamespace(ns)); err != nil {
			return out, err
		}
	}
	out.Systems = systems.Items
	byName := map[string]*api.AISystem{}
	usedModels := map[string]bool{}
	for i := range out.Systems {
		s := &out.Systems[i]
		s.Status.Relationships = nil
		s.Status.Evaluations = nil
		s.Status.EvaluationResults = nil
		byName[s.Name] = s
	}
	add := func(system, kind, name, relation, target string) bool {
		s := byName[system]
		if s == nil {
			return false
		}
		s.Status.Relationships = append(s.Status.Relationships, api.AIRelationship{Kind: kind, Name: name, Relation: relation, Target: target})
		return true
	}
	for _, key := range keys.Items {
		if !add(key.Spec.AISystem, "APIKey", key.Name, "caller", key.Spec.Owner.Kind+"/"+key.Spec.Owner.Name) {
			out.Shadow.Keys = append(out.Shadow.Keys, key.Name)
			continue
		}
		for _, ep := range endpoints.Items {
			if ep.Spec.Publish == nil {
				continue
			}
			allowed := len(key.Spec.AllowedModels) == 0
			for _, m := range key.Spec.AllowedModels {
				if m == ep.Spec.Publish.Name {
					allowed = true
				}
			}
			if allowed {
				add(key.Spec.AISystem, "APIKey", key.Name, "endpoint", ep.Name)
				for _, rev := range ep.Spec.Revisions {
					add(key.Spec.AISystem, "InferenceEndpoint", ep.Name, "model", rev.Model.Kind+"/"+rev.Model.Name)
					usedModels[rev.Model.Name] = true
				}
			}
		}
	}
	for _, ep := range endpoints.Items {
		for _, rev := range ep.Spec.Revisions {
			if add(ep.Labels[api.LabelAISystem], "InferenceEndpoint", ep.Name, "model", rev.Model.Kind+"/"+rev.Model.Name) {
				usedModels[rev.Model.Name] = true
			}
		}
	}
	for _, model := range models.Items {
		if add(model.Labels[api.LabelAISystem], "Model", model.Name, "model", model.Name) {
			usedModels[model.Name] = true
		}
		if !usedModels[model.Name] {
			out.Shadow.Models = append(out.Shadow.Models, model.Name)
		}
	}
	for _, e := range evaluations.Items {
		if s := byName[e.Spec.AISystem]; s != nil {
			s.Status.Evaluations = append(s.Status.Evaluations, e.Name)
			s.Status.EvaluationResults = append(s.Status.EvaluationResults, api.EvaluationSummary{Name: e.Name, Revision: e.Spec.Revision, Phase: e.Status.Phase, Scores: e.Status.Scores})
		}
	}
	// These optional producers use the common AISystem label and object references.
	for _, kind := range []string{"RAGCollection", "Dataset", "FineTune"} {
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(schema.GroupVersionKind{Group: api.GroupVersion.Group, Version: api.GroupVersion.Version, Kind: kind + "List"})
		if err := c.List(ctx, list, client.InNamespace(ns)); err != nil {
			if meta.IsNoMatchError(err) {
				continue
			}
			return out, err
		}
		for _, obj := range list.Items {
			system := obj.GetLabels()[api.LabelAISystem]
			if kind == "FineTune" {
				for _, field := range []string{"baseModel", "dataset", "outputModel"} {
					value, _, _ := unstructured.NestedString(obj.Object, "spec", field)
					if value != "" {
						add(system, kind, obj.GetName(), "lineage", field+":"+value)
					}
				}
			} else {
				sources, _, _ := unstructured.NestedStringSlice(obj.Object, "spec", "sources")
				for _, source := range sources {
					add(system, kind, obj.GetName(), "source", source)
				}
			}
		}
	}
	for i := range out.Systems {
		s := &out.Systems[i]
		sort.Slice(s.Status.Relationships, func(i, j int) bool {
			a, b := s.Status.Relationships[i], s.Status.Relationships[j]
			return a.Kind+a.Name+a.Relation+a.Target < b.Kind+b.Name+b.Relation+b.Target
		})
		sort.Strings(s.Status.Evaluations)
	}
	sort.Strings(out.Shadow.Keys)
	sort.Strings(out.Shadow.Models)
	sort.Slice(out.Systems, func(i, j int) bool { return out.Systems[i].Name < out.Systems[j].Name })
	return out, nil
}
