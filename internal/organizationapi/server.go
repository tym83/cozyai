// Package organizationapi exposes tenant-confined, read-only enterprise views.
package organizationapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	ai "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/gateway/apierr"
	"github.com/tym83/cozyai/internal/identity"
	"github.com/tym83/cozyai/internal/store"
)

// Usage reads aggregate consumption for one tier tenant.
type Usage interface {
	SumByTenant(context.Context, string, time.Time, time.Time) ([]store.TokenTotals, error)
}

// Server serves organization inventory authorized by a human user token.
type Server struct {
	Reader    client.Reader
	Auth      identity.Authenticator
	Corporate *identity.Requests
	Keys      store.APIKeys
	Usage     Usage
	// Tenant restricts a dedicated gateway to its configured tier.
	Tenant string
}

const (
	resourceSystems     = "systems"
	resourceEvaluations = "evaluations"
	resourceUsage       = "usage"
)

var orgName = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,40}[a-z0-9])?$`)

func permitted(u identity.User, org, resource string) bool {
	if u.ServiceAccount || u.Subject == "" {
		return false
	}
	for _, group := range u.Groups {
		group = strings.TrimPrefix(group, "/")
		for _, role := range []string{"developer", "platform", "approver", "auditor", "finance"} {
			if group != "aep-"+org+"-"+role {
				continue
			}
			switch role {
			case "developer", "platform", "approver":
				return true
			case "auditor":
				if resource == resourceSystems || resource == resourceEvaluations {
					return true
				}
			case "finance":
				if resource == resourceUsage {
					return true
				}
			}
		}
	}
	return false
}

func fail(w http.ResponseWriter, status int, code string) {
	apierr.Write(w, apierr.New(status, code, "organization AI request refused"))
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) != 5 || parts[0] != "v1" || parts[1] != "organizations" || parts[3] != "ai" || !orgName.MatchString(parts[2]) {
		fail(w, 404, "not_found")
		return
	}
	org, resource := parts[2], parts[4]
	switch resource {
	case "models", "endpoints", "keys", resourceSystems, resourceEvaluations, resourceUsage:
	default:
		fail(w, 404, "not_found")
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		fail(w, 405, "read_only")
		return
	}
	u, err := s.authenticate(r)
	if err != nil {
		fail(w, 401, "invalid_token")
		return
	}

	if !permitted(u, org, resource) {
		fail(w, 403, "forbidden")
		return
	}
	tier := r.URL.Query().Get("tier")
	if tier == "" {
		tier = "nonprod"
	}
	if tier != "prod" && tier != "nonprod" {
		fail(w, 400, "invalid_tier")
		return
	}
	ns := "tenant-" + org + "-" + tier
	if s.Tenant != "" && ns != s.Tenant {
		fail(w, 403, "forbidden")
		return
	}
	data, err := s.inventory(r, ns, resource)
	if err != nil {
		ae, ok := errors.AsType[*apierr.Error](err)
		if ok {
			fail(w, ae.Status, ae.Code)
			return
		}
		fail(w, 503, "organization_data_unavailable")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "organization": org, "tier": tier, "data": data})
}

func (s *Server) authenticate(r *http.Request) (identity.User, error) {
	switch {
	case s.Corporate != nil:
		u, err := s.Corporate.Authenticate(r)
		if err != nil {
			return u, fmt.Errorf("corporate authentication: %w", err)
		}
		return u, nil
	case s.Auth != nil:
		fields := strings.Fields(r.Header.Get("Authorization"))
		if len(fields) != 2 || !strings.EqualFold(fields[0], "Bearer") {
			return identity.User{}, errors.New("invalid bearer token")
		}
		u, err := s.Auth.Authenticate(r.Context(), fields[1])
		if err != nil {
			return u, fmt.Errorf("user authentication: %w", err)
		}
		return u, nil
	default:
		return identity.User{}, errors.New("authentication unavailable")
	}
}

func (s *Server) inventory(r *http.Request, ns, resource string) (any, error) {
	var data any
	var err error
	switch resource {
	case resourceUsage:
		if s.Usage == nil {
			return nil, inventoryUnavailable("usage_unavailable")
		}
		now := time.Now().UTC()
		from := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
		data, err = s.Usage.SumByTenant(r.Context(), ns, from, now)
	case "keys":
		// Explicit projection excludes material, HMAC, Secret references, arbitrary
		// annotations, and managedFields (which can contain historical manifests).
		var keys []store.APIKey
		if s.Keys == nil {
			return nil, inventoryUnavailable("keys_unavailable")
		}
		keys, err = s.Keys.ListByTenant(r.Context(), ns)
		out := []any{}
		for _, k := range keys {
			out = append(out, map[string]any{"name": k.Name, "id": k.ID, "prefix": k.Prefix, "owner": k.Owner, "allowedModels": k.AllowedModels, "expiresAt": k.ExpiresAt, "revokedAt": k.RevokedAt})
		}
		data = out
	default:
		var list client.ObjectList
		switch resource {
		case "models":
			list = &ai.ModelList{}
		case "endpoints":
			list = &ai.InferenceEndpointList{}
		case resourceSystems:
			list = &ai.AISystemList{}
		case resourceEvaluations:
			list = &ai.EvaluationList{}
		}
		err = s.Reader.List(r.Context(), list, client.InNamespace(ns))
		out := []any{}
		if err == nil {
			err = meta.EachListItem(list, func(item runtime.Object) error {
				switch v := item.(type) {
				case *ai.Model:
					out = append(out, summary(v, map[string]any{"phase": v.Status.Phase, "digest": v.Status.Digest, "observedGeneration": v.Status.ObservedGeneration}))
				case *ai.InferenceEndpoint:
					out = append(out, summary(v, map[string]any{"state": v.Status.State, "observedGeneration": v.Status.ObservedGeneration}))
				case *ai.AISystem:
					out = append(out, summary(v, map[string]any{"riskClass": v.Spec.RiskClass}))
				case *ai.Evaluation:
					out = append(out, summary(v, map[string]any{"phase": v.Status.Phase, "scores": v.Status.Scores}))
				}
				return nil
			})
		}
		data = out
	}
	if err != nil {
		return nil, fmt.Errorf("organization inventory: %w", err)
	}
	return data, nil
}

// summary deliberately exposes no arbitrary object metadata or Secret references.
func summary(o metav1.Object, status any) map[string]any {
	return map[string]any{"name": o.GetName(), "namespace": o.GetNamespace(), "generation": o.GetGeneration(), "readOnly": true, "managedBy": o.GetAnnotations()[ai.AnnotationManagedBy], "status": status}
}

func inventoryUnavailable(code string) *apierr.Error {
	return apierr.New(503, code, "organization inventory unavailable")
}
