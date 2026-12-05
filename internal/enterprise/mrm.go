package enterprise

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	rbac "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/tym83/cozyai/api/v1alpha1"
)

// Evidence carries an explicit source and snapshot timestamp, never a compliance verdict.
type Evidence struct {
	Schema      string    `json:"schema"`
	Namespace   string    `json:"namespace"`
	GeneratedAt time.Time `json:"generatedAt"`
	Source      string    `json:"source"`
	Records     any       `json:"records"`
	Limitations []string  `json:"limitations"`
}

// Report records evidence provenance and collection time.
func Report(schema, ns, source string, records any, limitations ...string) Evidence {
	return Evidence{Schema: schema, Namespace: ns, GeneratedAt: time.Now().UTC(), Source: source, Records: records, Limitations: limitations}
}

// RMFMapping relates an RMF function to platform objects and evidence.
type RMFMapping struct {
	Function string   `json:"function"`
	RMF      string   `json:"rmf"`
	GenAI    string   `json:"ai6001"`
	Objects  []string `json:"objects"`
	Evidence []string `json:"evidence"`
}

// RMF maps the four risk-management functions to inventory evidence.
func RMF(systems []api.AISystem) []RMFMapping {
	refs := []string{}
	evaluations := []string{}
	for _, s := range systems {
		refs = append(refs, s.Namespace+"/"+s.Name)
		for _, e := range s.Status.Evaluations {
			evaluations = append(evaluations, s.Namespace+"/"+e)
		}
	}
	sort.Strings(refs)
	sort.Strings(evaluations)
	return []RMFMapping{
		{"Govern", "GOVERN 1; GOVERN 2", "Govern: organizational policies and accountability", []string{"AISystem.spec.owner", "AISystem.spec.modelRisk", "ChangeRequest.status.approvals"}, refs},
		{"Map", "MAP 1; MAP 2", "Map: intended use, context and GAI risks", []string{"AISystem.spec.purpose", "AISystem.spec.riskClass", "AISystem.status.relationships"}, refs},
		{"Measure", "MEASURE 2; MEASURE 3", "Measure: pre-deployment testing and ongoing measurement", []string{"Evaluation.status.scores", "EvaluationSchedule.spec.monitoring"}, evaluations},
		{"Manage", "MANAGE 1; MANAGE 4", "Manage: risk treatment and incident response", []string{"AISystem.status.conditions", "EvaluationSchedule.status.conditions", "ChangeRequest"}, refs},
	}
}

// AccessGrant expands a binding subject into its effective Kubernetes rules.
type AccessGrant struct {
	Binding string            `json:"binding"`
	Scope   string            `json:"scope"`
	Subject rbac.Subject      `json:"subject"`
	Role    rbac.RoleRef      `json:"role"`
	Rules   []rbac.PolicyRule `json:"rules"`
}

// AccessReview expands both namespace and cluster bindings. Missing roles and
// denied cluster reads fail the export instead of silently understating rights.
func AccessReview(ctx context.Context, c client.Reader, ns string) ([]AccessGrant, error) {
	if ns == "" {
		return nil, errors.New("namespace required")
	}
	var bindings rbac.RoleBindingList
	var clusters rbac.ClusterRoleBindingList
	if err := c.List(ctx, &bindings, client.InNamespace(ns)); err != nil {
		return nil, err
	}
	if err := c.List(ctx, &clusters); err != nil {
		return nil, err
	}
	out := []AccessGrant{}
	add := func(name, scope string, ref rbac.RoleRef, subjects []rbac.Subject) error {
		var rules []rbac.PolicyRule
		switch ref.Kind {
		case "Role":
			var role rbac.Role
			if err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: ref.Name}, &role); err != nil {
				return err
			}
			rules = role.Rules
		case "ClusterRole":
			var role rbac.ClusterRole
			if err := c.Get(ctx, client.ObjectKey{Name: ref.Name}, &role); err != nil {
				return err
			}
			rules = role.Rules
		default:
			return fmt.Errorf("unsupported role kind %q", ref.Kind)
		}
		for _, subject := range subjects {
			out = append(out, AccessGrant{Binding: name, Scope: scope, Subject: subject, Role: ref, Rules: rules})
		}
		return nil
	}
	for _, b := range bindings.Items {
		if err := add(ns+"/"+b.Name, ns, b.RoleRef, b.Subjects); err != nil {
			return nil, err
		}
	}
	for _, b := range clusters.Items {
		if err := add(b.Name, "cluster", b.RoleRef, b.Subjects); err != nil {
			return nil, err
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a, _ := json.Marshal(out[i])
		b, _ := json.Marshal(out[j])
		return string(a) < string(b)
	})
	return out, nil
}

// ChangeEvidence records retained AEP change and approval metadata.
type ChangeEvidence struct {
	Name            string         `json:"name"`
	UID             string         `json:"uid"`
	ResourceVersion string         `json:"resourceVersion"`
	CreatedAt       string         `json:"createdAt"`
	Requester       string         `json:"requester"`
	Operation       string         `json:"operation"`
	Target          map[string]any `json:"target"`
	DesiredSHA256   string         `json:"desiredSHA256"`
	Phase           string         `json:"phase"`
	Approvals       []any          `json:"approvals"`
	Conditions      []any          `json:"conditions"`
}

// ChangeEvidenceForPeriod reads AEP ChangeRequests through the Kubernetes API,
// never AEP tables. The interval is [from,to); include creation, approval or
// phase transition in the interval, including changes created before it.
func ChangeEvidenceForPeriod(ctx context.Context, c client.Reader, org string, from, to time.Time) ([]ChangeEvidence, error) {
	if org == "" || !from.Before(to) {
		return nil, errors.New("organization and increasing period are required")
	}
	out := []ChangeEvidence{}
	token := ""
	for {
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(schema.GroupVersionKind{Group: "aep.aenix.io", Version: "v1alpha1", Kind: "ChangeRequestList"})
		if err := c.List(ctx, list, client.InNamespace("tenant-"+org), client.Limit(500), client.Continue(token)); err != nil {
			return nil, err
		}
		for _, obj := range list.Items {
			record, err := changeEvidence(obj, org, from, to)
			if err != nil {
				return nil, err
			}
			if record != nil {
				out = append(out, *record)
			}
		}
		next := list.GetContinue()
		if next == "" {
			break
		}
		if next == token {
			return nil, errors.New("non-advancing pagination")
		}
		token = next
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func changeEvidence(obj unstructured.Unstructured, org string, from, to time.Time) (*ChangeEvidence, error) {
	get := func(path ...string) string {
		value, _, _ := unstructured.NestedString(obj.Object, path...)
		return value
	}
	if get("spec", "organization") != org {
		return nil, errors.New("change organization mismatch")
	}
	if get("spec", "target", "environment") != "prod" {
		return nil, nil
	}
	created := get("metadata", "creationTimestamp")
	approvals, _, _ := unstructured.NestedSlice(obj.Object, "status", "approvals")
	conditions, _, _ := unstructured.NestedSlice(obj.Object, "status", "conditions")
	within := func(value string) bool {
		t, err := time.Parse(time.RFC3339Nano, value)
		return err == nil && !t.Before(from) && t.Before(to)
	}
	if !within(created) && !eventsWithin(approvals, "time", within) && !eventsWithin(conditions, "lastTransitionTime", within) {
		return nil, nil
	}
	target, _, _ := unstructured.NestedMap(obj.Object, "spec", "target")
	desired, _, _ := unstructured.NestedFieldNoCopy(obj.Object, "spec", "desired")
	payload, err := json.Marshal(desired)
	if err != nil {
		return nil, fmt.Errorf("hash change desired payload: %w", err)
	}
	return &ChangeEvidence{Name: obj.GetName(), UID: string(obj.GetUID()), ResourceVersion: obj.GetResourceVersion(), CreatedAt: created, Requester: get("spec", "requester"), Operation: get("spec", "operation"), Target: target, DesiredSHA256: fmt.Sprintf("%x", sha256.Sum256(payload)), Phase: get("status", "phase"), Approvals: approvals, Conditions: conditions}, nil
}

func eventsWithin(events []any, field string, within func(string) bool) bool {
	for _, event := range events {
		fields, ok := event.(map[string]any)
		if !ok {
			continue
		}
		timestamp, _ := fields[field].(string)
		if within(timestamp) {
			return true
		}
	}
	return false
}
