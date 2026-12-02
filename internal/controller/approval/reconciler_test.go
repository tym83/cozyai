package approval

import (
	api "github.com/tym83/cozyai/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"testing"
	"time"
)

func TestMatches(t *testing.T) {
	now := time.Now()
	ref := api.ModelReference{Name: "model"}
	for _, tc := range []struct {
		name    string
		digest  string
		trust   bool
		expires time.Time
		want    bool
	}{
		{"valid", "sha256:abc", false, now.Add(time.Hour), true},
		{"different digest", "sha256:def", false, now.Add(time.Hour), false},
		{"code requires explicit approval", "sha256:abc", true, now.Add(time.Hour), false},
		{"expired", "sha256:abc", false, now, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &api.ModelApproval{Spec: api.ModelApprovalSpec{Model: ref, Digest: "sha256:abc", ExpiresAt: &metav1.Time{Time: tc.expires}}}
			if got := Matches(a, ref, tc.digest, tc.trust, now); got != tc.want {
				t.Fatalf("got %v want %v", got, tc.want)
			}
		})
	}
}
