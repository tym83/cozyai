package serverless

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tym83/cozyai/internal/keymaterial"
	"github.com/tym83/cozyai/internal/store"
)

type fakeJobs struct {
	store.Jobs
	ep        store.ServerlessEndpoint
	job       store.Job
	webhook   []store.WebhookDelivery
	delivered bool
	retry     time.Duration
}

func (f *fakeJobs) GetEndpoint(context.Context, string) (store.ServerlessEndpoint, error) {
	return f.ep, nil
}
func (f *fakeJobs) Enqueue(_ context.Context, j store.Job, _ int) error    { f.job = j; return nil }
func (f *fakeJobs) Get(context.Context, string, string) (store.Job, error) { return f.job, nil }
func (f *fakeJobs) ClaimWebhooks(context.Context, int, time.Duration) ([]store.WebhookDelivery, error) {
	return f.webhook, nil
}

func (f *fakeJobs) FinishWebhook(_ context.Context, _, _, _ string, b bool, d time.Duration) error {
	f.delivered = b
	f.retry = d
	return nil
}

func testServer() *Server {
	q := &fakeJobs{ep: store.ServerlessEndpoint{ID: "echoendpoint01", Tenant: "one", MaxAttempts: 3, ExecutionTimeout: time.Minute, ResultTTL: time.Hour}}
	return New(q, AuthFunc(func(context.Context, string, netip.Addr) (store.APIKey, error) {
		return store.APIKey{Tenant: "one"}, nil
	}))
}

func TestClientAuthSuspensionAndInput(t *testing.T) {
	for _, tc := range []struct {
		name, tenant, body string
		susp               store.SuspendReason
		status             int
	}{
		{"accepted", "one", `{"input":{"a":1}}`, store.NotSuspended, 200},
		{"isolation", "two", `{"input":1}`, store.NotSuspended, 404},
		{"user suspend", "one", `{"input":1}`, store.SuspendedByUser, 409},
		{"usage suspend", "one", `{"input":1}`, store.SuspendedByUsage, 402},
		{"missing input", "one", `{}`, store.NotSuspended, 400},
		{"bad policy", "one", `{"input":1,"policy":{"executionTimeout":-1}}`, store.NotSuspended, 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := testServer()
			q := s.Jobs.(*fakeJobs)
			q.ep.Tenant = tc.tenant
			q.ep.Suspended = tc.susp
			w := httptest.NewRecorder()
			s.Public().ServeHTTP(w, httptest.NewRequest("POST", "/v2/echoendpoint01/run", strings.NewReader(tc.body)))
			if w.Code != tc.status {
				t.Fatalf("%d %s", w.Code, w.Body)
			}
		})
	}
}

func TestLargePayloadRoundtrip(t *testing.T) {
	s := testServer()
	s.Blobs = &MemoryBlobs{}
	body := `{"input":"` + strings.Repeat("x", store.InlineLimit) + `"}`
	w := httptest.NewRecorder()
	s.Public().ServeHTTP(w, httptest.NewRequest("POST", "/v2/echoendpoint01/run", strings.NewReader(body)))
	if w.Code != 200 {
		t.Fatal(w.Body)
	}
	j := s.Jobs.(*fakeJobs).job
	if len(j.Input) != 0 || j.InputRef == "" {
		t.Fatal("payload not offloaded")
	}
	b, e := s.load(t.Context(), j.Input, j.InputRef)
	if e != nil || len(b) != store.InlineLimit+2 {
		t.Fatalf("load: %d %v", len(b), e)
	}
}

func TestWorkerAndInternalFailClosed(t *testing.T) {
	s := testServer()
	for _, x := range []struct {
		handler http.Handler
		url     string
		code    int
	}{{s.Public(), "/v2/echoendpoint01/job-take/worker", 401}, {s.Internal(), "/internal/v1/endpoints/echoendpoint01/queue", 403}} {
		w := httptest.NewRecorder()
		x.handler.ServeHTTP(w, httptest.NewRequest("GET", x.url, nil))
		if w.Code != x.code {
			t.Fatalf("%d", w.Code)
		}
	}
}

func TestWebhookSignatureAndRetry(t *testing.T) {
	s := testServer()
	s.WebhookSecret = []byte(strings.Repeat("s", 32))
	q := s.Jobs.(*fakeJobs)
	calls := 0
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		b, _ := io.ReadAll(r.Body)
		var v map[string]any
		if json.Unmarshal(b, &v) != nil || v["id"] != "job" {
			t.Error(string(b))
		}
		want := "sha256=" + hex.EncodeToString(Digest(Digest(s.WebhookSecret, "one"), r.Header.Get("X-CozyAI-Timestamp")+"."+string(b)))
		if r.Header.Get("X-CozyAI-Signature") != want || r.Header.Get("X-CozyAI-Timestamp") == "" {
			t.Error("missing signature")
		}
		if calls == 1 {
			w.WriteHeader(500)
		}
	}))
	defer receiver.Close()
	s.WebhookClient = receiver.Client()
	q.webhook = []store.WebhookDelivery{{Job: store.Job{ID: "job", Tenant: "one", State: store.JobCompleted, WebhookURL: receiver.URL}, Attempts: 1}}
	if e := s.DeliverWebhooks(t.Context()); e != nil || q.delivered || q.retry != 10*time.Second {
		t.Fatalf("retry %v %v %v", e, q.delivered, q.retry)
	}
	q.webhook[0].Attempts = 2
	if e := s.DeliverWebhooks(t.Context()); e != nil || !q.delivered {
		t.Fatalf("delivery: %v", e)
	}
}

func TestWebhookAddressRestrictions(t *testing.T) {
	for _, a := range []string{"127.0.0.1", "10.0.0.1", "169.254.169.254", "::1", "fc00::1", "100.100.100.200"} {
		if publicIP(netip.MustParseAddr(a)) {
			t.Error(a)
		}
	}
	if !publicIP(netip.MustParseAddr("8.8.8.8")) {
		t.Fatal("public blocked")
	}
}

func TestTrustedIngressKeyCIDR(t *testing.T) {
	for _, trusted := range []bool{false, true} {
		s := testServer()
		if trusted {
			s.TrustedProxies = []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}
		}
		s.Auth = AuthFunc(func(_ context.Context, _ string, addr netip.Addr) (store.APIKey, error) {
			k := store.APIKey{Tenant: "one", AllowedModels: []string{"echoendpoint01"}, AllowedCIDRs: []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")}}
			return k, keymaterial.Validate(k, addr, time.Now())
		})
		r := httptest.NewRequest("POST", "/v2/echoendpoint01/run", strings.NewReader(`{"input":1}`))
		r.RemoteAddr = "10.0.0.1:123"
		r.Header.Set("X-Forwarded-For", "192.0.2.42")
		w := httptest.NewRecorder()
		s.Public().ServeHTTP(w, r)
		want := 401
		if trusted {
			want = 200
		}
		if w.Code != want {
			t.Fatalf("trusted=%v: %d %s", trusted, w.Code, w.Body)
		}
	}
}

func TestCorporateWebhookProxyRejectsPrivateTargets(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	client := NewWebhookClient()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://127.0.0.1:8443/private", nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := client.Do(request)
	if err == nil {
		_ = response.Body.Close()
		t.Fatal("private webhook target accepted through proxy")
	}
	if !strings.Contains(err.Error(), "not public") {
		t.Fatal("target was not rejected before dialing proxy", err)
	}
}

func TestPrivateWebhookAllowlist(t *testing.T) {
	for _, tc := range []struct {
		host, allowed string
		wantCalls     int
	}{
		{"10.20.30.40", "", 0},
		{"10.20.30.40", "10.20.30.40", 1},
		{"10.20.30.40", "10.20.30.41", 0},
		{"127.0.0.1", "127.0.0.1", 0},
		{"169.254.169.254", "169.254.169.254", 0},
	} {
		t.Run(tc.host+"/"+tc.allowed, func(t *testing.T) {
			var calls atomic.Int64
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				http.Error(w, "fixture refuses tunnel", http.StatusForbidden)
			}))
			defer proxy.Close()
			t.Setenv("HTTPS_PROXY", proxy.URL)
			t.Setenv("COZYAI_WEBHOOK_ALLOWED_HOSTS", tc.allowed)
			request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://"+tc.host+"/callback", nil)
			if err != nil {
				t.Fatal(err)
			}
			response, err := NewWebhookClient().Do(request)
			if err == nil {
				_ = response.Body.Close()
				t.Fatal("fixture unexpectedly succeeded")
			}
			if calls.Load() != int64(tc.wantCalls) {
				t.Fatalf("proxy calls=%d want=%d: %v", calls.Load(), tc.wantCalls, err)
			}
		})
	}
}
