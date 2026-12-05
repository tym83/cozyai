package rag

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// JSONClient rejects redirects, bounds response bodies and requires HTTPS.
// Inject Transport for mTLS, corporate roots and tests; proxy settings belong
// in that transport rather than in connector-provided URLs.
type JSONClient struct {
	BaseURL   string
	Token     string
	APIKey    string
	Tenant    string
	Transport http.RoundTripper
}

func (c JSONClient) call(ctx context.Context, method, path string, body, out any) error {
	base, err := url.Parse(c.BaseURL)
	if err != nil || base.Scheme != "https" || base.Host == "" || base.User != nil || base.RawQuery != "" || base.Fragment != "" {
		return errors.New("service URL must be HTTPS without credentials, query or fragment")
	}
	b, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("client: marshal: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, MaxRequestDuration)
	defer cancel()
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.BaseURL, "/")+path, reader)
	if err != nil {
		return fmt.Errorf("client: new request with context: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if c.Tenant != "" {
		req.Header.Set("X-Tenant", c.Tenant)
	}
	if c.APIKey != "" {
		req.Header.Set("api-key", c.APIKey)
	}
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	h := http.Client{Transport: c.Transport, Timeout: MaxRequestDuration, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := h.Do(req)
	if err != nil {
		return errors.New("service request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &HTTPStatusError{Code: resp.StatusCode}
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, (8<<20)+1))
	if err != nil {
		return fmt.Errorf("client: read all: %w", err)
	}
	if len(data) > 8<<20 {
		return errors.New("service response exceeds limit")
	}
	if out == nil {
		return nil
	}
	if operationErr := json.Unmarshal(data, out); operationErr != nil {
		return fmt.Errorf("client: unmarshal: %w", operationErr)
	}
	return nil
}

// Gateway forwards the user's short-lived bearer token, preserving gateway
// per-user metering and guardrails. It never replaces it with a shared key.
type Gateway struct {
	Client         JSONClient
	EmbeddingModel string
	Dimensions     int
	GroundingModel string
}

// Embed obtains dimension-checked vectors through the authenticated gateway.
func (g Gateway) Embed(ctx context.Context, texts []string) ([][]float64, error) {
	if len(texts) == 0 || len(texts) > 128 || g.Client.Token == "" || g.EmbeddingModel == "" || g.Dimensions < 1 {
		return nil, errors.New("invalid embedding request")
	}
	for _, text := range texts {
		if len(text) == 0 || len(text) > 32768 {
			return nil, errors.New("embedding input size invalid")
		}
	}
	var result struct {
		Data []struct {
			Index     int       `json:"index"`
			Embedding []float64 `json:"embedding"`
		} `json:"data"`
	}
	if err := g.Client.call(ctx, http.MethodPost, "/embeddings", map[string]any{modelField: g.EmbeddingModel, "input": texts}, &result); err != nil {
		return nil, err
	}
	if len(result.Data) != len(texts) {
		return nil, errors.New("incomplete embedding response")
	}
	out := make([][]float64, len(texts))
	for _, v := range result.Data {
		if v.Index < 0 || v.Index >= len(out) || out[v.Index] != nil || len(v.Embedding) != g.Dimensions {
			return nil, errors.New("invalid embedding dimensions or index")
		}
		for _, f := range v.Embedding {
			if math.IsNaN(f) || math.IsInf(f, 0) {
				return nil, errors.New("invalid embedding value")
			}
		}
		out[v.Index] = v.Embedding
	}
	return out, nil
}

// Chunk is never returned unless its current ACL passes the mandatory filter.
type Chunk struct {
	ID   string `json:"id"`
	Text string `json:"text"`
	ACL  ACL    `json:"acl"`
}

// Qdrant reads and writes one organization knowledge collection.
type Qdrant struct {
	Client     JSONClient
	Collection string
}

var collectionName = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)

func (q Qdrant) path(suffix string) (string, error) {
	if !collectionName.MatchString(q.Collection) {
		return "", errors.New("invalid collection")
	}
	return "/collections/" + q.Collection + suffix, nil
}

// Search sends all authorization constraints before similarity ranking. A
// second validation bounds in-flight ACL expiry and rejects malformed payloads.
func (q Qdrant) Search(ctx context.Context, p Principal, kb string, vector []float64, limit int, now time.Time) ([]Chunk, error) {
	if limit < 1 || limit > 100 || len(vector) == 0 {
		return nil, errors.New("invalid search bounds")
	}
	filter, err := Filter(p, kb, now)
	if err != nil {
		return nil, err
	}
	path, err := q.path("/points/query")
	if err != nil {
		return nil, err
	}
	var response struct {
		Result struct {
			Points []struct {
				ID      string  `json:"id"`
				Payload payload `json:"payload"`
			} `json:"points"`
		} `json:"result"`
	}
	if err = q.Client.call(ctx, http.MethodPost, path, map[string]any{"query": vector, filterField: filter, "limit": limit, "with_payload": true, "with_vector": false}, &response); err != nil {
		return nil, err
	}
	if len(response.Result.Points) > limit {
		return nil, errors.New("index exceeded requested limit")
	}
	out := make([]Chunk, 0, len(response.Result.Points))
	for _, pt := range response.Result.Points {
		a := pt.Payload.acl()
		if err = Authorize(p, kb, a, now); err != nil {
			return nil, err
		}
		out = append(out, Chunk{ID: pt.ID, Text: pt.Payload.Text, ACL: a})
	}
	return out, nil
}

type payload struct {
	Tenant        string   `json:"tenant"`
	KnowledgeBase string   `json:"knowledge_base"`
	Document      string   `json:"document"`
	Groups        []string `json:"groups"`
	CheckedAt     int64    `json:"acl_checked_at"`
	Text          string   `json:"text"`
}

func (p payload) acl() ACL {
	return ACL{Tenant: p.Tenant, KnowledgeBase: p.KnowledgeBase, Document: p.Document, Groups: p.Groups, CheckedAt: time.UnixMilli(p.CheckedAt)}
}

// Upsert binds the ACL to every chunk; snapshots expire even when a connector
// cannot run. The timestamp is the source authorization check, not ingestion end.
func (q Qdrant) Upsert(ctx context.Context, chunks []Chunk, vectors [][]float64, now time.Time) error {
	if len(chunks) == 0 || len(chunks) > 128 || len(chunks) != len(vectors) {
		return errors.New("invalid ingestion batch")
	}
	points := make([]any, 0, len(chunks))
	for i, c := range chunks {
		if c.ID == "" || c.ACL.Tenant == "" || c.ACL.KnowledgeBase == "" || c.ACL.Document == "" || c.ACL.CheckedAt.After(now) || !c.ACL.CheckedAt.After(now.Add(-MaxACLAge)) || len(vectors[i]) == 0 {
			return errors.New("invalid chunk or stale ACL")
		}
		points = append(points, map[string]any{"id": c.ID, "vector": vectors[i], "payload": payload{Tenant: c.ACL.Tenant, KnowledgeBase: c.ACL.KnowledgeBase, Document: c.ACL.Document, Groups: c.ACL.Groups, CheckedAt: c.ACL.CheckedAt.UnixMilli(), Text: c.Text}})
	}
	path, err := q.path("/points?wait=true&ordering=strong")
	if err != nil {
		return err
	}
	return q.Client.call(ctx, http.MethodPut, path, map[string]any{"points": points}, nil)
}

// Revoke removes every chunk of a source document synchronously. A failed
// deletion never renews the lease; the hard expiry still bounds disclosure.
func (q Qdrant) Revoke(ctx context.Context, tenant, kb, document string) error {
	if tenant == "" || kb == "" || document == "" {
		return ErrDenied
	}
	path, err := q.path("/points/delete?wait=true&ordering=strong")
	if err != nil {
		return err
	}
	must := []any{}
	for key, value := range map[string]string{"tenant": tenant, "knowledge_base": kb, "document": document} {
		must = append(must, map[string]any{filterKeyField: key, matchField: map[string]any{"value": value}})
	}
	return q.Client.call(ctx, http.MethodPost, path, map[string]any{filterField: map[string]any{"must": must}}, nil)
}

// HTTPStatusError preserves only the status, never upstream response content.
type HTTPStatusError struct{ Code int }

func (e *HTTPStatusError) Error() string { return fmt.Sprintf("service returned HTTP %d", e.Code) }
