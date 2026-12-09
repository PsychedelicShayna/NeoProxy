package registry

import "testing"

// A model the catalog has not caught up with (announced by the provider with
// no limits, unpriced) takes its context window, output limit and tariff from
// the live models.dev reference; what the provider or bundled catalog already
// supplied is kept.
func TestLiveReferencesFillOnlyWhatIsUnknown(t *testing.T) {
	previous := liveReferences.Load()
	t.Cleanup(func() { liveReferences.Store(previous) })
	reference := &NeoPiModel{ID: "glm-5.3", Provider: "zai", ContextWindow: 200000, MaxTokens: 128000}
	reference.SetTokenCost(NeoPiCost{Input: 0.6, Output: 2.2, CacheRead: 0.11})
	liveReferences.Store(&liveReferenceSet{byID: map[string]*NeoPiModel{"glm-5.3": reference},
		byProvider: map[string]map[string]*NeoPiModel{"zai": {"glm-5.3": reference}}})

	unknown := &ModelInfo{ID: "glm-5.3", NeoPi: &NeoPiModel{ID: "glm-5.3"}}
	EnrichWithLiveReference(unknown)
	cost, priced := unknown.NeoPi.TokenCost()
	if unknown.ContextLength != 200000 || unknown.MaxCompletionTokens != 128000 || !priced || cost.Output != 2.2 {
		t.Fatalf("unknown model not enriched: %+v cost %+v", unknown, cost)
	}

	known := &ModelInfo{ID: "glm-5.3", ContextLength: 1000, MaxCompletionTokens: 10, NeoPi: &NeoPiModel{ID: "glm-5.3"}}
	known.NeoPi.SetTokenCost(NeoPiCost{Input: 9, Output: 9})
	EnrichWithLiveReference(known)
	if cost, _ := known.NeoPi.TokenCost(); known.ContextLength != 1000 || known.MaxCompletionTokens != 10 || cost.Input != 9 {
		t.Fatalf("known values were overwritten: %+v cost %+v", known, cost)
	}

	if tariff, ok := LiveTariff("glm-5.3"); !ok || tariff.Base.Input != 0.6 {
		t.Fatalf("live tariff = %+v %v", tariff, ok)
	}
	if SetLiveModelsDevReferences([]byte("not json")) || LiveReference("glm-5.3") == nil {
		t.Fatal("an unusable payload replaced the live references")
	}
}

// A row only the bundled catalog vouches for takes its own provider's live
// limits and price (a fresher list price beats a frozen bundle), but never
// another provider's price for the same id; unknown live fields keep the
// bundled values.
func TestBundledRowsTakeTheirProvidersLiveValues(t *testing.T) {
	previous := liveReferences.Load()
	t.Cleanup(func() { liveReferences.Store(previous) })
	zai := &NeoPiModel{ID: "glm-5.2", Provider: "zai", ContextWindow: 256000}
	zai.SetTokenCost(NeoPiCost{Input: 0.5, Output: 2})
	other := &NeoPiModel{ID: "glm-5.2", Provider: "openrouter", ContextWindow: 999999}
	other.SetTokenCost(NeoPiCost{Input: 9, Output: 9})
	liveReferences.Store(&liveReferenceSet{byID: map[string]*NeoPiModel{"glm-5.2": other},
		byProvider: map[string]map[string]*NeoPiModel{"zai": {"glm-5.2": zai}, "openrouter": {"glm-5.2": other}}})

	bundled := &ModelInfo{ID: "glm-5.2", ContextLength: 128000, MaxCompletionTokens: 32000, NeoPi: &NeoPiModel{ID: "glm-5.2", Provider: "zai", MaxTokens: 32000}}
	bundled.NeoPi.SetTokenCost(NeoPiCost{Input: 1, Output: 4})
	RefreshBundledFromLiveReference(bundled)
	cost, _ := bundled.NeoPi.TokenCost()
	if bundled.ContextLength != 256000 || bundled.MaxCompletionTokens != 32000 || cost != (NeoPiCost{Input: 0.5, Output: 2}) {
		t.Fatalf("bundled row = context %d output %d cost %+v; want zai's live context and price, bundled output", bundled.ContextLength, bundled.MaxCompletionTokens, cost)
	}

	elsewhere := &ModelInfo{ID: "glm-5.2", ContextLength: 128000, NeoPi: &NeoPiModel{ID: "glm-5.2", Provider: "siliconflow"}}
	elsewhere.NeoPi.SetTokenCost(NeoPiCost{Input: 1, Output: 4})
	RefreshBundledFromLiveReference(elsewhere)
	if cost, _ := elsewhere.NeoPi.TokenCost(); elsewhere.ContextLength != 128000 || cost.Input != 1 {
		t.Fatalf("a provider with no live row of its own took another's values: %+v %+v", elsewhere, cost)
	}
}
