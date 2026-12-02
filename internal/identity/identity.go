// Package identity authenticates bearer tokens that are not gateway API
// keys: Keycloak (OIDC) user tokens and Kubernetes ServiceAccount tokens,
// and authorises key administration in a tenant.
//
// A Keycloak token is exchanged for a gateway identity (RFC 8693
// semantics): the gateway validates the subject token against the issuer's
// JWKS, maps its groups to tenant memberships and acts as that user, so
// usage is attributed to the user and not to a shared key. A delegated
// token (claim "act") records the acting party as well.
package identity

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	authnv1 "k8s.io/api/authentication/v1"
	authzv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// Roles of a tenant membership, following Cozystack tenant groups
// (<tenant>-super-admin, -admin, -use, -view).
const (
	RoleSuperAdmin = "super-admin"
	RoleAdmin      = "admin"
	RoleUse        = "use"
	RoleView       = "view"
	RoleDeveloper  = "developer"
	RoleViewer     = "viewer"
	RoleBilling    = "billing"
)

// Membership is a user's role in a tenant namespace.
type Membership struct {
	Tenant string
	Role   string
}

// User is an authenticated person or workload.
type User struct {
	// Subject is the stable id: OIDC "sub" or the Kubernetes username.
	Subject string
	Issuer  string
	// Username is the Kubernetes-style user name used in
	// SubjectAccessReviews ("oidc:<preferred_username>" style mapping is
	// configurable; ServiceAccounts are system:serviceaccount:<ns>:<name>).
	Username string
	Groups   []string
	// Memberships are derived from Groups (OIDC) or from the namespace of
	// a ServiceAccount.
	Memberships []Membership
	// Actor is the acting party of a delegated token ("act.sub").
	Actor string
	// ServiceAccount is true for Kubernetes ServiceAccount tokens.
	ServiceAccount bool
}

// TenantFor picks the tenant of a request: the requested one if the user
// is a member with one of roles, or the only such tenant when none is
// requested.
func (u User) TenantFor(requested string, roles ...string) (string, error) {
	var ok []string
	for _, m := range u.Memberships {
		if len(roles) == 0 || slices.Contains(roles, m.Role) {
			if !slices.Contains(ok, m.Tenant) {
				ok = append(ok, m.Tenant)
			}
		}
	}
	if requested != "" {
		if slices.Contains(ok, requested) {
			return requested, nil
		}
		return "", fmt.Errorf("%s has no %v role in %s", u.Subject, roles, requested)
	}
	switch len(ok) {
	case 0:
		return "", fmt.Errorf("%s is not a member of any tenant", u.Subject)
	case 1:
		return ok[0], nil
	}
	return "", fmt.Errorf("%s is a member of several tenants; set the X-Tenant header", u.Subject)
}

// ErrNotRecognised means no configured authenticator accepts the token.
var ErrNotRecognised = errors.New("token not recognised")

// Authenticator verifies a bearer token.
type Authenticator interface {
	Authenticate(ctx context.Context, token string) (User, error)
}

// DefaultGroupPattern maps Cozystack tenant groups to memberships. A
// leading "/" (Keycloak full group path) is ignored.
const DefaultGroupPattern = `^(?P<tenant>tenant-[a-z0-9-]+?)-(?P<role>super-admin|admin|use|view)$`

// OIDCConfig configures Keycloak token validation.
type OIDCConfig struct {
	IssuerURL string `json:"issuerURL"`
	// ClientID is the expected audience.
	ClientID string `json:"clientID"`
	// GroupsClaim defaults to "groups".
	GroupsClaim string
	// UsernamePrefix is prepended to preferred_username for
	// SubjectAccessReviews, matching the API server's --oidc-username-prefix
	// (default "oidc:" is not assumed; empty means no prefix).
	UsernamePrefix string
	// GroupsPrefix likewise matches --oidc-groups-prefix.
	GroupsPrefix string
	// GroupPattern overrides DefaultGroupPattern; it must have the named
	// groups "tenant" and "role".
	GroupPattern string
	// Verifier overrides discovery (tests).
	Verifier *oidc.IDTokenVerifier `json:"-"`
	// GroupMappings disables regex mapping when nonempty. Keys are exact upstream group IDs.
	GroupMappings map[string][]Membership `json:"groupMappings,omitempty"`
	// RequiredACR accepts only explicitly configured authentication assurance levels.
	RequiredAMR             []string `json:"requiredAMR,omitempty"`
	MaxTokenAgeSeconds      int      `json:"maxTokenAgeSeconds,omitempty"`
	MaxTokenLifetimeSeconds int      `json:"maxTokenLifetimeSeconds,omitempty"`
	RequiredACR             []string `json:"requiredACR,omitempty"`
}

// OIDC validates Keycloak tokens.
type OIDC struct {
	cfg      OIDCConfig
	verifier *oidc.IDTokenVerifier
	groupRE  *regexp.Regexp
}

// NewOIDC discovers the issuer and builds a verifier.
func NewOIDC(ctx context.Context, cfg OIDCConfig) (*OIDC, error) {
	if cfg.GroupsClaim == "" {
		cfg.GroupsClaim = "groups"
	}
	if cfg.GroupPattern == "" {
		cfg.GroupPattern = DefaultGroupPattern
	}
	re, err := regexp.Compile(cfg.GroupPattern)
	if err != nil {
		return nil, fmt.Errorf("group pattern: %w", err)
	}
	if re.SubexpIndex("tenant") < 0 || re.SubexpIndex("role") < 0 {
		return nil, errors.New("group pattern needs named groups tenant and role")
	}
	if cfg.ClientID == "" {
		return nil, errors.New("OIDC audience is required")
	}
	v := cfg.Verifier
	if v == nil {
		p, err := oidc.NewProvider(ctx, cfg.IssuerURL)
		if err != nil {
			return nil, fmt.Errorf("oidc discovery: %w", err)
		}
		v = p.Verifier(&oidc.Config{ClientID: cfg.ClientID})
	}
	return &OIDC{cfg: cfg, verifier: v, groupRE: re}, nil
}

// Issuer returns the configured issuer.
func (o *OIDC) Issuer() string { return o.cfg.IssuerURL }

// Authenticate implements Authenticator.
func (o *OIDC) Authenticate(ctx context.Context, raw string) (User, error) {
	if iss := UnverifiedIssuer(raw); iss == "" || iss != o.cfg.IssuerURL {
		return User{}, ErrNotRecognised
	}
	tok, err := o.verifier.Verify(ctx, raw)
	if err != nil {
		return User{}, fmt.Errorf("oidc: %w", err)
	}
	var claims map[string]any
	if err := tok.Claims(&claims); err != nil {
		return User{}, err
	}
	if tok.Subject == "" {
		return User{}, errors.New("OIDC subject is required")
	}
	if len(o.cfg.RequiredACR) > 0 {
		acr, _ := claims["acr"].(string)
		if !slices.Contains(o.cfg.RequiredACR, acr) {
			return User{}, errors.New("required authentication assurance missing")
		}
	}
	if len(o.cfg.RequiredAMR) > 0 {
		values, _ := claims["amr"].([]any)
		for _, required := range o.cfg.RequiredAMR {
			found := false
			for _, v := range values {
				if v == required {
					found = true
				}
			}
			if !found {
				return User{}, errors.New("required authentication method missing")
			}
		}
	}
	if o.cfg.MaxTokenAgeSeconds > 0 {
		iat, ok := claims["iat"].(float64)
		if !ok || time.Since(time.Unix(int64(iat), 0)) > time.Duration(o.cfg.MaxTokenAgeSeconds)*time.Second {
			return User{}, errors.New("token requires refresh")
		}
	}
	if o.cfg.MaxTokenLifetimeSeconds > 0 {
		iat, ok := claims["iat"].(float64)
		issued := time.Unix(int64(iat), 0)
		if !ok || issued.After(time.Now().Add(30*time.Second)) || tok.Expiry.Sub(issued) > time.Duration(o.cfg.MaxTokenLifetimeSeconds)*time.Second {
			return User{}, errors.New("token lifetime exceeds policy")
		}
	}
	if nbf, ok := claims["nbf"].(float64); ok && time.Now().Before(time.Unix(int64(nbf), 0)) {
		return User{}, errors.New("token not yet valid")
	}
	u := User{Subject: tok.Subject, Issuer: o.cfg.IssuerURL}
	name, _ := claims["preferred_username"].(string)
	if name == "" {
		name = tok.Subject
	}
	u.Username = o.cfg.UsernamePrefix + name
	if act, ok := claims["act"].(map[string]any); ok {
		u.Actor, _ = act["sub"].(string)
	}
	if gs, ok := claims[o.cfg.GroupsClaim].([]any); ok {
		for _, g := range gs {
			s, ok := g.(string)
			if !ok {
				continue
			}
			// Corporate mappings use the exact signed group identifier. Only
			// the legacy Cozystack regex adapter normalizes Keycloak paths.
			if len(o.cfg.GroupMappings) == 0 {
				s = strings.TrimPrefix(s, "/")
			}
			u.Groups = append(u.Groups, o.cfg.GroupsPrefix+s)
			if len(o.cfg.GroupMappings) > 0 {
				u.Memberships = append(u.Memberships, o.cfg.GroupMappings[s]...)
			} else if m := o.groupRE.FindStringSubmatch(s); m != nil {
				u.Memberships = append(u.Memberships, Membership{Tenant: m[o.groupRE.SubexpIndex("tenant")], Role: m[o.groupRE.SubexpIndex("role")]})
			}
		}
	}
	return u, nil
}

// UnverifiedIssuer returns the "iss" claim of a JWT without verifying it,
// to choose the authenticator; it returns "" for non-JWTs.
func UnverifiedIssuer(raw string) string {
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return ""
	}
	b, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return ""
	}
	var c struct {
		Iss string `json:"iss"`
	}
	if json.Unmarshal(b, &c) != nil {
		return ""
	}
	return c.Iss
}

// TokenReviewer validates Kubernetes ServiceAccount (or any API server)
// tokens through the TokenReview API.
type TokenReviewer struct {
	Client    kubernetes.Interface
	Audiences []string
}

// Authenticate implements Authenticator.
func (r *TokenReviewer) Authenticate(ctx context.Context, raw string) (User, error) {
	tr, err := r.Client.AuthenticationV1().TokenReviews().Create(ctx, &authnv1.TokenReview{
		Spec: authnv1.TokenReviewSpec{Token: raw, Audiences: r.Audiences},
	}, metav1.CreateOptions{})
	if err != nil {
		return User{}, fmt.Errorf("tokenreview: %w", err)
	}
	if !tr.Status.Authenticated {
		return User{}, ErrNotRecognised
	}
	u := User{Subject: tr.Status.User.Username, Username: tr.Status.User.Username, Groups: tr.Status.User.Groups}
	if rest, ok := strings.CutPrefix(u.Username, "system:serviceaccount:"); ok {
		u.ServiceAccount = true
		if ns, _, ok := strings.Cut(rest, ":"); ok {
			// A ServiceAccount may use models of its namespace; what it may
			// administer is decided by SubjectAccessReview.
			u.Memberships = []Membership{{Tenant: ns, Role: RoleUse}}
		}
	}
	return u, nil
}

// Chain tries authenticators in order; the first that recognises the
// token decides.
type Chain []Authenticator

// Authenticate implements Authenticator.
func (c Chain) Authenticate(ctx context.Context, raw string) (User, error) {
	for _, a := range c {
		if a == nil {
			continue
		}
		u, err := a.Authenticate(ctx, raw)
		if errors.Is(err, ErrNotRecognised) {
			continue
		}
		return u, err
	}
	return User{}, ErrNotRecognised
}

// Authorizer decides whether a user may perform verb on API keys of a
// tenant ("create", "list", "get", "delete").
type Authorizer interface {
	Allowed(ctx context.Context, u User, verb, tenant string) (bool, error)
}

// SARAuthorizer asks the API server with a SubjectAccessReview on
// apikeys.ai.aenix.io in the tenant namespace, so key administration
// follows the same RBAC as the APIKey objects themselves.
type SARAuthorizer struct {
	Client kubernetes.Interface
}

// Allowed implements Authorizer.
func (a *SARAuthorizer) Allowed(ctx context.Context, u User, verb, tenant string) (bool, error) {
	sar, err := a.Client.AuthorizationV1().SubjectAccessReviews().Create(ctx, &authzv1.SubjectAccessReview{
		Spec: authzv1.SubjectAccessReviewSpec{
			User:   u.Username,
			Groups: u.Groups,
			ResourceAttributes: &authzv1.ResourceAttributes{
				Namespace: tenant, Verb: verb, Group: "ai.aenix.io", Resource: "apikeys",
			},
		},
	}, metav1.CreateOptions{})
	if err != nil {
		return false, fmt.Errorf("subjectaccessreview: %w", err)
	}
	return sar.Status.Allowed, nil
}

// GroupAuthorizer decides from tenant memberships alone (installations
// without API server access for the gateway, and tests): admins may do
// everything, viewers may read.
type GroupAuthorizer struct{}

// Allowed implements Authorizer.
func (GroupAuthorizer) Allowed(_ context.Context, u User, verb, tenant string) (bool, error) {
	for _, m := range u.Memberships {
		if m.Tenant != tenant {
			continue
		}
		switch m.Role {
		case RoleAdmin, RoleSuperAdmin:
			return true, nil
		case RoleView, RoleViewer:
			if verb == "get" || verb == "list" {
				return true, nil
			}
		}
	}
	return false, nil
}
