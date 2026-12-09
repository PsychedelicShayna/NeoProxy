package helps

import (
	"math"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

// A request is billed at the tariff of the model that actually served it:
// when the upstream silently reroutes glm-5.2 to glm-5.3, the record is
// priced as glm-5.3 and says so. A served model with no known price leaves
// the cost unknown instead of borrowing the requested model's price, and an
// upstream that names no model is priced as the requested one.
func TestUsageCostIsPricedByTheServedModel(t *testing.T) {
	const client = "usage-cost-test"
	priced := func(id string, cost registry.NeoPiCost) *registry.ModelInfo {
		row := &registry.NeoPiModel{ID: id}
		row.SetTokenCost(cost)
		return &registry.ModelInfo{ID: id, NeoPi: row}
	}
	registry.GetGlobalRegistry().RegisterClient(client, "usage-cost-provider", []*registry.ModelInfo{
		priced("glm-5.2", registry.NeoPiCost{Input: 1, Output: 2, CacheRead: 0.5, CacheWrite: 1.5}),
		priced("glm-5.3", registry.NeoPiCost{Input: 10, Output: 20, CacheRead: 5, CacheWrite: 15}),
	})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(client) })

	// 1M uncached + 1M cache read + 1M cache write input, 1M output.
	detail := usage.Detail{TokenBreakdown: usage.TokenBreakdown{
		SchemaVersion: usage.TokenAccountingSchemaVersion,
		Quality:       usage.TokenAccountingQualityComplete,
		TotalTokens:   4_000_000,
		Input:         usage.TokenInputBreakdown{TotalTokens: 3_000_000, UncachedTokens: 1_000_000, CacheReadTokens: 1_000_000, CacheWriteTokens: 1_000_000},
		Output:        usage.TokenOutputBreakdown{TotalTokens: 1_000_000, NonReasoningTokens: 1_000_000},
	}}
	if !detail.TokenBreakdown.Valid() {
		t.Fatal("fixture breakdown is invalid")
	}
	for _, tc := range []struct {
		served, wantModel string
		wantCost          float64
	}{
		{"glm-5.3", "glm-5.3", 10 + 20 + 5 + 15},
		{"", "glm-5.2", 1 + 2 + 0.5 + 1.5},
		{"glm-unknown", "", 0},
	} {
		reporter := &UsageReporter{provider: "usage-cost-provider", model: "glm-5.2"}
		reporter.SetResponseModel(tc.served)
		record := reporter.buildRecord(detail, false)
		if record.CostModel != tc.wantModel || math.Abs(record.CostUSD-tc.wantCost) > 1e-9 {
			t.Errorf("served %q: cost %v priced as %q, want %v as %q", tc.served, record.CostUSD, record.CostModel, tc.wantCost, tc.wantModel)
		}
	}
}

// The long-context rates apply once the whole prompt (uncached plus cached
// input) passes the threshold; cache reads here are unpriced.
func TestUsageTariffSwitchesToLongContextRates(t *testing.T) {
	tariff := registry.UsageTariff{Base: registry.NeoPiCost{Input: 1, Output: 1},
		LongContext: &registry.LongContextTariff{InputThreshold: 100, Rates: registry.NeoPiCost{Input: 2, Output: 2}}}
	if got := tariff.Cost(60, 40, 0, 10); math.Abs(got-70.0/1e6) > 1e-12 {
		t.Errorf("at the threshold: %v, want base rates (70e-6)", got)
	}
	if got := tariff.Cost(61, 40, 0, 10); math.Abs(got-142.0/1e6) > 1e-12 {
		t.Errorf("past the threshold: %v, want long-context rates (142e-6)", got)
	}
}

// A served model no registered row knows (a new model the catalog has not
// caught up with) is priced from the live models.dev reference.
func TestUsageCostFallsBackToTheLiveReference(t *testing.T) {
	payload := []byte(`{"groq":{"models":{"live-only-model":{"tool_call":true,"limit":{"context":131072,"output":8192},"cost":{"input":3,"output":4}}}}}`)
	if !registry.SetLiveModelsDevReferences(payload) {
		t.Fatal("fixture payload did not parse")
	}
	detail := usage.Detail{TokenBreakdown: usage.TokenBreakdown{
		SchemaVersion: usage.TokenAccountingSchemaVersion,
		Quality:       usage.TokenAccountingQualityComplete,
		TotalTokens:   2_000_000,
		Input:         usage.TokenInputBreakdown{TotalTokens: 1_000_000, UncachedTokens: 1_000_000},
		Output:        usage.TokenOutputBreakdown{TotalTokens: 1_000_000, NonReasoningTokens: 1_000_000},
	}}
	reporter := &UsageReporter{provider: "usage-cost-live", model: "requested-model"}
	reporter.SetResponseModel("live-only-model")
	record := reporter.buildRecord(detail, false)
	if record.CostModel != "live-only-model" || math.Abs(record.CostUSD-7) > 1e-9 {
		t.Fatalf("cost %v priced as %q, want 7 as live-only-model", record.CostUSD, record.CostModel)
	}
}
