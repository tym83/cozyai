package mrm

import (
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/tym83/cozyai/api/v1alpha1"
)

func TestPromotionGate(t *testing.T) {
	now := time.Now().UTC()
	digest := "sha256:" + strings.Repeat("a", 64)
	base := api.AISystem{ObjectMeta: metav1.ObjectMeta{Generation: 3}, Spec: api.AISystemSpec{ModelRisk: &api.ModelRisk{Tier: 1, Developer: "dev", Validator: "risk", ValidationStatus: "Approved", ReportReference: "https://evidence/report", Digest: digest, ValidUntil: &metav1.Time{Time: now.Add(time.Hour)}}}}
	for _, tc := range []struct {
		name    string
		edit    func(*api.AISystem)
		allowed bool
	}{
		{"tier1", func(_ *api.AISystem) {}, true},
		{"tier2", func(s *api.AISystem) { s.Spec.ModelRisk.Tier = 2 }, true},
		{"tier3", func(s *api.AISystem) { s.Spec.ModelRisk.Tier = 3; s.Spec.ModelRisk.ValidationStatus = "Pending" }, true},
		{"tier3 without validation", func(s *api.AISystem) {
			s.Spec.ModelRisk.Tier = 3
			s.Spec.ModelRisk.Validator = ""
			s.Spec.ModelRisk.ReportReference = ""
			s.Spec.ModelRisk.ValidationStatus = ""
			s.Spec.ModelRisk.ValidUntil = nil
		}, true},
		{"no expiry", func(s *api.AISystem) { s.Spec.ModelRisk.ValidUntil = nil }, false},
		{"unclassified", func(s *api.AISystem) { s.Spec.ModelRisk = nil }, false},
		{"self", func(s *api.AISystem) { s.Spec.ModelRisk.Validator = "dev" }, false},
		{"case whitespace", func(s *api.AISystem) { s.Spec.ModelRisk.Validator = " DEV " }, false},
		{"pending", func(s *api.AISystem) { s.Spec.ModelRisk.ValidationStatus = "Pending" }, false},
		{"rejected", func(s *api.AISystem) { s.Spec.ModelRisk.ValidationStatus = "Rejected" }, false},
		{"expired", func(s *api.AISystem) { s.Spec.ModelRisk.ValidUntil = &metav1.Time{Time: now} }, false},
		{"report", func(s *api.AISystem) { s.Spec.ModelRisk.ReportReference = "" }, false},
		{"digest", func(s *api.AISystem) { s.Spec.ModelRisk.Digest = "sha256:" + strings.Repeat("b", 64) }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := base.DeepCopy()
			tc.edit(s)
			s.Status.Conditions = []metav1.Condition{ValidationCondition(s, now)}
			if got := CheckPromotion(s, digest, now) == nil; got != tc.allowed {
				t.Fatalf("allowed=%v", got)
			}
		})
	}
	base.Status.Conditions = []metav1.Condition{ValidationCondition(&base, now)}
	base.Generation++
	if CheckPromotion(&base, digest, now) == nil {
		t.Fatal("stale condition allowed")
	}
	base.Generation--
	if CheckPromotion(&base, digest, now.Add(time.Hour)) == nil {
		t.Fatal("expired condition allowed")
	}
}
