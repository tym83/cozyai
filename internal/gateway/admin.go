package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"github.com/google/uuid"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	ai "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/gateway/apierr"
	"github.com/tym83/cozyai/internal/gateway/keys"
	"github.com/tym83/cozyai/internal/identity"
	"github.com/tym83/cozyai/internal/store"
)

type Admin struct {
	Tenant      string
	ValidateKey func(context.Context, string, ai.APIKeySpec) error
	Store       store.APIKeys
	Cache       *keys.Cache
	Auth        identity.Authenticator
	Authorizer  identity.Authorizer
	MaxTTL      time.Duration
	Audit       *Audit
}
type keyView struct {
	ID        string        `json:"id"`
	Name      string        `json:"name"`
	Prefix    string        `json:"prefix"`
	Tenant    string        `json:"tenant"`
	Spec      ai.APIKeySpec `json:"spec"`
	CreatedAt time.Time     `json:"createdAt"`
	RevokedAt *time.Time    `json:"revokedAt,omitempty"`
	Source    string        `json:"source"`
	Key       string        `json:"key,omitempty"`
}

func view(k store.APIKey) keyView {
	s := ai.APIKeySpec{Owner: ai.APIKeyOwner{Kind: k.OwnerKind, Name: k.Owner}, Project: k.Project, Component: k.Component, AISystem: k.AISystem, AgentPolicy: k.AgentPolicy, AllowedModels: k.AllowedModels, Limits: ai.APIKeyLimits{RequestsPerMinute: k.RPMLimit, TokensPerMinute: k.TPMLimit, MaxConcurrency: k.MaxConcurrency}}
	if k.ExpiresAt != nil {
		v := metav1.NewTime(*k.ExpiresAt)
		s.ExpiresAt = &v
	}
	if k.Budget != nil {
		s.Budget = &ai.Budget{Amount: ai.Amount(*k.Budget), Period: ai.BudgetPeriod(k.BudgetPeriod)}
	}
	for _, p := range k.AllowedCIDRs {
		s.AllowedCIDRs = append(s.AllowedCIDRs, p.String())
	}
	return keyView{ID: k.ID, Name: k.Name, Prefix: k.Prefix, Tenant: k.Tenant, Spec: s, CreatedAt: k.CreatedAt, RevokedAt: k.RevokedAt, Source: k.Source}
}

func (a *Admin) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if a.Auth == nil || a.Authorizer == nil {
		apierr.Write(w, apierr.ErrInvalidAPIKey)
		return
	}
	u, err := a.Auth.Authenticate(r.Context(), bearer(r))
	if err != nil {
		apierr.Write(w, apierr.ErrInvalidAPIKey)
		return
	}
	observed := &responseStatus{ResponseWriter: w, status: 200}
	w = observed
	defer func() {
		if a.Audit != nil {
			a.Audit.Record(uuid.NewString(), "keys."+strings.ToLower(r.Method), u.Subject, r.Header.Get("X-Tenant"), "apikeys", observed.status)
		}
	}()
	tenant := r.Header.Get("X-Tenant")
	if tenant == "" {
		tenant, err = u.TenantFor("")
		if err != nil {
			apierr.Write(w, apierr.New(400, apierr.CodeInvalidRequest, "X-Tenant is required"))
			return
		}
	}
	if a.Tenant != "" && tenant != a.Tenant {
		writeError(w, apierr.New(403, apierr.CodeForbidden, "dedicated gateway tenant mismatch"))
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/admin/v1/keys")
	id = strings.TrimPrefix(id, "/")
	verb := ""
	switch r.Method {
	case "GET":
		verb = "get"
		if id == "" {
			verb = "list"
		}
	case "POST":
		verb = "create"
	case "DELETE":
		verb = "delete"
	default:
		w.WriteHeader(405)
		return
	}
	allowed, err := a.Authorizer.Allowed(r.Context(), u, verb, tenant)
	if err != nil || !allowed {
		apierr.Write(w, apierr.New(403, apierr.CodeForbidden, "key administration is not permitted"))
		return
	}
	switch {
	case r.Method == "GET" && id == "":
		list, err := a.Store.ListByTenant(r.Context(), tenant)
		if err != nil {
			writeError(w, err)
			return
		}
		out := []keyView{}
		for _, k := range list {
			out = append(out, view(k))
		}
		writeJSON(w, 200, map[string]any{"object": "list", "data": out})
	case r.Method == "POST" && id == "":
		var body struct {
			Name string        `json:"name"`
			Spec ai.APIKeySpec `json:"spec"`
		}
		if err = json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&body); err != nil {
			writeError(w, apierr.New(400, apierr.CodeInvalidRequest, "invalid key specification"))
			return
		}
		s := body.Spec
		if s.Owner.Name == "" || body.Name == "" || s.SecretTarget != nil || s.ExternalSecretRef != nil || (s.Owner.Kind != "" && s.Owner.Kind != "user" && s.Owner.Kind != "service") {
			writeError(w, apierr.New(400, apierr.CodeInvalidRequest, "name and owner are required; material targets are only supported by APIKey objects"))
			return
		}
		if s.Owner.Kind == "" {
			s.Owner.Kind = "service"
		}
		if s.ExpiresAt != nil && !s.ExpiresAt.After(time.Now()) {
			writeError(w, apierr.New(400, apierr.CodeInvalidRequest, "expiresAt must be in the future"))
			return
		}
		if a.MaxTTL > 0 && (s.ExpiresAt == nil || s.ExpiresAt.After(time.Now().Add(a.MaxTTL))) {
			writeError(w, apierr.New(400, apierr.CodeInvalidRequest, "expiresAt exceeds the maximum key lifetime"))
			return
		}
		if (s.Limits.RequestsPerMinute != nil && *s.Limits.RequestsPerMinute < 1) || (s.Limits.TokensPerMinute != nil && *s.Limits.TokensPerMinute < 1) || (s.Limits.MaxConcurrency != nil && *s.Limits.MaxConcurrency < 1) {
			writeError(w, apierr.New(400, apierr.CodeInvalidRequest, "limits must be positive"))
			return
		}
		k := store.APIKey{ID: uuid.NewString(), Name: body.Name, Tenant: tenant, Owner: s.Owner.Name, OwnerKind: s.Owner.Kind, Project: s.Project, Component: s.Component, AISystem: s.AISystem, AgentPolicy: s.AgentPolicy, AllowedModels: s.AllowedModels, RPMLimit: s.Limits.RequestsPerMinute, TPMLimit: s.Limits.TokensPerMinute, MaxConcurrency: s.Limits.MaxConcurrency, CreatedAt: time.Now().UTC(), Source: store.KeySourceAPI}
		k.UpdatedAt = k.CreatedAt
		if s.ExpiresAt != nil {
			k.ExpiresAt = &s.ExpiresAt.Time
		}
		if s.Budget != nil {
			if !validBudget(s.Budget) {
				writeError(w, apierr.New(400, apierr.CodeInvalidRequest, "invalid budget"))
				return
			}
			b := store.Decimal(s.Budget.Amount)
			k.Budget = &b
			k.BudgetPeriod = string(s.Budget.Period)
		}
		for _, cidr := range s.AllowedCIDRs {
			p, e := netip.ParsePrefix(cidr)
			if e != nil {
				writeError(w, apierr.New(400, apierr.CodeInvalidRequest, "invalid CIDR"))
				return
			}
			k.AllowedCIDRs = append(k.AllowedCIDRs, p)
		}
		if a.ValidateKey != nil {
			if err := a.ValidateKey(r.Context(), tenant, s); err != nil {
				writeError(w, err)
				return
			}
		}
		material, prefix, e := keys.Generate()
		if e != nil {
			writeError(w, e)
			return
		}
		k.Prefix = prefix
		k.HMACKeyID = a.Cache.Keyring().Current()
		k.HMAC = a.Cache.Keyring().Sum(k.HMACKeyID, material)
		if err = a.Store.Create(r.Context(), k); err != nil {
			writeError(w, err)
			return
		}
		a.Cache.Put(k)
		v := view(k)
		v.Key = material
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, 201, v)
	case id != "" && (r.Method == "GET" || r.Method == "DELETE"):
		k, err := a.Store.Get(r.Context(), id)
		if err != nil || k.Tenant != tenant {
			writeError(w, apierr.New(404, apierr.CodeNotFound, "key not found"))
			return
		}
		if r.Method == "GET" {
			if r.URL.Query().Get("format") == "manifest" {
				v := view(k)
				writeJSON(w, 200, map[string]any{"apiVersion": "ai.aenix.io/v1alpha1", "kind": "APIKey", "metadata": map[string]string{"name": k.Name, "namespace": k.Tenant}, "spec": v.Spec})
			} else {
				writeJSON(w, 200, view(k))
			}
			return
		}
		if k.Source == store.KeySourceGitOps {
			writeError(w, apierr.New(409, apierr.CodeManagedByGitOps, "APIKey is managed from Git; change it in the repository"))
			return
		}
		now := time.Now().UTC()
		if err = a.Store.Revoke(r.Context(), id, now); err != nil {
			writeError(w, err)
			return
		}
		k.RevokedAt = &now
		a.Cache.Put(k)
		w.WriteHeader(204)
	default:
		w.WriteHeader(405)
	}
}
