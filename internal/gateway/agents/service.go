package agents

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	ai "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/gateway/apierr"
	"github.com/tym83/cozyai/internal/gateway/guardrails"
	"github.com/tym83/cozyai/internal/identity"
	"github.com/tym83/cozyai/internal/store"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type Service struct {
	// Reader must be a direct API reader, never an informer cache.
	Reader     client.Reader
	Guard      guardrails.Hook
	Audit      Audit
	Limits     Limiter
	Exchange   Exchanger
	MCP        ToolCaller
	Identity   identity.Authenticator
	Models     ModelCaller
	Accounting Accounting
}

type ToolRequest struct {
	Server    string          `json:"server"`
	Tool      string          `json:"tool"`
	Arguments json.RawMessage `json:"arguments"`
}

func (s *Service) policy(ctx context.Context, k store.APIKey, agent string) (*ai.AgentPolicy, *ai.AgentBinding, error) {
	if s.Reader == nil || k.Tenant == "" || k.ID == "" {
		return nil, nil, ErrUnavailable
	}

	if k.AgentPolicy != agent && !strings.HasPrefix(k.ID, "identity-") {
		return nil, nil, ErrDenied
	}
	var usage ai.UsagePolicy
	if err := s.Reader.Get(ctx, types.NamespacedName{Namespace: k.Tenant, Name: "default"}, &usage); err != nil && !apierrors.IsNotFound(err) {
		return nil, nil, ErrUnavailable
	}
	if usage.Status.State == ai.UsageBlocked || usage.Status.State == ai.UsageSuspended {
		return nil, nil, ErrDenied
	}
	var p ai.AgentPolicy
	if err := s.Reader.Get(ctx, types.NamespacedName{Namespace: k.Tenant, Name: agent}, &p); err != nil {
		return nil, nil, ErrDenied
	}
	if p.Spec.Suspended || !p.DeletionTimestamp.IsZero() {
		return nil, nil, ErrDenied
	}
	for _, b := range p.Spec.Bindings {
		if b.KeyID == k.ID {
			return &p, &b, nil
		}
	}
	return nil, nil, ErrDenied
}
func (s *Service) record(ctx context.Context, e Event) error {
	if s.Audit == nil {
		return ErrUnavailable
	}
	auditCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	e.Time = time.Now().UTC()
	if err := s.Audit.Record(auditCtx, e); err != nil {
		return ErrUnavailable
	}
	return nil
}

// Serve is entered only after the enclosing gateway authenticates the key.
func (s *Service) Serve(w http.ResponseWriter, r *http.Request, k store.APIKey) {
	path := strings.Split(strings.TrimPrefix(r.URL.Path, "/v1/agents/"), "/")
	if len(path) != 3 || path[0] == "" || (strings.Join(path[1:], "/") != "tools/call" && strings.Join(path[1:], "/") != "chat/completions") {
		http.NotFound(w, r)
		return
	}
	if r.Method != "POST" {
		w.WriteHeader(405)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	e := Event{ID: uuid.NewString(), Tenant: k.Tenant, Agent: path[0], KeyID: k.ID, Resource: strings.Join(path[1:], "/"), Phase: "received", Outcome: "pending"}
	if err := s.record(ctx, e); err != nil {
		writeFailure(w, err)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if r.Header.Get("Origin") != "" {
		err = ErrDenied
	}
	var result json.RawMessage
	if err == nil {
		if path[1] == "tools" {
			var req ToolRequest
			err = decodeStrict(body, &req)
			if err == nil {
				result, err = s.Tool(ctx, k, path[0], r.Header.Get("X-Subject-Token"), req, e)
			}
		} else {
			var req ChatRequest
			err = decodeStrict(body, &req)
			if err == nil {
				result, err = s.Chat(ctx, k, path[0], req, e)
			}
		}
	} else {
		err = ErrDenied
	}
	e.Phase = "completed"
	e.Outcome = "allowed"
	if err != nil {
		e.Outcome = "denied"
		var clientErr *apierr.Error
		if errors.Is(err, ErrUnavailable) || (errors.As(err, &clientErr) && clientErr.Status >= 500) {
			e.Outcome = "unavailable"
		}
	}
	if auditErr := s.record(ctx, e); auditErr != nil {
		err = auditErr
	}
	if err != nil {
		writeFailure(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(200)
	_, _ = w.Write(result)
}
func decodeStrict(b []byte, v any) error {
	d := json.NewDecoder(strings.NewReader(string(b)))
	d.DisallowUnknownFields()
	if d.Decode(v) != nil || d.Decode(new(any)) != io.EOF {
		return ErrDenied
	}
	return nil
}
func writeFailure(w http.ResponseWriter, err error) {
	var clientErr *apierr.Error
	if errors.As(err, &clientErr) {
		apierr.Write(w, clientErr)
		return
	}
	status, code := 403, "agent_denied"
	if errors.Is(err, ErrUnavailable) {
		status, code = 503, "agent_dependency_unavailable"
	}
	if errors.Is(err, ErrRate) {
		status, code = 429, "agent_rate_limit"
		w.Header().Set("Retry-After", "60")
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"code": code, "message": code}})
}

func (s *Service) Tool(ctx context.Context, k store.APIKey, agent, subjectToken string, r ToolRequest, e Event) (json.RawMessage, error) {
	p, b, err := s.policy(ctx, k, agent)
	if err != nil {
		return nil, err
	}
	var object map[string]json.RawMessage
	if r.Server == "" || !toolName.MatchString(r.Tool) || json.Unmarshal(r.Arguments, &object) != nil || object == nil {
		return nil, ErrDenied
	}
	allowed := false
	for _, g := range b.Tools {
		if g.Server == r.Server && slices.Contains(g.Tools, r.Tool) {
			allowed = true
		}
	}
	if !allowed {
		return nil, ErrDenied
	}
	var server ai.MCPServer
	if err = s.Reader.Get(ctx, types.NamespacedName{Namespace: k.Tenant, Name: r.Server}, &server); err != nil {
		return nil, ErrDenied
	}
	if server.Spec.Suspended || !server.DeletionTimestamp.IsZero() || !slices.Contains(server.Spec.Tools, r.Tool) || secureURL(server.Spec.URL) != nil {
		return nil, ErrDenied
	}
	if s.Identity == nil || s.Exchange == nil || s.MCP == nil || s.Limits == nil {
		return nil, ErrUnavailable
	}
	user, err := s.Identity.Authenticate(ctx, subjectToken)
	if err != nil || user.ServiceAccount || user.Subject == "" {
		return nil, ErrDenied
	}
	if _, err = user.TenantFor(k.Tenant, identity.RoleUse, identity.RoleDeveloper, identity.RoleAdmin, identity.RoleSuperAdmin); err != nil {
		return nil, ErrDenied
	}
	if strings.HasPrefix(k.ID, "identity-") {
		delegated, keyErr := identity.Key(user, k.Tenant)
		if keyErr != nil || delegated.ID != k.ID {
			return nil, ErrDenied
		}
	}
	// User-owned keys cannot impersonate another person even if both are members.
	if k.OwnerKind == "user" && k.Owner != user.Subject {
		return nil, ErrDenied
	}
	if err = s.admit(ctx, k, agent, p.Spec.RequestsPerMinute); err != nil {
		return nil, err
	}
	args, err := filter(ctx, s.Guard, k.Tenant, r.Server+"/"+r.Tool, "tool_arguments", r.Arguments)
	if err != nil {
		return nil, err
	}
	if json.Unmarshal(args, &object) != nil || object == nil {
		return nil, ErrDenied
	}
	if containsInjection(string(args)) {
		return nil, ErrDenied
	}
	token, err := s.Exchange.Exchange(ctx, subjectToken, server.Spec.Audience, "mcp:"+r.Tool)
	if err != nil {
		return nil, err
	}
	// Fence long token exchange / DLP waits with a fresh policy and registry read.
	fresh, bind, err := s.policy(ctx, k, agent)
	if err != nil || fresh.ResourceVersion != p.ResourceVersion || !slices.EqualFunc(bind.Tools, b.Tools, func(a, b ai.ToolGrant) bool { return a.Server == b.Server && slices.Equal(a.Tools, b.Tools) }) {
		return nil, ErrDenied
	}
	var latest ai.MCPServer
	if s.Reader.Get(ctx, types.NamespacedName{Namespace: k.Tenant, Name: r.Server}, &latest) != nil || latest.ResourceVersion != server.ResourceVersion {
		return nil, ErrDenied
	}
	e.Phase = "dispatch"
	e.Outcome = "authorized"
	e.Subject = user.Subject
	e.Resource = r.Server + "/" + r.Tool
	if err = s.record(ctx, e); err != nil {
		return nil, err
	}
	result, err := s.MCP.Call(ctx, server.Spec.URL, token, r.Tool, args)
	if err != nil {
		return nil, err
	}
	result, err = filter(ctx, s.Guard, k.Tenant, r.Server+"/"+r.Tool, "tool_result", result)
	if err != nil {
		return nil, err
	}
	if containsInjection(string(result)) {
		return nil, ErrDenied
	}
	// Treat every tool result as untrusted data; never return provider instructions.
	return json.Marshal(map[string]any{"trust": "untrusted", "source": r.Server + "/" + r.Tool, "result": json.RawMessage(result)})
}

// A key-specific rate cap narrows the shared agent cap; denied attempts consume
// admission capacity and cannot amplify throughput through alternate keys.
func (s *Service) admit(ctx context.Context, k store.APIKey, agent string, rpm int64) error {
	if s.Limits == nil {
		return ErrUnavailable
	}
	if err := s.Limits.Allow(ctx, k.Tenant+"/agent/"+agent, rpm); err != nil {
		return err
	}
	if k.RPMLimit != nil {
		return s.Limits.Allow(ctx, k.Tenant+"/key/"+k.ID, int64(*k.RPMLimit))
	}
	return nil
}

// LegacyAllowed prevents a governed key from bypassing its agent policy by
// calling ordinary inference/file/batch routes. Use a separate scoped key for
// internal-model upstreams; binding that key would create an authorization loop.
func (s *Service) LegacyAllowed(ctx context.Context, k store.APIKey) error {
	if k.AgentPolicy != "" {
		return ErrDenied
	}
	if s.Reader == nil {
		return ErrUnavailable
	}
	var policies ai.AgentPolicyList
	if err := s.Reader.List(ctx, &policies, client.InNamespace(k.Tenant)); err != nil {
		return ErrUnavailable
	}
	for _, p := range policies.Items {
		for _, b := range p.Spec.Bindings {
			if b.KeyID == k.ID {
				return ErrDenied
			}
		}
	}
	return nil
}
