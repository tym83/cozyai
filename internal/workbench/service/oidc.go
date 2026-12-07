package service

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"

	"github.com/tym83/cozyai/internal/workbench/rag"
)

// OIDC verifies current organization user identity and group claims.
type OIDC struct {
	Verifier      *oidc.IDTokenVerifier
	Tenant        string
	RequiredGroup string
}

// Authenticate rejects missing, expired or foreign organization identities.
func (o OIDC) Authenticate(ctx context.Context, raw string) (rag.Principal, error) {
	token, err := o.Verifier.Verify(ctx, raw)
	if err != nil {
		return rag.Principal{}, fmt.Errorf("oidc: verify: %w", err)
	}
	now := time.Now().UTC()
	// A token cannot extend a revoked group membership beyond 14 minutes even
	// when the IdP issues longer-lived access tokens. Clients refresh sooner.
	if token.Subject == "" || token.IssuedAt.IsZero() || token.IssuedAt.After(now.Add(30*time.Second)) || !token.IssuedAt.Add(rag.MaxACLAge).After(now.Add(rag.MaxRequestDuration)) {
		return rag.Principal{}, rag.ErrDenied
	}
	var claims struct {
		Groups []string `json:"groups"`
	}
	if err = token.Claims(&claims); err != nil {
		return rag.Principal{}, fmt.Errorf("oidc: claims: %w", err)
	}
	if o.RequiredGroup == "" || !slices.Contains(claims.Groups, o.RequiredGroup) {
		return rag.Principal{}, errors.New("organization membership required")
	}
	expiry := token.Expiry
	if deadline := token.IssuedAt.Add(rag.MaxACLAge); deadline.Before(expiry) {
		expiry = deadline
	}
	return rag.Principal{Tenant: o.Tenant, Subject: token.Subject, Groups: claims.Groups, ValidUntil: expiry}, nil
}
