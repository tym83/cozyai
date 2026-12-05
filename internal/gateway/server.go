// Package gateway implements the public OpenAI-compatible inference API.
package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"mime/multipart"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"

	ai "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/gateway/agents"
	"github.com/tym83/cozyai/internal/gateway/apierr"
	"github.com/tym83/cozyai/internal/gateway/guardrails"
	"github.com/tym83/cozyai/internal/gateway/keys"
	"github.com/tym83/cozyai/internal/gateway/limits"
	"github.com/tym83/cozyai/internal/gateway/routing"
	"github.com/tym83/cozyai/internal/identity"
	"github.com/tym83/cozyai/internal/keymaterial"
	"github.com/tym83/cozyai/internal/store"
	"github.com/tym83/cozyai/internal/usage"
)

type (
	// Recorder persists metered token usage for replay.
	Recorder interface{ Append(usage.TokenUsage) error }
	// Metrics records gateway request, token and latency observations.
	Metrics struct {
		Requests, Errors *prometheus.CounterVec
		Tokens           *prometheus.CounterVec
		TTFT, Activation prometheus.Histogram
		Queue            prometheus.Gauge
	}
)

func NewMetrics(reg prometheus.Registerer) *Metrics {
	m := &Metrics{Requests: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "cozyai_gateway_requests_total", Help: "Requests by route."}, []string{"route"}), Errors: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "cozyai_gateway_errors_total", Help: "Errors by status."}, []string{"status"}), Tokens: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "cozyai_gateway_tokens_total", Help: "Accounted tokens."}, []string{"kind"}), TTFT: prometheus.NewHistogram(prometheus.HistogramOpts{Name: "cozyai_gateway_ttft_seconds", Help: "Time to first upstream event.", Buckets: prometheus.ExponentialBuckets(.01, 2, 16)}), Activation: prometheus.NewHistogram(prometheus.HistogramOpts{Name: "cozyai_gateway_activation_wait_seconds", Help: "Activation wait.", Buckets: prometheus.ExponentialBuckets(.1, 2, 12)}), Queue: prometheus.NewGauge(prometheus.GaugeOpts{Name: "cozyai_gateway_queue_length", Help: "Requests waiting for activation."})}
	reg.MustRegister(m.Requests, m.Errors, m.Tokens, m.TTFT, m.Activation, m.Queue)
	return m
}

type Server struct {
	Organizations         http.Handler
	OrganizationAdmission func(context.Context, string, string) error
	Agents                *agents.Service
	TrustedProxies        []netip.Prefix
	Keys                  *keys.Cache
	Identity              identity.Authenticator
	Corporate             *identity.Requests
	Router                *routing.Router
	Activator             *routing.Activator
	Limits                *limits.Manager
	Policy                *Policy
	Journal               Recorder
	Admin                 *Admin
	BreakGlass            http.Handler
	Batch                 *BatchAPI
	Guard                 guardrails.Hook
	HTTP                  *http.Client
	Metrics               *Metrics
	Audit                 *Audit
	Replica               string
	MaxDuration           time.Duration
	BodyLimits            map[string]int64
	draining              atomic.Bool
	failed                atomic.Bool
}

var tritonModelName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)

var routes = map[string]string{"/v1/predict": "predict", "/v1/chat/completions": "chat.completions", "/v1/completions": "completions", "/v1/responses": "responses", "/v1/embeddings": "embeddings", "/v1/rerank": "rerank", "/v1/audio/transcriptions": "audio.transcriptions"}

func (s *Server) Drain()      { s.draining.Store(true) }
func (s *Server) Ready() bool { return !s.draining.Load() && !s.failed.Load() }
func bearer(r *http.Request) string {
	v := strings.Fields(r.Header.Get("Authorization"))
	if len(v) != 2 || !strings.EqualFold(v[0], "Bearer") {
		return ""
	}
	return v[1]
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, err error) {
	var e *apierr.Error
	if errors.As(err, &e) {
		apierr.Write(w, e)
		return
	}
	apierr.Write(w, apierr.ErrInternal)
}

func (s *Server) authenticate(r *http.Request) (store.APIKey, error) {
	raw := bearer(r)
	k, err := s.Keys.Authenticate(r.Context(), raw, s.clientAddress(r))
	if err == nil {
		return k, nil
	}
	if strings.HasPrefix(raw, keys.KeyPrefix) || (s.Identity == nil && s.Corporate == nil) {
		return k, apierr.ErrInvalidAPIKey
	}
	var u identity.User
	if s.Corporate != nil {
		u, err = s.Corporate.Authenticate(r)
	} else {
		u, err = s.Identity.Authenticate(r.Context(), raw)
	}
	if err != nil {
		return k, apierr.ErrInvalidAPIKey
	}
	k, err = identity.Key(u, r.Header.Get("X-Tenant"))
	if err != nil {
		return k, apierr.New(403, apierr.CodeForbidden, "no permitted tenant identity")
	}
	return k, nil
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	deadline := s.MaxDuration
	if deadline <= 0 {
		deadline = 10 * time.Minute
	}
	ctx, cancel := context.WithTimeout(r.Context(), deadline)
	defer cancel()
	r = r.WithContext(ctx)
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Now().Add(min(deadline, 30*time.Second)))
	_ = rc.SetWriteDeadline(time.Now().Add(deadline))

	observed := &responseStatus{ResponseWriter: w, status: 200}
	w = observed
	routeLabel := routes[r.URL.Path]
	if routeLabel == "" {
		switch {
		case strings.HasPrefix(r.URL.Path, "/admin/v1/keys"):
			routeLabel = "keys"
		case strings.HasPrefix(r.URL.Path, "/v1/files"):
			routeLabel = "files"
		case strings.HasPrefix(r.URL.Path, "/v1/batches"):
			routeLabel = "batches"
		case r.URL.Path == "/v1/models":
			routeLabel = "models"
		default:
			routeLabel = "unknown"
		}
	}
	if s.Metrics != nil {
		s.Metrics.Requests.WithLabelValues(routeLabel).Inc()
		defer func() {
			if observed.status >= 400 {
				s.Metrics.Errors.WithLabelValues(fmt.Sprint(observed.status)).Inc()
			}
		}()
	}

	if !s.Ready() {
		apierr.Write(w, apierr.New(503, apierr.CodeUnavailable, "gateway is draining or accounting is unavailable").WithRetryAfter(time.Second))
		return
	}
	if strings.HasPrefix(r.URL.Path, "/v1/organizations/") && s.Organizations != nil {
		s.Organizations.ServeHTTP(w, r)
		return
	}
	if r.URL.Path == "/admin/v1/breakglass" && s.BreakGlass != nil {
		s.BreakGlass.ServeHTTP(w, r)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/admin/v1/keys") && s.Admin != nil {
		s.Admin.ServeHTTP(w, r)
		return
	}
	k, err := s.authenticate(r)
	if err != nil {
		writeError(w, err)
		return
	}
	if s.OrganizationAdmission != nil {
		if err := s.OrganizationAdmission(r.Context(), k.Tenant, r.URL.Path); err != nil {
			writeError(w, err)
			return
		}
	}
	if strings.HasPrefix(r.URL.Path, "/v1/agents/") && s.Agents != nil {
		s.Agents.Serve(w, r, k)
		return
	}
	if k.AgentPolicy != "" {
		writeError(w, apierr.New(403, apierr.CodeForbidden, "agent-bound key cannot use ordinary routes"))
		return
	}
	if s.Agents != nil {
		if err := s.Agents.LegacyAllowed(r.Context(), k); err != nil {
			if errors.Is(err, agents.ErrDenied) {
				writeError(w, apierr.New(403, apierr.CodeForbidden, "governed key must use its agent route"))
			} else {
				writeError(w, apierr.New(503, apierr.CodeUnavailable, "agent authorization unavailable"))
			}
			return
		}
	}
	if r.URL.Path == "/v1/models" && r.Method == "GET" {
		models, err := s.Router.List(r.Context(), k)
		if err != nil {
			writeError(w, err)
			return
		}
		out := []any{}
		for _, m := range models {
			out = append(out, map[string]any{"id": m, "object": "model", "created": 0, "owned_by": "cozyai"})
		}
		writeJSON(w, 200, map[string]any{"object": "list", "data": out})
		return
	}
	if strings.HasPrefix(r.URL.Path, "/v1/files") || strings.HasPrefix(r.URL.Path, "/v1/batches") {
		if s.Batch == nil {
			writeError(w, apierr.New(503, apierr.CodeUnavailable, "batch storage unavailable"))
			return
		}
		s.Batch.Serve(w, r, k)
		return
	}
	route, ok := routes[r.URL.Path]
	if !ok {
		writeError(w, apierr.New(404, apierr.CodeNotFound, "route not found"))
		return
	}
	if r.Method != "POST" {
		w.WriteHeader(405)
		return
	}

	limit := int64(8 << 20)
	if route == "audio.transcriptions" {
		limit = 32 << 20
	}
	if n := s.BodyLimits[r.URL.Path]; n > 0 {
		limit = n
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		writeError(w, apierr.New(413, apierr.CodeRequestTooLarge, "request exceeds route limit"))
		return
	}
	var obj map[string]json.RawMessage
	model := ""
	stream, include := false, false
	maxTokens := int64(4096)
	contentType := r.Header.Get("Content-Type")
	isMultipart := strings.HasPrefix(contentType, "multipart/form-data")
	if isMultipart && route == "audio.transcriptions" {
		_, params, e := mime.ParseMediaType(contentType)
		if e != nil {
			writeError(w, apierr.New(400, apierr.CodeInvalidRequest, "invalid multipart body"))
			return
		}
		mr := multipart.NewReader(bytes.NewReader(body), params["boundary"])
		for {
			p, e := mr.NextPart()
			if e == io.EOF {
				break
			}
			if e != nil {
				writeError(w, apierr.New(400, apierr.CodeInvalidRequest, "invalid multipart body"))
				return
			}
			if p.FormName() == "model" {
				v, _ := io.ReadAll(io.LimitReader(p, 1024))
				model = string(v)
			}
			p.Close()
		}
	} else {
		if json.Unmarshal(body, &obj) != nil || obj == nil {
			writeError(w, apierr.New(400, apierr.CodeInvalidRequest, "expected a JSON object"))
			return
		}
		_ = json.Unmarshal(obj["model"], &model)
		_ = json.Unmarshal(obj["stream"], &stream)
		for _, name := range []string{"max_tokens", "max_completion_tokens", "max_output_tokens"} {
			if v, ok := obj[name]; ok {
				if json.Unmarshal(v, &maxTokens) != nil || maxTokens < 1 || maxTokens > 1<<20 {
					writeError(w, apierr.New(400, apierr.CodeInvalidRequest, "invalid maximum token count"))
					return
				}
			}
		}
		if route == "chat.completions" || route == "completions" {
			if _, ok := obj["max_tokens"]; !ok {
				if _, ok = obj["max_completion_tokens"]; !ok {
					obj["max_tokens"], _ = json.Marshal(maxTokens)
				}
			}
		} else if route == "responses" {
			if _, ok := obj["max_output_tokens"]; !ok {
				obj["max_output_tokens"], _ = json.Marshal(maxTokens)
			}
		}
		var options map[string]json.RawMessage
		_ = json.Unmarshal(obj["stream_options"], &options)
		if options == nil {
			options = map[string]json.RawMessage{}
		}
		_ = json.Unmarshal(options["include_usage"], &include)
		if stream && (route == "chat.completions" || route == "completions") {
			options["include_usage"] = json.RawMessage("true")
			obj["stream_options"], _ = json.Marshal(options)
		}
	}
	if model == "" {
		writeError(w, apierr.New(400, apierr.CodeInvalidRequest, "model is required"))
		return
	}
	target, err := s.Router.Resolve(r.Context(), k, model)
	if err != nil {
		writeError(w, err)
		return
	}
	if (route == "predict") != (target.Endpoint.Spec.Backend == ai.BackendTriton) {
		writeError(w, apierr.New(400, apierr.CodeInvalidRequest, "Triton endpoints require /v1/predict; other endpoints use their OpenAI route"))
		return
	}
	if route == "predict" && stream {
		writeError(w, apierr.New(400, apierr.CodeInvalidRequest, "tensor prediction does not support streaming"))
		return
	}
	duration := s.MaxDuration
	if duration <= 0 {
		duration = 10 * time.Minute
	}
	ctx, cancel = context.WithTimeout(r.Context(), duration)
	defer cancel()
	if !isMultipart {
		contentType = "application/json"
		obj["model"], _ = json.Marshal(target.Model)
		body, _ = json.Marshal(obj)
		body, err = s.filter(ctx, "pre", k.Tenant, model, body)
		if err != nil {
			writeError(w, err)
			return
		}
	} else if s.guardEnabled(ctx, k.Tenant) {
		writeError(w, apierr.New(400, apierr.CodeInvalidRequest, "guardrails requires JSON transcription input"))
		return
	}
	if isMultipart && target.Model != model {
		body, contentType, err = rewriteMultipart(body, contentType, target.Model)
		if err != nil {
			writeError(w, apierr.New(400, apierr.CodeInvalidRequest, "invalid multipart body"))
			return
		}
	}
	prompt := int64((len(body) + 3) / 4)
	reservedInput := int64(len(body))
	if route == "embeddings" || route == "rerank" {
		maxTokens = 0
	}
	if route == "predict" {
		prompt, reservedInput, maxTokens = 0, 0, 0
	}
	ls, price, err := s.Policy.For(ctx, k, model)
	if err != nil {
		writeError(w, err)
		return
	}
	cost, err := price.Cost(reservedInput, maxTokens, 0)
	if err != nil {
		writeError(w, err)
		return
	}
	ticket, err := s.Limits.Acquire(ctx, ls, reservedInput+maxTokens, cost)
	if err != nil {
		writeError(w, err)
		return
	}
	c := counts{Input: prompt, Exact: route == "predict"}
	reached := false
	status := 0
	// Use the pricing timestamp in usage so a RateCard boundary cannot change
	// the ledger price after admission.
	started := price.at.UTC()
	if started.IsZero() {
		started = time.Now().UTC()
	}
	id := uuid.NewString()
	defer func() {
		settleCtx, done := context.WithTimeout(context.Background(), 5*time.Second)
		defer done()
		actual := int64(0)
		tokens := int64(0)
		if reached && status >= 200 && status < 300 {
			if !c.Exact {
				c.Output = (c.DeltaBytes + 3) / 4
			}
			actual, _ = price.Cost(c.Input, c.Output, c.Cached)
			tokens = c.Input + c.Output
			e := usage.TokenUsage{RequestID: id, Attribution: usage.Attribution{Tenant: k.Tenant, Org: k.Org, Tier: k.Tier, Project: k.Project, Component: k.Component, AISystem: k.AISystem, KeyID: k.ID, Model: model, Revision: target.Revision}, Endpoint: target.ID(), Route: route, InputTokens: c.Input, OutputTokens: c.Output, CachedInputTokens: c.Cached, Estimated: !c.Exact, StatusCode: status, StartedAt: started, FinishedAt: time.Now().UTC(), Gateway: s.Replica}
			if k.OwnerKind == "user" {
				e.User = k.Owner
			}
			if err := s.Journal.Append(e); err != nil {
				s.failed.Store(true)
				slog.Error("usage journal append failed", "request", id, "error", err)
			}
			if s.Metrics != nil {
				s.Metrics.Tokens.WithLabelValues("input").Add(float64(c.Input))
				s.Metrics.Tokens.WithLabelValues("output").Add(float64(c.Output))
				s.Metrics.Tokens.WithLabelValues("cached_input").Add(float64(c.Cached))
			}
		}
		if err := ticket.Settle(settleCtx, tokens, actual); err != nil {
			slog.Error("limit settlement failed", "request", id, "error", err)
		}
		if s.Audit != nil {
			s.Audit.Record(id, "inference", k.Owner, k.Tenant, target.ID(), status)
		}
	}()
	target, err = s.Activator.Ready(ctx, target)
	if err != nil {
		writeError(w, err)
		return
	}
	if s.Router.Admission != nil {
		if err := s.Router.Admission(ctx, k, model, target); err != nil {
			writeError(w, err)
			return
		}
	}
	if !target.External {
		ok, err := s.Limits.Start(ctx, target.ID())
		if err != nil || !ok {
			writeError(w, apierr.New(503, apierr.CodeModelActivating, "endpoint is draining").WithRetryAfter(time.Second))
			return
		}
		defer func() {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			s.Limits.End(ctx, target.ID())
		}()
	}
	client := s.HTTP
	if client == nil {
		client = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	req, err := upstreamRequest(ctx, target, r.URL.Path, contentType, body)
	if err != nil {
		writeError(w, err)
		return
	}
	if err := s.authorizeBackend(ctx, target, req); err != nil {
		writeError(w, apierr.New(502, apierr.CodeUpstreamError, "backend authentication unavailable"))
		return
	}
	resp, err := client.Do(req)
	if err != nil {
		writeError(w, apierr.New(502, apierr.CodeUpstreamError, "upstream request failed"))
		return
	}
	defer resp.Body.Close()
	reached = true
	status = resp.StatusCode
	w.Header().Set("X-Request-ID", id)
	if status < 200 || status >= 300 {
		writeError(w, apierr.New(502, apierr.CodeUpstreamError, "upstream returned status %d", status))
		return
	}
	for _, mirror := range target.Mirrors {
		if mirror.URL == "" {
			continue
		}
		go func(t routing.Target) {
			mctx, mcancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			defer mcancel()
			mr, e := upstreamRequest(mctx, t, r.URL.Path, contentType, body)
			if e != nil {
				return
			}
			if e := s.authorizeBackend(mctx, t, mr); e != nil {
				return
			}
			res, e := client.Do(mr)
			if e == nil {
				_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 8<<20))
				res.Body.Close()
			}
		}(mirror)
	}
	if strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		var streamReader io.Reader = resp.Body
		if s.guardEnabled(ctx, k.Tenant) {
			budget := 5 * time.Second
			if h, ok := s.Guard.(interface {
				StreamBudget(context.Context, string, string) (time.Duration, error)
			}); ok {
				budget, err = h.StreamBudget(ctx, k.Tenant, model)
				if err != nil {
					writeError(w, apierr.New(503, apierr.CodeGuardrailsFailed, "guardrails unavailable"))
					return
				}
			}
			timer := time.AfterFunc(budget, func() { _ = resp.Body.Close() })
			buffered, e := inspectSSE(resp.Body, func(b []byte) ([]byte, error) { return s.filter(ctx, "stream", k.Tenant, model, b) })
			stopped := timer.Stop()
			if e != nil || !stopped {
				c.Exact = false
				writeError(w, apierr.New(503, apierr.CodeGuardrailsFailed, "stream inspection failed"))
				return
			}
			streamReader = bytes.NewReader(buffered)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("X-Accel-Buffering", "no")
		err = streamSSE(w, streamReader, &c, include, nil, func() {
			if s.Metrics != nil {
				s.Metrics.TTFT.Observe(time.Since(started).Seconds())
			}
		})
		if err != nil || ctx.Err() != nil {
			c.Exact = false
		}
		return
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20+1))
	if err != nil || len(data) > 32<<20 {
		c.Exact = false
		writeError(w, apierr.New(502, apierr.CodeUpstreamError, "invalid upstream response"))
		return
	}
	if route != "predict" {
		c.observe(data)
	}
	data, err = s.filter(ctx, "post", k.Tenant, model, data)
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("Content-Type", resp.Header.Get("Content-Type"))
	w.WriteHeader(status)
	if _, err = w.Write(data); err != nil {
		c.Exact = false
	}
}

func (s *Server) filter(ctx context.Context, phase, tenant, model string, b []byte) ([]byte, error) {
	if s.Guard == nil {
		return b, nil
	}
	d, err := s.Guard.Check(ctx, guardrails.Request{Phase: phase, Tenant: tenant, Model: model, Body: b})
	if errors.Is(err, guardrails.ErrBlocked) || d.Action == "block" {
		return nil, apierr.New(403, apierr.CodeBlockedByGuardrails, "content blocked by policy")
	}
	if err != nil {
		return nil, apierr.New(503, apierr.CodeGuardrailsFailed, "guardrails unavailable")
	}
	if d.Action == "mask" {
		return d.Body, nil
	}
	return b, nil
}

func upstreamRequest(ctx context.Context, t routing.Target, path, contentType string, body []byte) (*http.Request, error) {
	u, err := url.Parse(t.URL)
	if err != nil || u.Host == "" || u.User != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, apierr.New(502, apierr.CodeModelUnavailable, "invalid upstream address")
	}
	if t.Endpoint.Spec.Backend == ai.BackendTriton {
		if path != "/v1/predict" || !tritonModelName.MatchString(t.Model) {
			return nil, apierr.New(400, apierr.CodeInvalidRequest, "invalid Triton route or model name")
		}
		path = "/v2/models/" + t.Model + "/infer"
		var object map[string]json.RawMessage
		if json.Unmarshal(body, &object) != nil || object == nil {
			return nil, apierr.New(400, apierr.CodeInvalidRequest, "expected tensor JSON")
		}
		delete(object, "model")
		body, _ = json.Marshal(object)
	}
	u.Path = strings.TrimSuffix(strings.TrimSuffix(u.Path, "/"), "/v1") + path
	u.RawQuery = ""
	u.Fragment = ""
	req, err := http.NewRequestWithContext(ctx, "POST", u.String(), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", contentType)
	if t.TokenFile != "" {
		b, e := os.ReadFile(t.TokenFile)
		if e != nil {
			return nil, e
		}
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(b)))
	}
	return req, nil
}

// Unwrap preserves ResponseController streaming and flush support.
type responseStatus struct {
	http.ResponseWriter
	status  int
	written bool
}

func (w *responseStatus) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w *responseStatus) WriteHeader(status int) {
	if !w.written {
		w.status = status
		w.written = true
		w.ResponseWriter.WriteHeader(status)
	}
}

func (w *responseStatus) Write(b []byte) (int, error) {
	if !w.written {
		w.WriteHeader(200)
	}
	return w.ResponseWriter.Write(b)
}

func rewriteMultipart(body []byte, contentType, model string) ([]byte, string, error) {
	_, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		return nil, "", err
	}
	reader := multipart.NewReader(bytes.NewReader(body), params["boundary"])
	var out bytes.Buffer
	writer := multipart.NewWriter(&out)
	for {
		part, err := reader.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, "", err
		}
		dst, err := writer.CreatePart(part.Header)
		if err != nil {
			return nil, "", err
		}
		if part.FormName() == "model" {
			_, err = io.WriteString(dst, model)
		} else {
			_, err = io.Copy(dst, part)
		}
		if err != nil {
			return nil, "", err
		}
		part.Close()
	}
	if err = writer.Close(); err != nil {
		return nil, "", err
	}
	return out.Bytes(), writer.FormDataContentType(), nil
}

// Forwarded addresses are trusted only from explicitly configured ingress peers.
func (s *Server) clientAddress(r *http.Request) netip.Addr {
	return keymaterial.ClientAddress(r, s.TrustedProxies)
}

func (s *Server) guardEnabled(ctx context.Context, tenant string) bool {
	if s.Guard == nil {
		return false
	}
	if g, ok := s.Guard.(interface {
		Enabled(context.Context, string) bool
	}); ok {
		return g.Enabled(ctx, tenant)
	}
	return true
}
