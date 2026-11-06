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

// liveProviderAliases maps a NeoProxy provider key to the live catalog's
// provider where the two names differ: native Claude accounts serve
// Anthropic's models.
var liveProviderAliases = map[string]string{"claude": "anthropic"}

// liveProviderReference returns provider's own live row for id, or nil.
func liveProviderReference(provider, id string) *NeoPiModel {
	set := liveReferences.Load()
	if set == nil || provider == "" {
		return nil
	}
	if alias, ok := liveProviderAliases[provider]; ok {
		provider = alias
	}
	return set.byProvider[provider][id]
}

// EnrichWithLiveReference fills what a model's own source left unknown from
// the live references: the context window and output limit from the
// reference for its id, and on its NeoPi row the token tariff from its own
// provider's reference only (another provider's price for the same id is not
// this provider's). Values the provider or the bundled catalog already
// supplied are kept. info is modified in place; the caller owns it.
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
		if cost, ok := liveProviderReference(row.Provider, info.ID).TokenCost(); ok {
			row.SetTokenCost(cost)
		}
	}
	info.NeoPi = row
}

// listingProvenance records which values of a listing-produced row the
// listing itself left to the bundled catalog: those yield to the live
// reference, the listing's own values do not.
type listingProvenance struct {
	contextWindow, maxTokens             bool
	input, output, cacheRead, cacheWrite bool
}

// inheritCost marks every tariff leg as the bundled catalog's.
func (p *listingProvenance) inheritCost() {
	p.input, p.output, p.cacheRead, p.cacheWrite = true, true, true, true
}

// bundledProvenance is a row nothing but the bundled catalog vouches for.
var bundledProvenance = listingProvenance{contextWindow: true, maxTokens: true, input: true, output: true, cacheRead: true, cacheWrite: true}

// RefreshFromLiveReference updates a row with its own provider's live
// models.dev values wherever the bundled catalog, not a provider listing,
// supplied them (the whole row when no listing produced it): the listing
// beats the live reference, which beats the frozen bundle. Only the same
// provider's row is used, never another provider's price for the same id;
// fields the live row leaves unknown keep their values. info is modified in
// place.
func RefreshFromLiveReference(info *ModelInfo) {
	if info == nil || info.NeoPi == nil {
		return
	}
	reference := liveProviderReference(info.NeoPi.Provider, info.ID)
	if reference == nil {
		return
	}
	from := bundledProvenance
	if info.NeoPi.provenance != nil {
		from = *info.NeoPi.provenance
	}
	row := info.NeoPi.Clone()
	if from.contextWindow && reference.ContextWindow > 0 {
		row.ContextWindow = reference.ContextWindow
		info.ContextLength, info.MaxContextLength = reference.ContextWindow, reference.ContextWindow
	}
	if from.maxTokens && reference.MaxTokens > 0 {
		row.MaxTokens = reference.MaxTokens
		info.MaxCompletionTokens = reference.MaxTokens
	}
	if live, ok := reference.TokenCost(); ok {
		cost := row.cost
		for _, leg := range []struct {
			inherited bool
			to        *float64
			from      float64
		}{{from.input, &cost.Input, live.Input}, {from.output, &cost.Output, live.Output},
			{from.cacheRead, &cost.CacheRead, live.CacheRead}, {from.cacheWrite, &cost.CacheWrite, live.CacheWrite}} {
			if leg.inherited {
				*leg.to = leg.from
			}
		}
		row.SetTokenCost(cost)
	}
	info.NeoPi = row
}

// RefreshLimitsFromLiveReference updates the context window and output limit
// of a row whose source states no limits of its own (a bundled row a
// provider's listing only names) with provider's own live models.dev values;
// limits the live row leaves unknown keep their values. info is modified in
// place.
func RefreshLimitsFromLiveReference(info *ModelInfo, provider string) {
	if info == nil {
		return
	}
	reference := liveProviderReference(provider, info.ID)
	if reference == nil {
		return
	}
	if reference.ContextWindow > 0 {
		info.ContextLength, info.MaxContextLength = reference.ContextWindow, reference.ContextWindow
	}
	if reference.MaxTokens > 0 {
		info.MaxCompletionTokens = reference.MaxTokens
	}
}

// LiveTariff is provider's own live reference tariff for id, for a model no
// registered row prices.
func LiveTariff(provider, id string) (UsageTariff, bool) {
	cost, ok := liveProviderReference(provider, id).TokenCost()
	if !ok {
		return UsageTariff{}, false
	}
	return UsageTariff{Base: cost}, true
}
