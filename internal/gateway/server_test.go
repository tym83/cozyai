package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"github.com/prometheus/client_golang/prometheus"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"

	ai "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/gateway/identity"
	"github.com/tym83/cozyai/internal/gateway/keys"
	"github.com/tym83/cozyai/internal/gateway/limits"
	"github.com/tym83/cozyai/internal/gateway/routing"
	"github.com/tym83/cozyai/internal/store"
	gwtest "github.com/tym83/cozyai/internal/store/storetest"
	"github.com/tym83/cozyai/internal/usage"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

type recording struct {
	mu     sync.Mutex
	events []usage.TokenUsage
}

func (r *recording) Append(e usage.TokenUsage) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, e)
	return nil
}
func setup(t *testing.T, up http.Handler) (*Server, string, *recording) {
	t.Helper()
	srv := httptest.NewServer(up)
	t.Cleanup(srv.Close)
	scheme := runtime.NewScheme()
	_ = ai.AddToScheme(scheme)
	ep := &ai.InferenceEndpoint{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-a", Name: "ep"}, Spec: ai.InferenceEndpointSpec{Publish: &ai.Publish{Name: "model"}, Revisions: []ai.EndpointRevision{{Name: "r1", Weight: 100}}}, Status: ai.InferenceEndpointStatus{State: ai.EndpointReady, ServiceURL: srv.URL}}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ep).Build()
	st := gwtest.NewAPIKeys()
	ring, e := keys.NewKeyring("1", map[string][]byte{"1": bytes.Repeat([]byte("p"), 32)})
	if e != nil {
		t.Fatal(e)
	}
	raw, p, e := keys.Generate()
	if e != nil {
		t.Fatal(e)
	}
	k := store.APIKey{ID: "key", Prefix: p, HMACKeyID: "1", HMAC: ring.Sum("1", raw), Tenant: "tenant-a", OwnerKind: "user", Owner: "alice", Project: "project", Component: "component", AISystem: "system"}
	if e = st.Create(context.Background(), k); e != nil {
		t.Fatal(e)
	}
	cache := keys.NewCache(st, ring, keys.CacheOptions{})
	if e = cache.FullSync(context.Background()); e != nil {
		t.Fatal(e)
	}
	rec := &recording{}
	s := &Server{Keys: cache, Router: &routing.Router{Client: cl}, Activator: &routing.Activator{Client: cl}, Limits: &limits.Manager{Replicas: 1}, Policy: &Policy{Client: cl}, Journal: rec}
	s.Admin = &Admin{Store: st, Cache: cache, Auth: fixedAuth{}, Authorizer: identity.GroupAuthorizer{}}
	return s, raw, rec
}
func request(s http.Handler, key, route, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", route, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+key)
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w
}
func TestInferenceRoutesAndUsage(t *testing.T) {
	for path := range routes {
		// Tensor inference has separate payload and billing coverage in backend_test.go.
		if path == "/v1/predict" {
			continue
		}
		t.Run(path, func(t *testing.T) {
			s, key, rec := setup(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != path {
					t.Error(r.URL.Path)
				}
				b, _ := io.ReadAll(r.Body)
				if !bytes.Contains(b, []byte(`"tools"`)) {
					t.Error("tools lost")
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"hello"}}],"usage":{"prompt_tokens":10,"completion_tokens":3,"prompt_tokens_details":{"cached_tokens":4}}}`))
			}))
			w := request(s, key, path, `{"model":"model","tools":[{"type":"function","function":{"name":"x"}}],"response_format":{"type":"json_schema"}}`)
			if w.Code != 200 {
				t.Fatal(w.Code, w.Body.String())
			}
			if len(rec.events) != 1 {
				t.Fatal(rec.events)
			}
			e := rec.events[0]
			if e.Estimated || e.InputTokens != 10 || e.OutputTokens != 3 || e.CachedInputTokens != 4 || e.User != "alice" || e.AISystem != "system" {
				t.Fatalf("usage %+v", e)
			}
		})
	}
}
func TestSSEUsageInjectionStrippingAndEstimation(t *testing.T) {
	for _, withUsage := range []bool{false, true} {
		for _, clientUsage := range []bool{false, true} {
			s, key, rec := setup(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				if !bytes.Contains(b, []byte(`"include_usage":true`)) {
					t.Error("usage not requested")
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hello world\"}}]}\n\n")
				w.(http.Flusher).Flush()
				if withUsage {
					_, _ = io.WriteString(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":12,\"completion_tokens\":4}}\n\n")
				}
				_, _ = io.WriteString(w, "data: [DONE]\n\n")
			}))
			body := `{"model":"model","stream":true}`
			if clientUsage {
				body = `{"model":"model","stream":true,"stream_options":{"include_usage":true}}`
			}
			w := request(s, key, "/v1/chat/completions", body)
			if w.Code != 200 || !strings.Contains(w.Body.String(), "[DONE]") {
				t.Fatal(w.Code, w.Body.String())
			}
			if strings.Contains(w.Body.String(), `"usage"`) != (withUsage && clientUsage) {
				t.Fatal("usage leak", w.Body.String())
			}
			e := rec.events[0]
			if e.Estimated == withUsage {
				t.Fatal("estimated", e)
			}
			if withUsage && (e.InputTokens != 12 || e.OutputTokens != 4) {
				t.Fatal(e)
			}
			if !withUsage && e.OutputTokens != 3 {
				t.Fatal(e)
			}
		}
	}
}
func TestRefusalsAndUpstreamErrorsNotBilled(t *testing.T) {
	s, key, rec := setup(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500) }))
	if w := request(s, key, "/v1/chat/completions", `{"model":"model"}`); w.Code != 502 {
		t.Fatal(w.Code)
	}
	if len(rec.events) != 0 {
		t.Fatal("upstream error billed")
	}
	if w := request(s, "bad", "/v1/chat/completions", `{}`); w.Code != 401 {
		t.Fatal(w.Code)
	}
	s.BodyLimits = map[string]int64{"/v1/chat/completions": 2}
	if w := request(s, key, "/v1/chat/completions", `{"model":"model"}`); w.Code != 413 {
		t.Fatal(w.Code)
	}
	s.Drain()
	if w := request(s, key, "/v1/chat/completions", `{}`); w.Code != 503 {
		t.Fatal(w.Code)
	}
}

type fixedAuth struct{}

func (fixedAuth) Authenticate(context.Context, string) (identity.User, error) {
	return identity.User{Subject: "admin", Memberships: []identity.Membership{{Tenant: "tenant-a", Role: identity.RoleAdmin}}}, nil
}
func TestAdminCreateListExportRevoke(t *testing.T) {
	s, _, _ := setup(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	w := request(s.Admin, "admin", "/admin/v1/keys", `{"name":"new","spec":{"owner":{"name":"alice","kind":"user"},"allowedModels":["model"]}}`)
	if w.Code != 201 {
		t.Fatal(w.Code, w.Body.String())
	}
	var v keyView
	if e := json.Unmarshal(w.Body.Bytes(), &v); e != nil {
		t.Fatal(e)
	}
	if v.Key == "" {
		t.Fatal("no material")
	}
	for _, path := range []string{"/admin/v1/keys", "/admin/v1/keys/" + v.ID + "?format=manifest"} {
		r := httptest.NewRequest("GET", path, nil)
		r.Header.Set("Authorization", "Bearer admin")
		w := httptest.NewRecorder()
		s.Admin.ServeHTTP(w, r)
		if w.Code != 200 || strings.Contains(w.Body.String(), v.Key) || strings.Contains(w.Body.String(), "HMAC") {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	r := httptest.NewRequest("DELETE", "/admin/v1/keys/"+v.ID, nil)
	r.Header.Set("Authorization", "Bearer admin")
	w = httptest.NewRecorder()
	s.Admin.ServeHTTP(w, r)
	if w.Code != 204 {
		t.Fatal(w.Code, w.Body.String())
	}
	if w = request(s, v.Key, "/v1/chat/completions", `{"model":"model"}`); w.Code != 401 {
		t.Fatal("revoked accepted", w.Code)
	}
}
func TestSSEBackpressureAndAbort(t *testing.T) {
	c := &counts{}
	rd := &observedReader{Reader: strings.NewReader(strings.Repeat("data: {\"choices\":[{\"delta\":{\"content\":\"1234\"}}]}\n\n", 10000))}
	w := &failingWriter{}
	if err := streamSSE(w, rd, c, false, nil, nil); err == nil {
		t.Fatal("disconnect ignored")
	}
	if rd.n > 64<<10 {
		t.Fatal("upstream read ahead", rd.n)
	}
	if c.DeltaBytes != 4 {
		t.Fatal(c)
	}
}

type observedReader struct {
	io.Reader
	n int
}

func (r *observedReader) Read(p []byte) (int, error) { n, e := r.Reader.Read(p); r.n += n; return n, e }

type failingWriter struct{}

func (*failingWriter) Header() http.Header       { return http.Header{} }
func (*failingWriter) WriteHeader(int)           {}
func (*failingWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }
func TestAuditNoContent(t *testing.T) {
	var b bytes.Buffer
	a := &Audit{Writer: &b, Stream: "test"}
	a.Record("id", "inference", "alice", "tenant-a", "model", 200)
	var e auditEvent
	if err := json.Unmarshal(bytes.TrimSpace(b.Bytes()), &e); err != nil {
		t.Fatal(err)
	}
	if e.Version != "aep.audit/v1" || e.Sequence != 1 || len(e.Hash) != 64 || e.Details["status"].(float64) != 200 {
		t.Fatal(e)
	}
	a.Record("id2", "inference", "alice", "tenant-a", "model", 200)
	if strings.Contains(b.String(), "prompt") {
		t.Fatal("content logged")
	}
}

func TestDrainKeepsActiveStream(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	s, key, _ := setup(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"first\"}}]}\n\n")
		w.(http.Flusher).Flush()
		close(started)
		<-release
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	srv := httptest.NewServer(s)
	defer srv.Close()
	req, _ := http.NewRequest("POST", srv.URL+"/v1/chat/completions", strings.NewReader(`{"model":"model","stream":true}`))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	<-started
	s.Drain()
	if w := request(s, key, "/v1/chat/completions", `{"model":"model"}`); w.Code != 503 {
		t.Fatal(w.Code)
	}
	close(release)
	data, err := io.ReadAll(resp.Body)
	if err != nil || !bytes.Contains(data, []byte("[DONE]")) {
		t.Fatal(string(data), err)
	}
}

func TestMetricsIncludeRefusals(t *testing.T) {
	s, _, _ := setup(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	reg := prometheus.NewRegistry()
	s.Metrics = NewMetrics(reg)
	if w := request(s, "bad", "/v1/chat/completions", `{}`); w.Code != 401 {
		t.Fatal(w.Code)
	}
	metrics, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, m := range metrics {
		if m.GetName() == "cozyai_gateway_errors_total" && m.Metric[0].Counter.GetValue() == 1 {
			found = true
		}
	}
	if !found {
		t.Fatal("authentication errors are not counted")
	}
}

func TestTrustedProxyAddresses(t *testing.T) {
	s := &Server{TrustedProxies: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}}
	r := httptest.NewRequest("GET", "/v1/models", nil)
	r.RemoteAddr = "10.1.1.1:123"
	r.Header.Set("X-Forwarded-For", "1.2.3.4, 192.0.2.1, 10.1.2.3")
	if ip := s.clientAddress(r); ip.String() != "192.0.2.1" {
		t.Fatal(ip)
	}
	r.RemoteAddr = "198.51.100.1:123"
	if ip := s.clientAddress(r); ip.String() != "198.51.100.1" {
		t.Fatal("spoofed proxy", ip)
	}
}
