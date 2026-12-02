// Package mrm implements model-risk decisions without granting approvals.
package mrm

import (
	"fmt"
	api "github.com/tym83/cozyai/api/v1alpha1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"strings"
	"time"
)

const ValidationReady = "IndependentValidationReady"

// ValidationCondition is fail-closed for unclassified models. AEP must also
// compare the requested digest and generation before every promotion apply.
func ValidationCondition(s *api.AISystem, now time.Time) metav1.Condition {
	c := metav1.Condition{Type: ValidationReady, Status: metav1.ConditionFalse, ObservedGeneration: s.Generation, LastTransitionTime: metav1.NewTime(now), Reason: "ValidationRequired", Message: "model risk classification is required"}
	r := s.Spec.ModelRisk
	if r == nil {
		return c
	}
	if r.Tier < 1 || r.Tier > 3 {
		c.Message = "invalid model tier"
		return c
	}
	if r.Tier == 3 {
		c.Status = metav1.ConditionTrue
		c.Reason = "TierThree"
		c.Message = "tier 3 does not require independent validation for promotion"
		return c
	}
	if strings.TrimSpace(r.Developer) == "" || strings.TrimSpace(r.Validator) == "" || strings.EqualFold(strings.TrimSpace(r.Developer), strings.TrimSpace(r.Validator)) {
		c.Message = "independent developer and validator identities are required"
		return c
	}
	if r.ValidationStatus != "Approved" || !strings.HasPrefix(r.ReportReference, "https://") || len(r.Digest) != 71 || !now.Before(r.ValidUntil.Time) {
		c.Message = "approved, unexpired validation with report and digest is required"
		return c
	}
	c.Status = metav1.ConditionTrue
	c.Reason = "Validated"
	c.Message = "independent validation approved for " + r.Digest
	return c
}

// CheckPromotion is the consumer contract for the AEP automatic check. Never
// accept a cached true condition after spec changes or validation expiry.
func CheckPromotion(s *api.AISystem, digest string, now time.Time) error {
	c := meta.FindStatusCondition(s.Status.Conditions, ValidationReady)
	if c == nil || c.Status != metav1.ConditionTrue || c.ObservedGeneration != s.Generation || ValidationCondition(s, now).Status != metav1.ConditionTrue {
		return fmt.Errorf("independent validation is missing, stale or invalid")
	}
	if s.Spec.ModelRisk.Digest != digest {
		return fmt.Errorf("validation digest does not match promotion")
	}
	return nil
}
