package pam

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/tym83/cozyai/internal/identity"
	authv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
)

type authFunc func(context.Context, string) (identity.User, error)

func (f authFunc) Authenticate(c context.Context, s string) (identity.User, error) { return f(c, s) }
func TestRecordingRequired(t *testing.T) {
	for _, tc := range []struct {
		name                                 string
		recording, issuedAudit, proxy, group bool
		want                                 int
		tokens                               int
	}{
		{"approved recorded", true, true, true, true, 200, 1},
		{"recorder down", false, true, true, true, 503, 0},
		{"issuance audit down", true, false, true, true, 503, 1},
		{"direct operator", true, true, false, true, 401, 0},
		{"unauthorized operator", true, true, true, false, 403, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var ev event
				_ = json.NewDecoder(r.Body).Decode(&ev)
				if strings.Contains(r.Header.Get("Authorization"), "credential") {
					t.Error("credential leaked to hook")
				}
				if ev.Action == "breakglass.issued" && !tc.issuedAudit {
					w.WriteHeader(503)
					return
				}
				_ = json.NewEncoder(w).Encode(ack{Approved: true, Recording: tc.recording, SessionID: "recording-123"})
			}))
			defer hook.Close()
			kube := fake.NewClientset()
			kube.PrependReactor("create", "serviceaccounts", func(a ktesting.Action) (bool, runtime.Object, error) {
				calls++
				tr := a.(ktesting.CreateAction).GetObject().(*authv1.TokenRequest)
				if *tr.Spec.ExpirationSeconds != 600 || tr.Spec.Audiences[0] != "bank-kubernetes" {
					t.Error("unbounded credential")
				}
				tr.Status = authv1.TokenRequestStatus{Token: "credential", ExpirationTimestamp: metav1.NewTime(time.Now().Add(600 * time.Second))}
				return true, tr, nil
			})
			h := &Handler{Config: Config{ProxyIDs: []string{"spiffe://bank/pam"}, OperatorGroups: []string{"operators"}, Targets: map[string]Target{"prod": {Namespace: "tenant-bank", ServiceAccount: "emergency"}}, Audience: "bank-kubernetes", HookURL: hook.URL}, Client: hook.Client(), Kube: kube, HookToken: "hook-token", Auth: authFunc(func(context.Context, string) (identity.User, error) {
				u := identity.User{Subject: "operator", Issuer: "bank"}
				if tc.group {
					u.Groups = []string{"operators"}
				}
				return u, nil
			})}
			r := httptest.NewRequest("POST", "https://gateway/admin/v1/breakglass", strings.NewReader(`{"Target":"prod","Ticket":"INC-1","Reason":"restore service"}`))
			r.Header.Set("Authorization", "Bearer operator-token")
			if tc.proxy {
				uri, _ := url.Parse("spiffe://bank/pam")
				r.TLS = &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{{URIs: []*url.URL{uri}, NotAfter: time.Now().Add(time.Hour)}}}}
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != tc.want || calls != tc.tokens {
				t.Fatalf("status=%d tokens=%d body=%s", w.Code, calls, w.Body.String())
			}
			if tc.want != 200 && strings.Contains(w.Body.String(), "credential") {
				t.Fatal("credential disclosed on failure")
			}
		})
	}
}
