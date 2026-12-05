package store

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/tym83/cozyai/internal/usage"
)

func TestOrganizationUsagePostgresIsolation(t *testing.T) {
	keys := migrated(t)
	events := NewPGUsageEvents(keys.pool)
	now := time.Now().UTC()
	from := now.Add(-time.Hour)
	to := now.Add(time.Hour)
	rows := []usage.TokenUsage{
		{RequestID: uuid.NewString(), Attribution: usage.Attribution{Tenant: "tenant-acme-prod", Model: "m"}, InputTokens: 3, OutputTokens: 2, StartedAt: now, FinishedAt: now},
		{RequestID: uuid.NewString(), Attribution: usage.Attribution{Tenant: "tenant-other-prod", Model: "m"}, InputTokens: 1000, StartedAt: now, FinishedAt: now},
		{RequestID: uuid.NewString(), Attribution: usage.Attribution{Tenant: "tenant-acme-nonprod", Model: "m"}, InputTokens: 2000, StartedAt: now, FinishedAt: now},
		{RequestID: uuid.NewString(), Attribution: usage.Attribution{Tenant: "tenant-acme-prod", Model: "m"}, InputTokens: 4000, StartedAt: from.Add(-time.Hour), FinishedAt: from.Add(-time.Hour)},
	}
	if _, err := events.InsertBatch(t.Context(), rows); err != nil {
		t.Fatal(err)
	}
	sums, err := events.SumByTenant(t.Context(), "tenant-acme-prod", from, to)
	if err != nil || len(sums) != 1 || sums[0].InputTokens != 3 || sums[0].OutputTokens != 2 {
		t.Fatalf("%+v %v", sums, err)
	}
}
