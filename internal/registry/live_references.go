package registry

import "sync/atomic"

// liveReferenceSet is the models.dev catalog refreshed at runtime, as NeoPi's
// loadModelsDevReferences maps it: one reference per model id across every
// provider descriptor, and each provider's own rows.
type liveReferenceSet struct {
	byID       map[string]*NeoPiModel
	byProvider map[string]map[string]*NeoPiModel
}

var liveReferences atomic.Pointer[liveReferenceSet]

// SetLiveModelsDevReferences replaces the live references with those of a
// fetched models.dev payload. A payload that does not parse keeps the
// previous references and reports false.
func SetLiveModelsDevReferences(payload []byte) bool {
	rows := neoPiModelsDevMapAll(payload)
	if rows == nil {
		return false
	}
	set := &liveReferenceSet{byID: neoPiReferencesByID(rows), byProvider: map[string]map[string]*NeoPiModel{}}
	for _, row := range rows {
		if set.byProvider[row.Provider] == nil {
			set.byProvider[row.Provider] = map[string]*NeoPiModel{}
		}
		if _, seen := set.byProvider[row.Provider][row.ID]; !seen {
			set.byProvider[row.Provider][row.ID] = row
		}
	}
	liveReferences.Store(set)
	return true
}

// LiveReference returns the live reference row for id, or nil.
func LiveReference(id string) *NeoPiModel {
	set := liveReferences.Load()
	if set == nil {
		return nil
	}
	return set.byID[id]
}

// liveProviderReference returns provider's own live row for id, or nil.
func liveProviderReference(provider, id string) *NeoPiModel {
	set := liveReferences.Load()
	if set == nil || provider == "" {
		return nil
	}
	return set.byProvider[provider][id]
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

// RefreshBundledFromLiveReference updates a row that came only from the
// bundled catalog (no provider listing vouched for it) with its own
// provider's live models.dev values: limits and tariff change upstream, and
// a fresher list price beats a frozen bundle. Only the same provider's row is
// used, never another provider's price for the same id; fields the live row
// leaves unknown keep their bundled values. info is modified in place.
func RefreshBundledFromLiveReference(info *ModelInfo) {
	if info == nil || info.NeoPi == nil {
		return
	}
	reference := liveProviderReference(info.NeoPi.Provider, info.ID)
	if reference == nil {
		return
	}
	row := info.NeoPi.Clone()
	if reference.ContextWindow > 0 {
		row.ContextWindow = reference.ContextWindow
		info.ContextLength, info.MaxContextLength = reference.ContextWindow, reference.ContextWindow
	}
	if reference.MaxTokens > 0 {
		row.MaxTokens = reference.MaxTokens
		info.MaxCompletionTokens = reference.MaxTokens
	}
	if cost, ok := reference.TokenCost(); ok {
		row.SetTokenCost(cost)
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
