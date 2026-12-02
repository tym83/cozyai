package enterprise

import (
	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/store/pgtest"
	"github.com/tym83/cozyai/internal/usage"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"testing"
	"time"
)

func TestPostgresObservedShadowAI(t *testing.T) {
	pool := pgtest.Pool(t)
	_, err := pool.Exec(t.Context(), `INSERT INTO api_keys(id,prefix,hmac,hmac_key_id,owner_kind,owner,tenant,aisystem) VALUES ('00000000-0000-0000-0000-000000000001','one','a','v1','service','caller','tenant-bank-prod',''),('00000000-0000-0000-0000-000000000002','two','b','v1','service','caller','tenant-other-prod','')`)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	pgtest.InsertTokens(t, pool)(usage.TokenUsage{RequestID: "observed-model", Attribution: usage.Attribution{Tenant: "tenant-bank-prod", Model: "provider-model", KeyID: "unregistered"}, Endpoint: "provider/shared", Route: "chat.completions", StatusCode: 200, StartedAt: now, FinishedAt: now})
	inv := Inventory{Systems: []api.AISystem{{ObjectMeta: metav1.ObjectMeta{Name: "registered"}}}}
	if err = ObserveUsage(t.Context(), pool, "tenant-bank-prod", time.Now().Add(-time.Hour), &inv); err != nil {
		t.Fatal(err)
	}
	if len(inv.Shadow.Keys) != 2 || inv.Shadow.Keys[0] != "00000000-0000-0000-0000-000000000001" {
		t.Fatalf("%+v", inv.Shadow)
	}
	if len(inv.Shadow.Models) != 1 || inv.Shadow.Models[0] != "provider-model" {
		t.Fatalf("observed model missing: %+v", inv.Shadow)
	}
}
