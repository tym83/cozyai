package agents

import (
	"context"
	"encoding/json"
	"errors"

	ai "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/store"
)

// Accounting reserves shared capacity before any external dispatch.
type Accounting interface {
	Reserve(context.Context, store.APIKey, ai.AgentModelRoute, []Message, string) (Reservation, error)
}
type Reservation interface {
	Complete(context.Context, json.RawMessage, error) error
}

// CallError distinguishes a known rejection from an ambiguous remote execution.
type CallError struct {
	Cause      error
	Dispatched bool
	Uncertain  bool
	Status     int
}

func (e *CallError) Error() string { return e.Cause.Error() }
func (e *CallError) Unwrap() error { return e.Cause }

const MaxOutputTokens int64 = 2048

type TokenCounts struct{ Input, Output, Cached, Written int64 }

// ReadUsage accepts only explicit nonnegative integer usage. Missing fields are
// not zero usage. Both cache categories are subsets of normalized input.
func ReadUsage(body json.RawMessage) (TokenCounts, error) {
	var out struct {
		Usage *struct {
			Input   *int64 `json:"prompt_tokens"`
			Output  *int64 `json:"completion_tokens"`
			Details struct {
				Cached  int64 `json:"cached_tokens"`
				Written int64 `json:"cache_write_tokens"`
			} `json:"prompt_tokens_details"`
		} `json:"usage"`
	}
	if json.Unmarshal(body, &out) != nil || out.Usage == nil || out.Usage.Input == nil || out.Usage.Output == nil {
		return TokenCounts{}, errors.New("missing provider token usage")
	}
	u := out.Usage
	c := TokenCounts{*u.Input, *u.Output, u.Details.Cached, u.Details.Written}
	if c.Input < 0 || c.Output < 0 || c.Cached < 0 || c.Written < 0 || c.Cached > c.Input || c.Written > c.Input-c.Cached || c.Input > 1<<40 || c.Output > 1<<40 {
		return TokenCounts{}, errors.New("invalid provider token usage")
	}
	return c, nil
}
