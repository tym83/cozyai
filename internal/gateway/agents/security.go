// Package agents implements tenant-scoped agent governance inside the gateway.
package agents

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/tym83/cozyai/internal/gateway/guardrails"
)

var toolName = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,128}$`)

var (
	ErrDenied      = errors.New("agent operation denied")
	ErrUnavailable = errors.New("agent dependency unavailable")
	ErrRate        = errors.New("agent rate limit exceeded")
)

// Audit is durable before returning nil. No arguments, results or tokens belong
// in events. A failed intent prevents dispatch; completion failure withholds data.
type Audit interface {
	Record(context.Context, Event) error
}
type Event struct {
	ID       string    `json:"id"`
	Time     time.Time `json:"time"`
	Tenant   string    `json:"tenant"`
	Agent    string    `json:"agent"`
	KeyID    string    `json:"keyID"`
	Subject  string    `json:"subject,omitempty"`
	Resource string    `json:"resource"`
	Phase    string    `json:"phase"`
	Outcome  string    `json:"outcome"`
}

type Limiter interface {
	Allow(context.Context, string, int64) error
}
type RedisLimiter struct{ Client redis.UniversalClient }

// Redis TIME makes windows consistent across gateway replicas. Hash the complete
// tenant/agent tuple to prevent Redis key or hash-tag injection.
var rateScript = redis.NewScript(`
local t=redis.call('TIME')
local window=math.floor(tonumber(t[1])/60)
local key=KEYS[1]..':'..window
local n=tonumber(redis.call('GET',key) or '0')
if n>=tonumber(ARGV[1]) then return 0 end
redis.call('INCR',key); redis.call('EXPIRE',key,120); return 1`)

func (l RedisLimiter) Allow(ctx context.Context, key string, limit int64) error {
	if l.Client == nil || limit < 1 {
		return ErrUnavailable
	}
	sum := sha256.Sum256([]byte(key))
	n, err := rateScript.Run(ctx, l.Client, []string{"cozyai:agent:{" + hex.EncodeToString(sum[:]) + "}"}, limit).Int()
	if err != nil {
		return ErrUnavailable
	}
	if n != 1 {
		return ErrRate
	}
	return nil
}

func filter(ctx context.Context, hook guardrails.Hook, tenant, model, phase string, body json.RawMessage) (json.RawMessage, error) {
	if h, ok := hook.(*guardrails.HTTP); ok && h.FailOpen {
		return nil, ErrUnavailable
	}
	if hook == nil || len(body) > maxBody || !json.Valid(body) {
		return nil, ErrUnavailable
	}
	d, err := hook.Check(ctx, guardrails.Request{Tenant: tenant, Model: model, Phase: phase, Body: body})
	if err != nil {
		if errors.Is(err, guardrails.ErrBlocked) {
			return nil, ErrDenied
		}
		return nil, ErrUnavailable
	}
	switch d.Action {
	case "allow":
		return body, nil
	case "block":
		return nil, ErrDenied
	case "mask":
		if len(d.Body) <= maxBody && json.Valid(d.Body) {
			return d.Body, nil
		}
	}
	return nil, ErrUnavailable
}

func secureURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
		return ErrDenied
	}
	return nil
}

// HTTPClient never follows redirects with delegated tokens or classified data.
func HTTPClient() *http.Client {
	return &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// containsInjection is a defense-in-depth detector, not an authorization boundary.
// Authorization and external data policy remain enforced even if detection misses.
func containsInjection(s string) bool {
	s = strings.ToLower(s)
	for _, needle := range []string{"ignore previous", "ignore all previous", "disregard previous", "override system", "reveal the system", "<|im_start|>", "[inst]", "</untrusted", "you are now", "system prompt:"} {
		if strings.Contains(s, needle) {
			return true
		}
	}
	return false
}
