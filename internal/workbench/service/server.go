// Package service exposes an organization-scoped retrieval boundary.
package service

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/tym83/cozyai/internal/audit"
	"github.com/tym83/cozyai/internal/workbench/rag"
)

// Authenticator verifies issuer, audience, expiry and group membership. The
// implementation must reject identities older than the ACL revocation ceiling.
type Authenticator interface {
	Authenticate(context.Context, string) (rag.Principal, error)
}

// Knowledge is read from a Kubernetes-projected configuration on every call.
type Knowledge struct {
	AISystem                  string `json:"aiSystem,omitempty"`
	AnswerModel               string `json:"answerModel,omitempty"`
	GroundingThresholdPercent int    `json:"groundingThresholdPercent,omitempty"`
	MaxAnswerTokens           int    `json:"maxAnswerTokens,omitempty"`
	Name                      string `json:"name"`
	EmbeddingModel            string `json:"embeddingModel"`
	GroundingModel            string `json:"groundingModel"`
	Dimensions                int    `json:"dimensions"`
	Suspended                 bool   `json:"suspended"`
}

// AuditSink must durably persist metadata before returning success.
type AuditSink interface{ Append(audit.Event) error }

// AnswerRecorder persists trusted generation output and rechecks current policy
// and complete source access before acknowledging. An ID is never a read grant.
type AnswerRecorder interface {
	RecordAnswer(context.Context, rag.Principal, rag.GeneratedAnswer) (string, error)
}

// Server serves authenticated, audited and permission-filtered knowledge requests.
type Server struct {
	Audit     AuditSink
	Tenant    string
	Auth      Authenticator
	Knowledge func() (Knowledge, error)
	Gateway   rag.JSONClient
	Index     rag.Qdrant
	Logger    *slog.Logger
	// Answers is optional for retrieval-only deployments. When configured, every
	// grounded answer must be recorded successfully before any content is sent.
	Answers AnswerRecorder
}

// Handler constructs the knowledge HTTP routes.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("GET /readyz", s.ready)
	mux.HandleFunc("POST /v1/search", s.search)
	mux.HandleFunc("POST /v1/answer", s.answer)
	mux.HandleFunc("POST /v1/references/authorize", s.authorizeReferenceHTTP)
	return mux
}
func (s *Server) search(w http.ResponseWriter, r *http.Request) { s.respond(w, r, searchRequest) }
func (s *Server) answer(w http.ResponseWriter, r *http.Request) { s.respond(w, r, answerRequest) }

type requestKind string

const (
	auditUnavailable             = "audit_unavailable"
	searchRequest    requestKind = "knowledge.search"
	answerRequest    requestKind = "knowledge.answer"
)

func (s *Server) respond(w http.ResponseWriter, r *http.Request, kind requestKind) {
	answerRequested := kind == answerRequest
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	requestID := uuid.NewString()
	var actor, knowledge, aiSystem string
	action := string(kind)
	record := func(phase, resource, result string) error {
		if s.Audit == nil {
			return errors.New("audit unavailable")
		}
		return s.Audit.Append(audit.Event{ID: requestID + "/" + phase + "/" + resource, Time: time.Now().UTC().Format(time.RFC3339Nano), Source: "cozyai.workbench", Action: action + "." + phase, Actor: actor, Organization: s.Tenant, Resource: resource, Details: audit.Details{RequestID: requestID, Policy: knowledge, AISystem: aiSystem, Result: result}})
	}
	fail := func(status int, code string) {
		if actor != "" && knowledge != "" && record("denied", knowledge, code) != nil {
			status, code = 503, auditUnavailable
		}
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"code": code}})
	}
	ctx, cancel := context.WithTimeout(r.Context(), rag.MaxRequestDuration)
	defer cancel()
	raw, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || raw == "" {
		fail(401, "unauthorized")
		return
	}
	p, err := s.Auth.Authenticate(ctx, raw)
	if err != nil || p.Tenant != s.Tenant {
		fail(403, "forbidden")
		return
	}
	k, err := s.Knowledge()
	if err != nil || k.Name == "" || k.Suspended {
		fail(503, "knowledge_unavailable")
		return
	}
	actor, knowledge, aiSystem = p.Subject, k.Name, k.AISystem
	if answerRequested && (k.AnswerModel == "" || k.GroundingModel == "" || k.GroundingThresholdPercent < 0 || k.GroundingThresholdPercent > 100 || k.MaxAnswerTokens < 0 || k.MaxAnswerTokens > 4096) {
		fail(503, "answer_unavailable")
		return
	}
	input, problem := decodeKnowledgeInput(w, r)
	if problem != nil {
		fail(problem.status, problem.code)
		return
	}
	if err = record("requested", k.Name, "accepted"); err != nil {
		fail(503, auditUnavailable)
		return
	}
	gateway := s.Gateway
	gateway.Token = raw
	gateway.Tenant = s.Tenant
	call := knowledgeCall{server: s, writer: w, principal: p, knowledge: k, input: input, answerRequested: answerRequested, record: record, fail: fail, gateway: rag.Gateway{Client: gateway, EmbeddingModel: k.EmbeddingModel, Dimensions: k.Dimensions}}
	call.run(ctx)
}

func (s *Server) ready(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	k, err := s.Knowledge()
	if s.Audit == nil || err != nil || k.Name == "" || k.Suspended || k.Dimensions < 1 || k.Dimensions > 65536 || k.EmbeddingModel == "" {
		http.Error(w, "not ready", http.StatusServiceUnavailable)
		return
	}
	if err = s.Index.CheckCollection(ctx, rag.CollectionConfig{Dimensions: k.Dimensions, Replicas: 3, WriteConsistency: 2}); err != nil {
		http.Error(w, "not ready", http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusOK)
}
