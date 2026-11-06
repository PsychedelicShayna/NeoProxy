package registry

import "sync/atomic"

// liveReferences is the models.dev reference map refreshed at runtime: the
// limits and token tariffs NeoPi's loadModelsDevReferences resolves for each
// model id across every provider descriptor.
var liveReferences atomic.Pointer[map[string]*NeoPiModel]

// SetLiveModelsDevReferences replaces the live references with those of a
// fetched models.dev payload. A payload that does not parse keeps the
// previous references and reports false.
func SetLiveModelsDevReferences(payload []byte) bool {
	references := neoPiModelsDevGlobalReferences(payload)
	if references == nil {
		return false
	}
	liveReferences.Store(&references)
	return true
}

// LiveReference returns the live reference row for id, or nil.
func LiveReference(id string) *NeoPiModel {
	references := liveReferences.Load()
	if references == nil {
		return nil
	}
	return (*references)[id]
}

// EnrichWithLiveReference fills what a model's own source left unknown from
// the live reference for its id: the context window, the output limit and,
// on its NeoPi row, the token tariff. Values the provider or the bundled
// catalog already supplied are kept. info is modified in place; the caller
// owns it.
func EnrichWithLiveReference(info *ModelInfo) {
	if info == nil {
		return
	}
	reference := LiveReference(info.ID)
	if reference == nil {
		return
	}
	if info.ContextLength <= 0 && reference.ContextWindow > 0 {
		info.ContextLength = reference.ContextWindow
		if info.MaxContextLength <= 0 {
			info.MaxContextLength = reference.ContextWindow
		}
	}
	if info.MaxCompletionTokens <= 0 && reference.MaxTokens > 0 {
		info.MaxCompletionTokens = reference.MaxTokens
	}
	if info.NeoPi == nil {
		return
	}
	row := info.NeoPi.Clone()
	if row.ContextWindow <= 0 && reference.ContextWindow > 0 {
		row.ContextWindow = reference.ContextWindow
	}
	if row.MaxTokens <= 0 && reference.MaxTokens > 0 {
		row.MaxTokens = reference.MaxTokens
	}
	if _, priced := row.TokenCost(); !priced {
		if cost, ok := reference.TokenCost(); ok {
			row.SetTokenCost(cost)
		}
	}
	info.NeoPi = row
}

// LiveTariff is the tariff of the live reference for id, for a model no
// registered row prices.
func LiveTariff(id string) (UsageTariff, bool) {
	cost, ok := LiveReference(id).TokenCost()
	if !ok {
		return UsageTariff{}, false
	}
	return UsageTariff{Base: cost}, true
}
