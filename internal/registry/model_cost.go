package registry

// TokenCost is the row's tariff in USD per million tokens per leg, and
// whether it is priced (NeoPi's "input or output is nonzero").
func (m *NeoPiModel) TokenCost() (NeoPiCost, bool) {
	if m == nil {
		return NeoPiCost{}, false
	}
	return m.cost, m.cost.priced()
}

// SetTokenCost replaces the row's tariff.
func (m *NeoPiModel) SetTokenCost(cost NeoPiCost) {
	if m != nil {
		m.cost = cost
	}
}

// UsageTariff is a model's ModelCost as calculateUsageCost reads it: the base
// rates and, above a prompt size, the long-context rates.
type UsageTariff struct {
	Base        NeoPiCost
	LongContext *LongContextTariff
}

// LongContextTariff is ModelCost.longContext: the rates a prompt larger than
// InputThreshold tokens (or equal to it, when inclusive) is billed at.
type LongContextTariff struct {
	InputThreshold          int
	InputThresholdInclusive bool
	Rates                   NeoPiCost
}

// ModelTariff is the tariff a registered model is billed at: its NeoPi row's,
// else its Codex catalog entry's. ok is false for an unpriced model.
func ModelTariff(info *ModelInfo) (UsageTariff, bool) {
	if info == nil {
		return UsageTariff{}, false
	}
	if cost, ok := info.NeoPi.TokenCost(); ok {
		return UsageTariff{Base: cost}, true
	}
	if info.Codex != nil {
		c := info.Codex.Cost
		tariff := UsageTariff{Base: NeoPiCost{Input: c.Input, Output: c.Output, CacheRead: c.CacheRead, CacheWrite: c.CacheWrite}}
		if long := c.LongContext; long != nil {
			tariff.LongContext = &LongContextTariff{InputThreshold: long.InputThreshold,
				Rates: NeoPiCost{Input: long.Input, Output: long.Output, CacheRead: long.CacheRead, CacheWrite: long.CacheWrite}}
		}
		if tariff.Base.priced() {
			return tariff, true
		}
	}
	return UsageTariff{}, false
}

// Cost is calculateUsageCost's total in USD for one request's
// non-overlapping token buckets: the long-context rates apply once the whole
// prompt (uncached, cache-read and cache-write input) passes the threshold,
// and cache writes are billed at the flat write rate.
func (t UsageTariff) Cost(uncachedInput, cacheRead, cacheWrite, output int64) float64 {
	rates := t.Base
	if long := t.LongContext; long != nil {
		prompt := uncachedInput + cacheRead + cacheWrite
		threshold := int64(long.InputThreshold)
		if prompt > threshold || long.InputThresholdInclusive && prompt == threshold {
			rates = long.Rates
		}
	}
	return (rates.Input*float64(uncachedInput) + rates.Output*float64(output) +
		rates.CacheRead*float64(cacheRead) + rates.CacheWrite*float64(cacheWrite)) / 1_000_000
}
