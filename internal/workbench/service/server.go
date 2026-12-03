// Package service exposes an organization-scoped retrieval boundary.
package service

import (
	"context"
	"encoding/json"
	"errors"
	"io"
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

type Server struct {
	Audit     AuditSink
	Tenant    string
	Auth      Authenticator
	Knowledge func() (Knowledge, error)
	Gateway   rag.JSONClient
	Index     rag.Qdrant
	Logger    *slog.Logger
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("GET /readyz", s.ready)
	mux.HandleFunc("POST /v1/search", s.search)
	mux.HandleFunc("POST /v1/answer", s.answer)
	return mux
}
func (s *Server) search(w http.ResponseWriter, r *http.Request) { s.respond(w, r, false) }
func (s *Server) answer(w http.ResponseWriter, r *http.Request) { s.respond(w, r, true) }
func (s *Server) respond(w http.ResponseWriter, r *http.Request, answerRequested bool) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	requestID := uuid.NewString()
	var actor, knowledge, aiSystem string
	action := "knowledge.search"
	if answerRequested {
		action = "knowledge.answer"
	}
	record := func(phase, resource, result string) error {
		if s.Audit == nil {
			return errors.New("audit unavailable")
		}
		return s.Audit.Append(audit.Event{ID: requestID + "/" + phase + "/" + resource, Time: time.Now().UTC().Format(time.RFC3339Nano), Source: "cozyai.workbench", Action: action + "." + phase, Actor: actor, Organization: s.Tenant, Resource: resource, Details: audit.Details{RequestID: requestID, Policy: knowledge, AISystem: aiSystem, Result: result}})
	}
	fail := func(status int, code string) {
		if actor != "" && knowledge != "" && record("denied", knowledge, code) != nil {
			status, code = 503, "audit_unavailable"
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
	var input struct {
		Query string `json:"query"`
		Limit int    `json:"limit"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	decoder.DisallowUnknownFields()
	if err = decoder.Decode(&input); err != nil {
		fail(400, "invalid_request")
		return
	}
	var extra any
	if err = decoder.Decode(&extra); !errors.Is(err, io.EOF) || len(input.Query) == 0 || len(input.Query) > 32768 {
		fail(400, "invalid_request")
		return
	}
	if input.Limit == 0 {
		input.Limit = 10
	}
	if input.Limit < 1 || input.Limit > 100 {
		fail(400, "invalid_limit")
		return
	}
	if err = record("requested", k.Name, "accepted"); err != nil {
		fail(503, "audit_unavailable")
		return
	}
	gateway := s.Gateway
	gateway.Token = raw
	gateway.Tenant = s.Tenant
	g := rag.Gateway{Client: gateway, EmbeddingModel: k.EmbeddingModel, Dimensions: k.Dimensions}
	vectors, err := g.Embed(ctx, []string{input.Query})
	if err != nil {
		fail(502, "embedding_failed")
		return
	}
	chunks, err := s.Index.Search(ctx, p, k.Name, vectors[0], input.Limit, time.Now().UTC())
	if err != nil {
		fail(503, "retrieval_failed")
		return
	}
	// Persist evidence identity before a model can consume it, even if
	// generation or grounding subsequently fails and no answer is released.
	for _, chunk := range chunks {
		if err = record("retrieved", chunk.ID, "authorized"); err != nil {
			fail(503, "audit_unavailable")
			return
		}
	}
	var answer rag.Answer
	if answerRequested {
		if len(chunks) == 0 {
			fail(422, "insufficient_evidence")
			return
		}
		if err = s.Index.Reauthorize(ctx, p, k.Name, chunks, time.Now); err != nil {
			fail(403, "source_access_changed")
			return
		}
		maxTokens := k.MaxAnswerTokens
		if maxTokens == 0 {
			maxTokens = 1024
		}
		answer, err = g.Generate(ctx, k.AnswerModel, input.Query, chunks, maxTokens)
		if err != nil {
			fail(502, "answer_generation_failed")
			return
		}
		cited := make([]rag.Chunk, 0, len(answer.Citations))
		for _, id := range answer.Citations {
			for _, chunk := range chunks {
				if chunk.ID == id {
					cited = append(cited, chunk)
					break
				}
			}
		}
		// Reauthorize all model inputs, not merely the citations: an answer can be
		// influenced by uncited evidence whose source was revoked during generation.
		if err = s.Index.Reauthorize(ctx, p, k.Name, chunks, time.Now); err != nil {
			fail(403, "source_access_changed")
			return
		}
		g.GroundingModel = k.GroundingModel
		threshold := k.GroundingThresholdPercent
		if threshold == 0 {
			threshold = 90
		}
		if err = g.Grounding(ctx, answer.Text, cited, threshold); err != nil {
			if errors.Is(err, rag.ErrUngrounded) {
				fail(422, "answer_not_grounded")
			} else {
				fail(502, "grounding_unavailable")
			}
			return
		}
		if err = s.Index.Reauthorize(ctx, p, k.Name, chunks, time.Now); err != nil {
			fail(403, "source_access_changed")
			return
		}
		current, loadErr := s.Knowledge()
		if loadErr != nil || current != k {
			fail(503, "knowledge_changed")
			return
		}
	}
	// Record authorization decisions before releasing any source content. These
	// events do not claim the client received a response. Each chunk has its own
	// metadata-only event; partial append failure cannot release a partial body.
	for _, chunk := range chunks {
		if err = record("source", chunk.ID, "authorized"); err != nil {
			fail(503, "audit_unavailable")
			return
		}
	}
	if err = record("release", k.Name, "authorized"); err != nil {
		fail(503, "audit_unavailable")
		return
	}
	if ctx.Err() != nil {
		fail(503, "request_expired")
		return
	}
	current, loadErr := s.Knowledge()
	if loadErr != nil || current != k {
		fail(503, "knowledge_changed")
		return
	}
	// Recheck immediately before serialization so request latency cannot extend
	// an ACL lease. Do not stream partial results before all checks succeed.
	now := time.Now().UTC()
	ids := make([]string, 0, len(chunks))
	for _, chunk := range chunks {
		if rag.Authorize(p, k.Name, chunk.ACL, now) != nil {
			fail(403, "authorization_expired")
			return
		}
		ids = append(ids, chunk.ID)
	}
	if s.Logger != nil {
		event := "knowledge_search"
		if answerRequested {
			event = "knowledge_answer"
		}
		s.Logger.InfoContext(ctx, event, "tenant", s.Tenant, "subject", p.Subject, "knowledge_base", k.Name, "chunk_ids", ids)
	}
	if answerRequested {
		_ = json.NewEncoder(w).Encode(answer)
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"chunks": chunks})
}

func (s *Server) ready(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	k, err := s.Knowledge()
	if s.Audit == nil || err != nil || k.Name == "" || k.Suspended || k.Dimensions < 1 || k.Dimensions > 65536 || k.EmbeddingModel == "" {
		http.Error(w, "not ready", 503)
		return
	}
	if err = s.Index.CheckCollection(ctx, rag.CollectionConfig{Dimensions: k.Dimensions, Replicas: 3, WriteConsistency: 2}); err != nil {
		http.Error(w, "not ready", 503)
		return
	}
	w.WriteHeader(http.StatusOK)
}
