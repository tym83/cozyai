package usage

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

const schemaPath = "../../docs/usage-events.schema.json"

func compileSchema(t *testing.T) *jsonschema.Schema {
	t.Helper()
	f, err := os.Open(schemaPath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	doc, err := jsonschema.UnmarshalJSON(f)
	if err != nil {
		t.Fatal(err)
	}
	c := jsonschema.NewCompiler()
	c.AssertFormat()
	if err := c.AddResource("usage-events.schema.json", doc); err != nil {
		t.Fatal(err)
	}
	s, err := c.Compile("usage-events.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// roundTrip marshals v as producers do and decodes it as consumers do.
func roundTrip(t *testing.T, v any) any {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	doc, err := jsonschema.UnmarshalJSON(strings.NewReader(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	return doc
}

var t0 = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

func tokens() TokenUsage {
	return TokenUsage{
		RequestID:   "req-1",
		Attribution: Attribution{Tenant: "tenant-aicust1", Org: "aicust1", KeyID: "k-1", Model: "qwen-0.5b", Revision: "a"},
		Endpoint:    "tenant-aiprov/qwen", Route: "chat.completions",
		InputTokens: 120, OutputTokens: 30, CachedInputTokens: 100,
		StatusCode: 200, StartedAt: t0, FinishedAt: t0.Add(2 * time.Second),
	}
}

func interval() IntervalUsage {
	return IntervalUsage{
		IntervalID: PodIntervalID("6f1c", 0), Sequence: 1, Product: ProductGPUPod,
		Attribution:     Attribution{Tenant: "tenant-aicust1"},
		WorkloadCluster: "computeplane-aicust1", Namespace: "default", ObjectKind: "GPUPod", ObjectName: "jupyter",
		GPUClass: "h100-sim", GPUCount: 1, CPUMillis: 4000, MemoryBytes: 16 << 30,
		CapacityClass: CapacityOnDemand, TemplateID: "jupyter", TemplateVersion: "1",
		Start: t0, CheckpointAt: t0.Add(time.Minute), Billable: true,
	}
}

func TestEventsMatchSchema(t *testing.T) {
	s := compileSchema(t)
	end := t0.Add(10 * time.Minute)
	closed := interval()
	closed.Sequence, closed.End, closed.EndSource, closed.CheckpointAt = 2, &end, EndContainerTerminated, end
	priced := tokens()
	priced.Pricing = &Pricing{RateCard: "default-2027-01", Currency: "USD", Amount: "0.000013"}
	valid := map[string]any{
		"tokens":          NewTokensEvent("//cozy-ai/gateway/gw-0", tokens()),
		"tokens priced":   NewTokensEvent("//cozy-ai/meter", priced),
		"interval open":   NewIntervalEvent("//cozy-ai/meter-agent/cp1", interval(), t0.Add(time.Minute)),
		"interval closed": NewIntervalEvent("//cozy-ai/meter-agent/cp1", closed, end),
	}
	for name, ev := range valid {
		t.Run(name, func(t *testing.T) {
			if err := s.Validate(roundTrip(t, ev)); err != nil {
				t.Fatal(err)
			}
		})
	}

	noTenant := tokens()
	noTenant.Tenant = ""
	badRoute := tokens()
	badRoute.Route = "images"
	endNoSource := interval()
	endNoSource.End = &end
	badMoney := tokens()
	badMoney.Pricing = &Pricing{RateCard: "x", Currency: "USD", Amount: "1e-5"}
	invalid := map[string]any{
		"missing tenant":     NewTokensEvent("s", noTenant),
		"unknown route":      NewTokensEvent("s", badRoute),
		"end without source": NewIntervalEvent("s", endNoSource, t0),
		"float money":        NewTokensEvent("s", badMoney),
		"interval as tokens": Event[IntervalUsage]{SpecVersion: SpecVersion, ID: "x", Source: "s", Type: TypeTokens, Time: t0, DataContentType: DataContentType, DataSchema: DataSchema, Data: interval()},
		"wrong spec version": Event[TokenUsage]{SpecVersion: "0.3", ID: "x", Source: "s", Type: TypeTokens, Time: t0, DataContentType: DataContentType, DataSchema: DataSchema, Data: tokens()},
		"empty event id":     Event[TokenUsage]{SpecVersion: SpecVersion, Source: "s", Type: TypeTokens, Time: t0, DataContentType: DataContentType, DataSchema: DataSchema, Data: tokens()},
	}
	for name, ev := range invalid {
		t.Run(name, func(t *testing.T) {
			if err := s.Validate(roundTrip(t, ev)); err == nil {
				t.Fatal("schema accepted an invalid event")
			}
		})
	}
}

// TestSchemaEnumsMatchGo keeps the product list of the schema, the Go
// constants and the SQL CHECK constraint in step.
func TestSchemaEnumsMatchGo(t *testing.T) {
	b, err := os.ReadFile(schemaPath)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Defs map[string]struct {
			Properties map[string]struct {
				Enum []string `json:"enum"`
			} `json:"properties"`
		} `json:"$defs"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	var want []string
	for _, p := range Products {
		want = append(want, string(p))
	}
	if got := doc.Defs["intervalUsage"].Properties["product"].Enum; !slices.Equal(got, want) {
		t.Fatalf("schema products %v, Go products %v", got, want)
	}
	sources := []string{string(EndContainerTerminated), string(EndPodDeleted), string(EndFinalizerTimeout), string(EndReconciledLater), string(EndNodeLost), string(EndReconciled), string(EndObjectDeleted)}
	if got := doc.Defs["intervalUsage"].Properties["endSource"].Enum; !slices.Equal(got, sources) {
		t.Fatalf("schema end sources %v, Go %v", got, sources)
	}
}

func TestValidate(t *testing.T) {
	end := t0.Add(-time.Second)
	cases := []struct {
		name string
		err  error
	}{
		{"tokens ok", tokens().Validate()},
		{"interval ok", interval().Validate()},
	}
	for _, c := range cases {
		if c.err != nil {
			t.Errorf("%s: %v", c.name, c.err)
		}
	}
	bad := []struct {
		name string
		mut  func() error
	}{
		{"cached above input", func() error { u := tokens(); u.CachedInputTokens = 500; return u.Validate() }},
		{"negative tokens", func() error { u := tokens(); u.OutputTokens = -1; return u.Validate() }},
		{"no request id", func() error { u := tokens(); u.RequestID = ""; return u.Validate() }},
		{"end before start", func() error { u := interval(); u.End, u.EndSource = &end, EndPodDeleted; return u.Validate() }},
		{"gpu without class", func() error { u := interval(); u.GPUClass = ""; return u.Validate() }},
		{"unknown product", func() error { u := interval(); u.Product = "tpu"; return u.Validate() }},
		{"source without end", func() error { u := interval(); u.EndSource = EndNodeLost; return u.Validate() }},
	}
	for _, c := range bad {
		if c.mut() == nil {
			t.Errorf("%s: expected an error", c.name)
		}
	}
}

func TestExternalQuoteValidation(t *testing.T) {
	u := TokenUsage{RequestID: "r", Attribution: Attribution{Tenant: "bank", Model: "m", Provider: "azure"}, Endpoint: "external/azure", RateCardSeries: "bank", RatedCost: &Pricing{RateCard: "v1", Currency: "USD", Amount: "0.1"}}
	if err := u.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, mutate := range []func(*TokenUsage){
		func(v *TokenUsage) { v.Provider = "unknown" },
		func(v *TokenUsage) { v.RatedCost = nil },
		func(v *TokenUsage) { v.RateCardSeries = "" },
		func(v *TokenUsage) { v.Endpoint = "internal/m" },
		func(v *TokenUsage) { v.Uncertain = true },
		func(v *TokenUsage) { v.InputTokens = 10; v.CachedInputTokens = 8; v.CacheWriteInputTokens = 3 },
	} {
		bad := u
		mutate(&bad)
		if bad.Validate() == nil {
			t.Fatalf("accepted %+v", bad)
		}
	}
}
