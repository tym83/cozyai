package meter

import (
	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/rating"
	"testing"
)

func TestPrepaidHysteresis(t *testing.T) {
	spec := api.UsagePolicySpec{Prepaid: true, Hysteresis: "5"}
	for _, tt := range []struct {
		balance       string
		current, want api.UsageState
	}{{"0", api.UsageOK, api.UsageSuspended}, {"4", api.UsageSuspended, api.UsageSuspended}, {"5", api.UsageSuspended, api.UsageOK}, {"-1", api.UsageOK, api.UsageSuspended}, {"1", api.UsageOK, api.UsageOK}} {
		t.Run(tt.balance+string(tt.current), func(t *testing.T) {
			got := Evaluate(spec, PolicyInput{Available: rating.MustDecimal(tt.balance), Current: tt.current})
			if got.State != tt.want {
				t.Fatalf("got %s want %s", got.State, tt.want)
			}
		})
	}
}
