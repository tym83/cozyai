//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"
)

// The stand's billing role trusts the provider ServiceAccount group through
// TokenReview. No tenant role is elevated and no synthetic JWT is accepted.
func billingToken(t *testing.T) string {
	return realIdentity(t, "tenant-aiprov", "tenant-admin").BearerToken
}

func billingCall(t *testing.T, token, method, path string, body any) []byte {
	t.Helper()
	ctx, c := context.WithTimeout(context.Background(), 30*time.Second)
	defer c()
	code, raw, err := tenantRequest(ctx, "tenant-aiprov", token, method, path, body)
	if err != nil || code != 200 {
		t.Fatalf("billing %s HTTP %d", path, code)
	}
	return raw
}

func topUp(t *testing.T, token, tenant, amount string) {
	t.Helper()
	billingCall(t, token, "POST", "/v1/billing/balance-updates", map[string]any{"idempotencyKey": fmt.Sprintf("e2e-%d", time.Now().UnixNano()), "tenant": tenant, "kind": "topup", "amount": amount, "currency": "USD", "source": "e2e-acceptance"})
}

func billingBalance(t *testing.T, token, tenant string) string {
	t.Helper()
	ctx, c := context.WithTimeout(context.Background(), 30*time.Second)
	code, raw, err := tenantRequest(ctx, "tenant-aiprov", token, "GET", "/v1/billing/balances/"+tenant, nil)
	c()
	if err != nil {
		t.Fatal("balance lookup transport failed")
	}
	if code == 404 {
		var failure struct {
			Error struct{ Code, Message string }
		}
		if json.Unmarshal(raw, &failure) != nil || failure.Error.Code != "request_failed" || failure.Error.Message != "not found" {
			t.Fatal("balance endpoint unavailable")
		}
		// Materialize the initial zero balance through the real public ledger API.
		raw = billingCall(t, token, "POST", "/v1/billing/balance-updates", map[string]any{"idempotencyKey": "e2e-initial-zero/" + tenant, "tenant": tenant, "kind": "adjustment", "amount": "0", "currency": "USD", "source": "e2e-acceptance"})
	} else if code != 200 {
		t.Fatalf("balance lookup HTTP %d", code)
	}
	var balance struct{ Balance string }
	if json.Unmarshal(raw, &balance) != nil {
		t.Fatal("invalid balance response")
	}
	if balance.Balance == "" {
		t.Fatal("balance amount missing")
	}
	return balance.Balance
}
