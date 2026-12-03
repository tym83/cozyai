package meter

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/tym83/cozyai/internal/rating"
	"github.com/tym83/cozyai/internal/usage"
	"math/big"
	"net/http"
	"regexp"
	"sort"
	"time"
)

// AllocationRequest identifies an AEP capacity charge to redistribute, never
// a new charge. CapacityGPUSeconds includes idle capacity for this GPU class.
type AllocationRequest struct {
	Organization       string
	Tier               string
	Cluster            string
	GPUClass           string
	ResourceID         string
	Amount             string
	Currency           string
	RateCard           string
	CapacityGPUSeconds string
	From, To           time.Time
}

func (s *Service) Allocation(ctx context.Context, q AllocationRequest) ([]AEPRow, error) {
	money := regexp.MustCompile(`^[0-9]{1,15}(\.[0-9]{1,9})?$`)
	if q.Organization == "" || (q.Tier != "prod" && q.Tier != "nonprod") || q.Cluster == "" || q.ResourceID == "" || q.GPUClass == "" || q.RateCard == "" || !regexp.MustCompile(`^[A-Z]{3}$`).MatchString(q.Currency) || !money.MatchString(q.Amount) || !money.MatchString(q.CapacityGPUSeconds) || !q.To.After(q.From) || q.To.Sub(q.From) > 24*time.Hour {
		return nil, fmt.Errorf("invalid allocation parameters")
	}
	amount, _ := rating.ParseDecimal(q.Amount)
	capacity, _ := rating.ParseDecimal(q.CapacityGPUSeconds)
	if capacity.Sign() <= 0 {
		return nil, fmt.Errorf("positive capacity required")
	}
	tenant := "tenant-" + q.Organization + "-" + q.Tier
	rows, err := s.Store.ListIntervalsOverlapping(ctx, tenant, q.Cluster, q.From, q.To)
	if err != nil {
		return nil, err
	}
	type dimension struct {
		project, system, endpoint string
		idle                      bool
	}
	weights := map[dimension]*big.Rat{}
	used := new(big.Rat)
	for _, row := range rows {
		iv := row.IntervalUsage
		if iv.Tenant != tenant || iv.WorkloadCluster != q.Cluster || iv.GPUClass != q.GPUClass || iv.GPUCount <= 0 || iv.Product == usage.ProductVM || iv.Product == usage.ProductWarmNode || iv.Product == usage.ProductVolume {
			continue
		}
		start := iv.Start
		if start.Before(q.From) {
			start = q.From
		}
		end := iv.CheckpointAt
		if iv.End != nil {
			end = *iv.End
		}
		if end.After(q.To) {
			end = q.To
		}
		if !end.After(start) {
			continue
		}
		seconds := new(big.Rat).SetFrac(big.NewInt(end.Sub(start).Nanoseconds()), big.NewInt(1e9))
		seconds.Mul(seconds, new(big.Rat).SetInt64(int64(iv.GPUCount)))
		endpoint := ""
		if iv.Product == usage.ProductInferenceEndpoint && iv.ObjectKind == "InferenceEndpoint" {
			endpoint = iv.ObjectName
		}
		key := dimension{project: iv.Project, system: iv.AISystem, endpoint: endpoint}
		if weights[key] == nil {
			weights[key] = new(big.Rat)
		}
		weights[key].Add(weights[key], seconds)
		used.Add(used, seconds)
	}
	if used.Cmp(capacity) > 0 {
		return nil, fmt.Errorf("observed GPU-seconds exceed provisioned capacity")
	}
	idle := new(big.Rat).Sub(capacity, used)
	keys := []dimension{}
	for k := range weights {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		a, b := keys[i], keys[j]
		if a.project != b.project {
			return a.project < b.project
		}
		if a.system != b.system {
			return a.system < b.system
		}
		return a.endpoint < b.endpoint
	})
	if idle.Sign() > 0 || len(keys) == 0 {
		keys = append(keys, dimension{idle: true})
		weights[dimension{idle: true}] = idle
	}
	out := []AEPRow{}
	remaining := new(big.Rat).Set(amount)
	for i, k := range keys {
		cost := new(big.Rat).Mul(amount, new(big.Rat).Quo(weights[k], capacity))
		// Truncate each share to nano currency units; the final share receives the
		// exact remainder, so even tiny charges conserve the AEP source amount.
		scaled := new(big.Rat).Mul(cost, big.NewRat(1e9, 1))
		units := new(big.Int).Quo(scaled.Num(), scaled.Denom())
		cost.SetFrac(units, big.NewInt(1e9))
		if i == len(keys)-1 {
			cost.Set(remaining)
		}
		remaining.Sub(remaining, cost)
		out = append(out, AEPRow{Organization: q.Organization, Tier: q.Tier, Project: k.project, Service: k.endpoint, ResourceID: q.ResourceID, ResourceName: q.GPUClass, Category: "GPU", Currency: q.Currency, RateCard: q.RateCard, Unallocated: k == (dimension{idle: true}), Tags: map[string]string{"ai.aenix.io/allocation": "true", "ai.aenix.io/aisystem": k.system, "ai.aenix.io/endpoint": k.endpoint, "ai.aenix.io/gpu-seconds": weights[k].FloatString(9)}, Cost: json.Number(cost.FloatString(9))})
	}
	return out, nil
}
func (h *HTTP) allocation(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	from, e := time.Parse(time.RFC3339Nano, q.Get("from"))
	if e != nil {
		failure(w, 400, "invalid_request", e)
		return
	}
	to, e := time.Parse(time.RFC3339Nano, q.Get("to"))
	if e != nil {
		failure(w, 400, "invalid_request", e)
		return
	}
	out, e := h.Service.Allocation(r.Context(), AllocationRequest{Organization: q.Get("organization"), Tier: q.Get("tier"), Cluster: q.Get("cluster"), GPUClass: q.Get("gpuClass"), ResourceID: q.Get("resourceId"), Amount: q.Get("amount"), Currency: q.Get("currency"), RateCard: q.Get("rateCard"), CapacityGPUSeconds: q.Get("capacityGPUSeconds"), From: from, To: to})
	if e != nil {
		failure(w, 400, "allocation_failed", e)
		return
	}
	reply(w, 200, out)
}
