package audit

import (
	"context"
	"testing"

	"github.com/minio/minio-go/v7"
)

type lock struct {
	mode minio.RetentionMode
	n    uint
	unit minio.ValidityUnit
}

func (l lock) GetObjectLockConfig(context.Context, string) (string, *minio.RetentionMode, *uint, *minio.ValidityUnit, error) {
	return "Enabled", &l.mode, &l.n, &l.unit, nil
}

func TestAuditRetention(t *testing.T) {
	for _, tc := range []struct {
		l  lock
		ok bool
	}{{lock{minio.Compliance, 5, minio.Years}, true}, {lock{minio.Compliance, 4, minio.Years}, false}, {lock{minio.Governance, 10, minio.Years}, false}, {lock{minio.Compliance, 1830, minio.Days}, true}, {lock{minio.Compliance, 1825, minio.Days}, false}} {
		if got := CheckRetention(t.Context(), tc.l, "audit", 5) == nil; got != tc.ok {
			t.Fatal(tc)
		}
	}
}

func TestRetentionYearsCannotOverflowDays(t *testing.T) {
	if CheckRetention(t.Context(), lock{minio.Compliance, ^uint(0), minio.Days}, "audit", ^uint(0)) == nil {
		t.Fatal("overflow allowed an insufficient retention period")
	}
}
