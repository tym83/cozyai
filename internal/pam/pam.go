// Package pam implements a fail-closed credential handoff to a recording PAM proxy.
package pam

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/tym83/cozyai/internal/identity"
	authv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

type Target struct {
	Namespace      string `json:"namespace"`
	ServiceAccount string `json:"serviceAccount"`
}
type Config struct {
	ProxyIDs       []string          `json:"proxyIDs"`
	OperatorGroups []string          `json:"operatorGroups"`
	Targets        map[string]Target `json:"targets"`
	HookURL        string            `json:"hookURL"`
	HookTokenFile  string            `json:"hookTokenFile"`
	Audience       string            `json:"audience"`
}
type Handler struct {
	Config    Config
	Auth      identity.Authenticator
	Kube      kubernetes.Interface
	Client    *http.Client
	HookToken string
}

func New(c Config, a identity.Authenticator, k kubernetes.Interface) (*Handler, error) {
	if !strings.HasPrefix(c.HookURL, "https://") || len(c.ProxyIDs) == 0 || len(c.OperatorGroups) == 0 || len(c.Targets) == 0 || c.Audience == "" || a == nil {
		return nil, errors.New("PAM requires TLS hook, proxy identities, operator groups, targets, audience and corporate authentication")
	}
	token, e := os.ReadFile(c.HookTokenFile)
	if e != nil {
		return nil, e
	}
	if len(strings.TrimSpace(string(token))) < 32 {
		return nil, errors.New("PAM hook token too short")
	}
	return &Handler{Config: c, Auth: a, Kube: k, HookToken: strings.TrimSpace(string(token)), Client: &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}

type event struct {
	ID        string    `json:"id"`
	Action    string    `json:"action"`
	Actor     string    `json:"actor"`
	Issuer    string    `json:"issuer"`
	Target    string    `json:"target"`
	Ticket    string    `json:"ticket"`
	Reason    string    `json:"reason"`
	SessionID string    `json:"sessionID,omitempty"`
	ExpiresAt time.Time `json:"expiresAt"`
}
type ack struct {
	Approved  bool   `json:"approved"`
	Recording bool   `json:"recording"`
	SessionID string `json:"sessionID"`
}

func (h *Handler) hook(ctx context.Context, e event) (ack, error) {
	b, _ := json.Marshal(e)
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, h.Config.HookURL, bytes.NewReader(b))
	if err != nil {
		return ack{}, err
	}
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "Bearer "+h.HookToken)
	resp, err := h.Client.Do(r)
	if err != nil {
		return ack{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ack{}, fmt.Errorf("PAM hook status %d", resp.StatusCode)
	}
	var out ack
	err = json.NewDecoder(io.LimitReader(resp.Body, 8192)).Decode(&out)
	return out, err
}
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	deny := func(code int) {
		slog.Warn("breakglass denied", "status", code)
		http.Error(w, http.StatusText(code), code)
	}
	if r.Method != http.MethodPost {
		deny(405)
		return
	}
	if r.TLS == nil || len(r.TLS.VerifiedChains) == 0 || len(r.TLS.VerifiedChains[0]) == 0 {
		deny(401)
		return
	}
	cert := r.TLS.VerifiedChains[0][0]
	if len(cert.URIs) != 1 || time.Now().After(cert.NotAfter) || !slices.Contains(h.Config.ProxyIDs, cert.URIs[0].String()) {
		deny(403)
		return
	}
	raw, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		deny(401)
		return
	}
	u, err := h.Auth.Authenticate(r.Context(), raw)
	if err != nil {
		deny(401)
		return
	}
	allowed := false
	for _, g := range u.Groups {
		if slices.Contains(h.Config.OperatorGroups, g) {
			allowed = true
		}
	}
	if !allowed {
		deny(403)
		return
	}
	var in struct{ Target, Ticket, Reason string }
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192))
	dec.DisallowUnknownFields()
	if dec.Decode(&in) != nil || strings.TrimSpace(in.Ticket) == "" || strings.TrimSpace(in.Reason) == "" {
		deny(400)
		return
	}
	target, ok := h.Config.Targets[in.Target]
	if !ok {
		deny(403)
		return
	}
	ev := event{ID: uuid.NewString(), Action: "breakglass.request", Actor: u.Subject, Issuer: u.Issuer, Target: in.Target, Ticket: in.Ticket, Reason: in.Reason, ExpiresAt: time.Now().UTC().Add(10 * time.Minute)}
	ack, err := h.hook(r.Context(), ev)
	if err != nil || !ack.Approved || !ack.Recording || ack.SessionID == "" {
		deny(503)
		return
	}
	ttl := int64(600)
	credential, err := h.Kube.CoreV1().ServiceAccounts(target.Namespace).CreateToken(r.Context(), target.ServiceAccount, &authv1.TokenRequest{Spec: authv1.TokenRequestSpec{Audiences: []string{h.Config.Audience}, ExpirationSeconds: &ttl}}, metav1.CreateOptions{})
	if err != nil {
		deny(503)
		return
	}
	expires := credential.Status.ExpirationTimestamp.Time
	if expires.After(ev.ExpiresAt.Add(5*time.Second)) || !expires.After(time.Now()) || credential.Status.Token == "" {
		deny(503)
		return
	}
	ev.Action = "breakglass.issued"
	ev.SessionID = ack.SessionID
	ev.ExpiresAt = expires
	confirmed, err := h.hook(r.Context(), ev)
	if err != nil || !confirmed.Approved || !confirmed.Recording || confirmed.SessionID != ack.SessionID {
		deny(503)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"token": credential.Status.Token, "expiresAt": expires, "sessionID": ack.SessionID})
}
