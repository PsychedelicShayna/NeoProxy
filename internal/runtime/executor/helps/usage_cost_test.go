package helps

import (
	"math"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

// completeDetail is a complete breakdown of uncached, cache-read and
// cache-write input and output tokens.
func completeDetail(uncached, cacheRead, cacheWrite, output int64) usage.Detail {
	input := uncached + cacheRead + cacheWrite
	return usage.Detail{TokenBreakdown: usage.TokenBreakdown{
		SchemaVersion: usage.TokenAccountingSchemaVersion,
		Quality:       usage.TokenAccountingQualityComplete,
		TotalTokens:   input + output,
		Input:         usage.TokenInputBreakdown{TotalTokens: input, UncachedTokens: uncached, CacheReadTokens: cacheRead, CacheWriteTokens: cacheWrite},
		Output:        usage.TokenOutputBreakdown{TotalTokens: output, NonReasoningTokens: output},
	}}
}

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
	if got := tariff.Cost(registry.UsageTokens{Uncached: 60, CacheRead: 40, Output: 10}, time.Now()); math.Abs(got-70.0/1e6) > 1e-12 {
		t.Errorf("at the threshold: %v, want base rates (70e-6)", got)
	}
	if got := tariff.Cost(registry.UsageTokens{Uncached: 61, CacheRead: 40, Output: 10}, time.Now()); math.Abs(got-142.0/1e6) > 1e-12 {
		t.Errorf("past the threshold: %v, want long-context rates (142e-6)", got)
	}
}

// A dated card in force at the request time replaces the base rates and
// long-context tier; a request before it pays the base rates.
func TestUsageTariffUsesTheCardInForce(t *testing.T) {
	from := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	tariff := registry.UsageTariff{Base: registry.NeoPiCost{Input: 1, Output: 1},
		Schedule: &registry.TariffSchedule{OffPeakMultiplier: 1, Cards: []registry.DatedTariff{{EffectiveFrom: from.UnixMilli(), Rates: registry.NeoPiCost{Input: 3, Output: 3}}}}}
	tokens := registry.UsageTokens{Uncached: 1_000_000, Output: 1_000_000}
	if got := tariff.Cost(tokens, from.Add(-time.Second)); got != 2 {
		t.Errorf("before the card: %v, want 2", got)
	}
	if got := tariff.Cost(tokens, from); got != 6 {
		t.Errorf("from the card: %v, want 6", got)
	}
}

// Reported one-hour cache writes bill at twice the input rate; five-minute
// and unattributed writes at the cache-write rate (NeoPi's cacheWriteCost).
func TestUsageCostSplitsCacheWritesByTTL(t *testing.T) {
	const client = "usage-cost-ttl"
	row := &registry.NeoPiModel{ID: "claude-ttl"}
	row.SetTokenCost(registry.NeoPiCost{Input: 3, Output: 15, CacheRead: 0.3, CacheWrite: 3.75})
	registry.GetGlobalRegistry().RegisterClient(client, "claude", []*registry.ModelInfo{{ID: "claude-ttl", NeoPi: row}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(client) })
	detail := completeDetail(0, 0, 3_000_000, 0)
	detail.CacheCreationTTL, detail.CacheCreation5mTokens, detail.CacheCreation1hTokens = true, 1_000_000, 1_000_000
	record := (&UsageReporter{provider: "claude", authID: client, model: "claude-ttl"}).buildRecord(detail, false)
	if want := 3.75 + 6 + 3.75; math.Abs(record.CostUSD-want) > 1e-9 {
		t.Fatalf("cost %v, want %v", record.CostUSD, want)
	}
}

// The selected account's row prices a request whose upstream reports that
// row's own wire model: a long-context sibling sends its base model's id,
// and a forced-prefix route reports the canonical id.
func TestUsageCostKeepsTheSelectedRowForItsWireModel(t *testing.T) {
	const client = "usage-cost-selected"
	row := func(id, wire string, input float64) *registry.ModelInfo {
		neoPi := &registry.NeoPiModel{ID: id, RequestModelID: wire}
		neoPi.SetTokenCost(registry.NeoPiCost{Input: input, Output: input})
		return &registry.ModelInfo{ID: id, NeoPi: neoPi}
	}
	prefixed := row("tenant/gpt-x", "", 4)
	prefixed.MetadataModelID = "gpt-x"
	registry.GetGlobalRegistry().RegisterClient(client, "usage-cost-selected-provider", []*registry.ModelInfo{
		row("sonnet-x", "", 1), row("sonnet-x-1m", "sonnet-x", 2), prefixed})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(client) })
	detail := completeDetail(1_000_000, 0, 0, 0)
	for _, tc := range []struct {
		requested, served, wantModel string
		wantCost                     float64
	}{
		{"sonnet-x-1m", "sonnet-x", "sonnet-x-1m", 2},
		{"sonnet-x", "sonnet-x-1m", "sonnet-x-1m", 2},
		{"gpt-x", "gpt-x", "gpt-x", 4},
	} {
		reporter := &UsageReporter{provider: "usage-cost-selected-provider", authID: client, model: tc.requested}
		reporter.SetResponseModel(tc.served)
		if record := reporter.buildRecord(detail, false); record.CostModel != tc.wantModel || math.Abs(record.CostUSD-tc.wantCost) > 1e-9 {
			t.Errorf("%s served as %s: cost %v priced as %q, want %v as %q", tc.requested, tc.served, record.CostUSD, record.CostModel, tc.wantCost, tc.wantModel)
		}
	}
}

// A served model no registered row knows (a new model the catalog has not
// caught up with) is priced from its serving provider's live models.dev
// reference, never another provider's; a native Claude account serves
// Anthropic's models.
func TestUsageCostFallsBackToTheLiveReference(t *testing.T) {
	payload := []byte(`{"groq":{"models":{"live-only-model":{"tool_call":true,"limit":{"context":131072,"output":8192},"cost":{"input":3,"output":4}}}},` +
		`"anthropic":{"models":{"claude-live-only":{"tool_call":true,"limit":{"context":200000,"output":8192},"cost":{"input":5,"output":25}}}}}`)
	if !registry.SetLiveModelsDevReferences(payload) {
		t.Fatal("fixture payload did not parse")
	}
	detail := completeDetail(1_000_000, 0, 0, 1_000_000)
	for _, tc := range []struct {
		provider, served, wantModel string
		wantCost                    float64
	}{{"groq", "live-only-model", "live-only-model", 7}, {"cerebras", "live-only-model", "", 0}, {"claude", "claude-live-only", "claude-live-only", 30}} {
		reporter := &UsageReporter{provider: tc.provider, model: "requested-model"}
		reporter.SetResponseModel(tc.served)
		if record := reporter.buildRecord(detail, false); record.CostModel != tc.wantModel || math.Abs(record.CostUSD-tc.wantCost) > 1e-9 {
			t.Errorf("%s: cost %v priced as %q, want %v as %q", tc.provider, record.CostUSD, record.CostModel, tc.wantCost, tc.wantModel)
		}
	}
}
