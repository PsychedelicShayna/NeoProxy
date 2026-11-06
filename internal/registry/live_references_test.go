package registry

import "testing"

// A model the catalog has not caught up with (announced by the provider with
// no limits, unpriced) takes its context window, output limit and tariff from
// the live models.dev reference; what the provider or bundled catalog already
// supplied is kept.
func TestLiveReferencesFillOnlyWhatIsUnknown(t *testing.T) {
	previous := liveReferences.Load()
	t.Cleanup(func() { liveReferences.Store(previous) })
	reference := &NeoPiModel{ID: "glm-5.3", ContextWindow: 200000, MaxTokens: 128000}
	reference.SetTokenCost(NeoPiCost{Input: 0.6, Output: 2.2, CacheRead: 0.11})
	references := map[string]*NeoPiModel{"glm-5.3": reference}
	liveReferences.Store(&references)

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
