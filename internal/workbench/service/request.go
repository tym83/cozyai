package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/tym83/cozyai/internal/workbench/rag"
)

type knowledgeInput struct {
	Query             string `json:"query"`
	Limit             int    `json:"limit"`
	IncludeReferences bool   `json:"include_references,omitempty"`
}
type requestFailure struct {
	status int
	code   string
}

func decodeKnowledgeInput(w http.ResponseWriter, r *http.Request) (knowledgeInput, *requestFailure) {
	var input knowledgeInput
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&input) != nil {
		return input, &requestFailure{http.StatusBadRequest, "invalid_request"}
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) || len(input.Query) == 0 || len(input.Query) > 32768 {
		return input, &requestFailure{http.StatusBadRequest, "invalid_request"}
	}
	if input.Limit == 0 {
		input.Limit = 10
	}
	if input.Limit < 1 || input.Limit > 100 {
		return input, &requestFailure{http.StatusBadRequest, "invalid_limit"}
	}
	return input, nil
}

type knowledgeCall struct {
	server          *Server
	writer          http.ResponseWriter
	principal       rag.Principal
	knowledge       Knowledge
	input           knowledgeInput
	gateway         rag.Gateway
	answerRequested bool
	record          func(string, string, string) error
	fail            func(int, string)
}

func (c knowledgeCall) run(ctx context.Context) {
	chunks, ok := c.retrieve(ctx)
	if !ok {
		return
	}
	var answer rag.Answer
	var savedID string
	if c.answerRequested {
		answer, ok = c.generate(ctx, chunks)
		if !ok {
			return
		}
		savedID, ok = c.saveAnswer(ctx, answer, chunks)
		if !ok {
			return
		}
	}
	if !c.release(ctx, chunks) {
		return
	}
	if c.answerRequested {
		if c.input.IncludeReferences || c.server.Answers != nil {
			var refs []rag.Reference
			var kb string
			if c.input.IncludeReferences {
				refs, kb = inputReferences(chunks), c.knowledge.Name
			}
			_ = json.NewEncoder(c.writer).Encode(struct {
				rag.Answer
				References    []rag.Reference `json:"references,omitempty"`
				KnowledgeBase string          `json:"knowledge_base,omitempty"`
				SavedAnswerID string          `json:"saved_answer_id,omitempty"`
			}{Answer: answer, References: refs, KnowledgeBase: kb, SavedAnswerID: savedID})
			return
		}
		_ = json.NewEncoder(c.writer).Encode(answer)
		return
	}
	_ = json.NewEncoder(c.writer).Encode(map[string]any{"chunks": chunks})
}

func inputReferences(chunks []rag.Chunk) []rag.Reference {
	refs := make([]rag.Reference, 0, len(chunks))
	for _, chunk := range chunks {
		digest := sha256.Sum256([]byte(chunk.Text))
		refs = append(refs, rag.Reference{ID: chunk.ID, Document: chunk.ACL.Document, SHA256: hex.EncodeToString(digest[:])})
	}
	return refs
}

func (c knowledgeCall) saveAnswer(ctx context.Context, answer rag.Answer, chunks []rag.Chunk) (string, bool) {
	if c.server.Answers == nil {
		return "", true
	}
	if c.knowledge.AISystem == "" {
		c.fail(http.StatusServiceUnavailable, "history_unavailable")
		return "", false
	}
	id, err := c.server.Answers.RecordAnswer(ctx, c.principal, rag.GeneratedAnswer{AISystem: c.knowledge.AISystem, KnowledgeBase: c.knowledge.Name, Question: c.input.Query, Answer: answer, References: inputReferences(chunks)})
	if err != nil || ctx.Err() != nil {
		c.fail(http.StatusServiceUnavailable, "history_unavailable")
		return "", false
	}
	// Persistence can block. Reauthorize even with a recorder whose backend
	// already checks sources, before the final configuration/audit release gate.
	if !c.reauthorize(ctx, chunks) {
		return "", false
	}
	return id, true
}

func (c knowledgeCall) retrieve(ctx context.Context) ([]rag.Chunk, bool) {
	vectors, err := c.gateway.Embed(ctx, []string{c.input.Query})
	if err != nil {
		c.fail(http.StatusBadGateway, "embedding_failed")
		return nil, false
	}
	chunks, err := c.server.Index.Search(ctx, c.principal, c.knowledge.Name, vectors[0], c.input.Limit, time.Now().UTC())
	if err != nil {
		c.fail(http.StatusServiceUnavailable, "retrieval_failed")
		return nil, false
	}
	// Evidence is durable before generation, even when no answer is released.
	for _, chunk := range chunks {
		if c.record("retrieved", chunk.ID, "authorized") != nil {
			c.fail(http.StatusServiceUnavailable, "audit_unavailable")
			return nil, false
		}
	}
	return chunks, true
}

func (c knowledgeCall) reauthorize(ctx context.Context, chunks []rag.Chunk) bool {
	if c.server.Index.Reauthorize(ctx, c.principal, c.knowledge.Name, chunks, time.Now) != nil {
		c.fail(http.StatusForbidden, "source_access_changed")
		return false
	}
	return true
}

func (c knowledgeCall) generate(ctx context.Context, chunks []rag.Chunk) (rag.Answer, bool) {
	if len(chunks) == 0 {
		c.fail(http.StatusUnprocessableEntity, "insufficient_evidence")
		return rag.Answer{}, false
	}
	if !c.reauthorize(ctx, chunks) {
		return rag.Answer{}, false
	}
	maxTokens := c.knowledge.MaxAnswerTokens
	if maxTokens == 0 {
		maxTokens = 1024
	}
	answer, err := c.gateway.Generate(ctx, c.knowledge.AnswerModel, c.input.Query, chunks, maxTokens)
	if err != nil {
		c.fail(http.StatusBadGateway, "answer_generation_failed")
		return answer, false
	}
	// All inputs are reauthorized, including evidence not cited in the answer.
	if !c.reauthorize(ctx, chunks) || !c.ground(ctx, answer, chunks) || !c.reauthorize(ctx, chunks) {
		return answer, false
	}
	current, err := c.server.Knowledge()
	if err != nil || current != c.knowledge {
		c.fail(http.StatusServiceUnavailable, "knowledge_changed")
		return answer, false
	}
	return answer, true
}

func (c knowledgeCall) ground(ctx context.Context, answer rag.Answer, chunks []rag.Chunk) bool {
	cited := citedChunks(answer, chunks)
	g := c.gateway
	g.GroundingModel = c.knowledge.GroundingModel
	threshold := c.knowledge.GroundingThresholdPercent
	if threshold == 0 {
		threshold = 90
	}
	err := g.Grounding(ctx, answer.Text, cited, threshold)
	if err == nil {
		return true
	}
	if errors.Is(err, rag.ErrUngrounded) {
		c.fail(http.StatusUnprocessableEntity, "answer_not_grounded")
	} else {
		c.fail(http.StatusBadGateway, "grounding_unavailable")
	}
	return false
}

func (c knowledgeCall) release(ctx context.Context, chunks []rag.Chunk) bool {
	// Append every authorization decision before releasing any content.
	for _, chunk := range chunks {
		if c.record("source", chunk.ID, "authorized") != nil {
			c.fail(http.StatusServiceUnavailable, "audit_unavailable")
			return false
		}
	}
	if c.record("release", c.knowledge.Name, "authorized") != nil {
		c.fail(http.StatusServiceUnavailable, "audit_unavailable")
		return false
	}
	if ctx.Err() != nil {
		c.fail(http.StatusServiceUnavailable, "request_expired")
		return false
	}
	current, err := c.server.Knowledge()
	if err != nil || current != c.knowledge {
		c.fail(http.StatusServiceUnavailable, "knowledge_changed")
		return false
	}
	now := time.Now().UTC()
	ids := make([]string, 0, len(chunks))
	for _, chunk := range chunks {
		if rag.Authorize(c.principal, c.knowledge.Name, chunk.ACL, now) != nil {
			c.fail(http.StatusForbidden, "authorization_expired")
			return false
		}
		ids = append(ids, chunk.ID)
	}
	if c.server.Logger != nil {
		event := "knowledge_search"
		if c.answerRequested {
			event = "knowledge_answer"
		}
		c.server.Logger.InfoContext(ctx, "knowledge_request", "operation", event, "tenant", c.server.Tenant, "subject", c.principal.Subject, "knowledge_base", c.knowledge.Name, "chunk_ids", ids)
	}
	return true
}

func citedChunks(answer rag.Answer, chunks []rag.Chunk) []rag.Chunk {
	cited := make([]rag.Chunk, 0, len(answer.Citations))
	for _, id := range answer.Citations {
		for _, chunk := range chunks {
			if chunk.ID == id {
				cited = append(cited, chunk)
				break
			}
		}
	}
	return cited
}
