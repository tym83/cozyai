package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"time"

	"github.com/google/uuid"
	ai "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/gateway/agents"
	"github.com/tym83/cozyai/internal/gateway/apierr"
	"github.com/tym83/cozyai/internal/gateway/limits"
	"github.com/tym83/cozyai/internal/rating"
	"github.com/tym83/cozyai/internal/store"
	"github.com/tym83/cozyai/internal/usage"
)

type externalAccounting struct{ server *Server }

func (s *Server) ExternalAccounting() agents.Accounting { return &externalAccounting{server: s} }

type externalReservation struct {
	server          *Server
	ticket          *limits.Ticket
	price           Price
	event           usage.TokenUsage
	reserved, input int64
}

func (a *externalAccounting) Reserve(ctx context.Context, k store.APIKey, route ai.AgentModelRoute, messages []agents.Message, auditID string) (agents.Reservation, error) {
	s := a.server
	if !s.Ready() || s.Policy == nil || s.Limits == nil || s.Journal == nil {
		return nil, apierr.New(503, apierr.CodeUnavailable, "external accounting unavailable")
	}
	ls, price, org, err := s.Policy.ExternalLimits(ctx, k, route.Provider, route.Model)
	if err != nil {
		var clientErr *apierr.Error
		if errors.As(err, &clientErr) {
			return nil, err
		}
		return nil, apierr.New(503, apierr.CodeUnavailable, "external policy unavailable")
	}
	// UTF-8 byte bound plus per-message and protocol overhead; text-only routes.
	input := int64(4096)
	for _, m := range messages {
		input += int64(len(m.Content) + len(m.Role) + 256)
	}
	reserved := int64(0)
	for _, parts := range [][2]int64{{0, 0}, {input, 0}, {0, input}} {
		n, err := price.CostParts(input, agents.MaxOutputTokens, parts[0], parts[1])
		if err != nil {
			return nil, apierr.New(503, apierr.CodeUnavailable, "external price invalid")
		}
		reserved = max(reserved, n)
	}
	ticket, err := s.Limits.Acquire(ctx, ls, input+agents.MaxOutputTokens, reserved)
	if err != nil {
		return nil, err
	}
	e := usage.TokenUsage{RequestID: auditID + "/" + uuid.NewString(), Attribution: usage.Attribution{Tenant: k.Tenant, Org: org, Tier: k.Tier, Project: k.Project, Component: k.Component, AISystem: k.AISystem, KeyID: k.ID, Model: route.Model, Provider: route.Provider}, Endpoint: "external/" + route.Provider, Route: "chat.completions", StartedAt: price.at, RateCardSeries: price.series, Gateway: s.Replica}
	if k.OwnerKind == "user" {
		e.User = k.Owner
	}
	return &externalReservation{server: s, ticket: ticket, price: price, event: e, reserved: reserved, input: input}, nil
}
func (r *externalReservation) Complete(ctx context.Context, body json.RawMessage, callErr error) error {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if callErr != nil {
		var remote *agents.CallError
		if errors.As(callErr, &remote) && (!remote.Dispatched || !remote.Uncertain) {
			if err := r.ticket.Settle(cleanup, 0, 0); err != nil {
				r.server.failed.Store(true)
				return apierr.New(503, apierr.CodeUnavailable, "external reservation settlement failed")
			}
			return nil
		}
	}
	c, parseErr := agents.ReadUsage(body)
	uncertain := callErr != nil || parseErr != nil || c.Input > r.input || c.Output > agents.MaxOutputTokens
	cost := r.reserved
	e := r.event
	e.StatusCode = 200
	if !uncertain {
		var err error
		cost, err = r.price.CostParts(c.Input, c.Output, c.Cached, c.Written)
		uncertain = err != nil
	}
	if uncertain {
		cost = r.reserved
		c = agents.TokenCounts{Input: r.input, Output: agents.MaxOutputTokens}
		e.Uncertain, e.Estimated, e.StatusCode = true, true, 503
	}

	e.InputTokens, e.OutputTokens, e.CachedInputTokens, e.CacheWriteInputTokens = c.Input, c.Output, c.Cached, c.Written
	e.FinishedAt = time.Now().UTC()
	card, err := r.price.book.At(r.price.series, r.price.at)
	if err != nil {
		r.server.failed.Store(true)
		return apierr.New(503, apierr.CodeUnavailable, "external quote unavailable")
	}
	e.RatedCost = &usage.Pricing{RateCard: card.Name, Currency: card.Spec.Currency, Amount: rating.Format(big.NewRat(cost, 1_000_000_000))}
	if err = r.server.Journal.Append(e); err != nil {
		r.server.failed.Store(true)
		return apierr.New(503, apierr.CodeUnavailable, "external usage journal failed")
	}
	if err = r.ticket.Settle(cleanup, c.Input+c.Output, cost); err != nil {
		r.server.failed.Store(true)
		return apierr.New(503, apierr.CodeUnavailable, "external usage settlement failed")
	}
	if uncertain {
		return apierr.New(503, apierr.CodeUnavailable, "external usage uncertain; budget held")
	}
	return nil
}
