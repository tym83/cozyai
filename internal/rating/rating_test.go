package rating

import (
	"errors"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/usage"
)

var t0 = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

func ptr[T any](v T) *T { return &v }

func card(name string, from time.Time, gpuPerSec string) v1alpha1.RateCard {
	return v1alpha1.RateCard{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1alpha1.RateCardSpec{
		EffectiveFrom: metav1.NewTime(from), Currency: "EUR",
		GPU: map[string]v1alpha1.GPUPrice{"h100": {OnDemandPerSecond: v1alpha1.Price(gpuPerSec),
			InterruptiblePerSecond: ptr(v1alpha1.Price("0.0003")), WarmNodePerSecond: ptr(v1alpha1.Price("0.0001"))}},
		CPU:     &v1alpha1.ComputePrice{VCPUPerSecond: "0.00001", MemoryGiBSecond: "0.000002"},
		Storage: map[string]v1alpha1.StoragePrice{"replicated": {PerGiBHour: "0.036"}},
		Sandbox: &v1alpha1.SandboxPrice{ActivePerSecond: "0.00002", WarmPerSecond: "0.000005"},
		Tokens: map[string]v1alpha1.TokenPrice{"llama": {InputPerMillion: "0.10", OutputPerMillion: "0.40",
			CachedInputPerMillion: ptr(v1alpha1.Price("0.05"))}},
		BatchDiscountPercent: 50,
	}}
}

func TestRound(t *testing.T) {
	for in, want := range map[string]string{
		"0.0000000005":  "0.000000001",
		"0.0000000004":  "0.000000000",
		"-0.0000000005": "-0.000000001",
		"12.5":          "12.500000000",
		"2/3":           "",
	} {
		r, err := ParseDecimal(in)
		if want == "" {
			if err == nil {
				t.Errorf("%s: want error", in)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if got := Format(r); got != want {
			t.Errorf("Format(%s) = %s, want %s", in, got, want)
		}
	}
}

func TestCostAcrossRateCardChange(t *testing.T) {
	book, err := NewBook([]v1alpha1.RateCard{card("v1", t0, "0.0006"), card("v2", t0.Add(time.Hour), "0.0012")})
	if err != nil {
		t.Fatal(err)
	}
	res := Resources{Product: usage.ProductGPUPod, GPUClass: "h100", GPUCount: 2, CapacityClass: usage.CapacityOnDemand}
	cases := []struct {
		name     string
		from, to time.Time
		want     string
		card     string
		unpriced time.Duration
	}{
		{"inside v1", t0.Add(10 * time.Minute), t0.Add(20 * time.Minute), "0.720000000", "v1", 0},
		// 30 min at 0.0012/s (2 GPUs) + 30 min at 0.0024/s.
		{"spans change", t0.Add(30 * time.Minute), t0.Add(90 * time.Minute), "6.480000000", "v2", 0},
		{"before first card", t0.Add(-time.Minute), t0.Add(time.Minute), "0.072000000", "v1", time.Minute},
		{"milliseconds", t0, t0.Add(1500 * time.Millisecond), "0.001800000", "v1", 0},
		{"empty", t0, t0, "0.000000000", "v1", 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := book.Cost("", res, c.from, c.to)
			if err != nil {
				t.Fatal(err)
			}
			if Format(got.Amount) != c.want || got.Card.Name != c.card || got.Unpriced != c.unpriced {
				t.Fatalf("got %s %s %v, want %s %s %v", Format(got.Amount), got.Card.Name, got.Unpriced, c.want, c.card, c.unpriced)
			}
		})
	}
	// Splitting an interval at any point gives the same total.
	whole, _ := book.Cost("", res, t0.Add(59*time.Minute), t0.Add(61*time.Minute))
	a, _ := book.Cost("", res, t0.Add(59*time.Minute), t0.Add(60*time.Minute+123*time.Millisecond))
	b, _ := book.Cost("", res, t0.Add(60*time.Minute+123*time.Millisecond), t0.Add(61*time.Minute))
	if whole.Amount.Cmp(Sum(a.Amount, b.Amount)) != 0 {
		t.Fatalf("split cost differs: %s vs %s", Format(whole.Amount), Format(Sum(a.Amount, b.Amount)))
	}
}

func TestPerSecondProducts(t *testing.T) {
	spec := card("v1", t0, "0.0006").Spec
	cases := []struct {
		res  Resources
		want string
		err  error
	}{
		{Resources{Product: usage.ProductGPUPod, GPUClass: "h100", GPUCount: 1, CapacityClass: usage.CapacityInterruptible}, "0.000300000", nil},
		{Resources{Product: usage.ProductServerlessWorker, GPUClass: "h100", GPUCount: 1, CapacityClass: usage.CapacityReserve}, "0.000100000", nil},
		{Resources{Product: usage.ProductWarmNode, GPUClass: "h100", GPUCount: 4, CapacityClass: usage.CapacityReserve}, "0.000400000", nil},
		{Resources{Product: usage.ProductInferenceEndpoint, CPUMillis: 2000, MemoryBytes: 4 << 30, CapacityClass: usage.CapacityOnDemand}, "0.000028000", nil},
		{Resources{Product: usage.ProductVolume, ResourceClass: "replicated", StorageBytes: 100 << 30}, "0.001000000", nil},
		{Resources{Product: usage.ProductSandbox}, "0.000020000", nil},
		{Resources{Product: usage.ProductSandboxWarm}, "0.000005000", nil},
		{Resources{Product: usage.ProductGPUPod, GPUClass: "b200", GPUCount: 1}, "", ErrNoPrice},
		{Resources{Product: usage.ProductVolume, ResourceClass: "local"}, "", ErrNoPrice},
	}
	for _, c := range cases {
		got, err := PerSecond(spec, c.res)
		if c.err != nil {
			if !errors.Is(err, c.err) {
				t.Errorf("%+v: want %v, got %v", c.res, c.err, err)
			}
			continue
		}
		if err != nil || Format(got) != c.want {
			t.Errorf("%+v: got %v %v, want %s", c.res, got, err, c.want)
		}
	}
}

func TestTokenCost(t *testing.T) {
	book, _ := NewBook([]v1alpha1.RateCard{card("v1", t0, "0.0006")})
	u := usage.TokenUsage{Attribution: usage.Attribution{Model: "llama"}, InputTokens: 1_000_000, CachedInputTokens: 400_000, OutputTokens: 500_000, StartedAt: t0.Add(time.Second)}
	c, err := book.TokenCost("", u)
	if err != nil || Format(c.Amount) != "0.280000000" {
		t.Fatalf("got %v %v", c.Amount, err)
	}
	u.Batch = true
	c, _ = book.TokenCost("", u)
	if Format(c.Amount) != "0.140000000" {
		t.Fatalf("batch: got %s", Format(c.Amount))
	}
	u.StartedAt = t0.Add(-time.Second)
	if _, err := book.TokenCost("", u); !errors.Is(err, ErrNoRateCard) {
		t.Fatalf("want ErrNoRateCard, got %v", err)
	}
}

func TestNewBookRejectsDuplicateEffectiveFrom(t *testing.T) {
	if _, err := NewBook([]v1alpha1.RateCard{card("a", t0, "1"), card("b", t0, "2")}); err == nil {
		t.Fatal("want error")
	}
}
