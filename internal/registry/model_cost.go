package registry

import "time"

// TokenCost is the row's base tariff in USD per million tokens per leg, and
// whether it is priced (NeoPi's "input or output is nonzero").
func (m *NeoPiModel) TokenCost() (NeoPiCost, bool) {
	if m == nil {
		return NeoPiCost{}, false
	}
	return m.cost, m.cost.priced()
}

// SetTokenCost replaces the row's base tariff, keeping its long-context tier
// and dated schedule.
func (m *NeoPiModel) SetTokenCost(cost NeoPiCost) {
	if m != nil {
		m.cost = cost
	}
}

// SetTariff replaces the row's whole ModelCost.
func (m *NeoPiModel) SetTariff(tariff UsageTariff) {
	if m != nil {
		m.cost, m.longContext, m.schedule = tariff.Base, tariff.LongContext, tariff.Schedule
	}
}

// UsageTariff is a model's ModelCost as calculateUsageCost reads it: the base
// rates, above a prompt size the long-context rates, and a dated schedule
// whose due card replaces both.
type UsageTariff struct {
	Base        NeoPiCost
	LongContext *LongContextTariff
	Schedule    *TariffSchedule
}

// LongContextTariff is ModelCost.longContext: the rates a prompt larger than
// InputThreshold tokens (or equal to it, when inclusive) is billed at.
type LongContextTariff struct {
	InputThreshold          int
	InputThresholdInclusive bool
	Rates                   NeoPiCost
}

// TariffSchedule is ModelCost.timeBased without peak windows (the only form
// NeoPi's dated cards produce): the latest card already in force replaces
// the base rates, and every leg is scaled by the off-peak multiplier.
type TariffSchedule struct {
	OffPeakMultiplier float64
	Cards             []DatedTariff
}

// DatedTariff is one EffectiveTokenCost card of a schedule.
type DatedTariff struct {
	// EffectiveFrom is the Unix millisecond the card takes effect.
	EffectiveFrom int64
	Rates         NeoPiCost
	LongContext   *LongContextTariff
}

// UsageTokens are one request's non-overlapping token buckets. When the
// provider reports the cache-write TTL breakdown (Anthropic's
// cache_creation), CacheWriteTTL is set and the 5-minute and 1-hour writes
// are priced apart.
type UsageTokens struct {
	Uncached, CacheRead, CacheWrite, Output int64
	CacheWriteTTL                           bool
	CacheWrite5m, CacheWrite1h              int64
}

// ModelTariff is the tariff a registered model is billed at: its NeoPi row's,
// else its Codex catalog entry's. ok is false for an unpriced model.
func ModelTariff(info *ModelInfo) (UsageTariff, bool) {
	if info == nil {
		return UsageTariff{}, false
	}
	if row := info.NeoPi; row != nil {
		if tariff := (UsageTariff{Base: row.cost, LongContext: row.longContext, Schedule: row.schedule}); tariff.priced() {
			return tariff, true
		}
	}
	if info.Codex != nil {
		c := info.Codex.Cost
		tariff := UsageTariff{Base: NeoPiCost{Input: c.Input, Output: c.Output, CacheRead: c.CacheRead, CacheWrite: c.CacheWrite}}
		if long := c.LongContext; long != nil {
			tariff.LongContext = &LongContextTariff{InputThreshold: long.InputThreshold,
				Rates: NeoPiCost{Input: long.Input, Output: long.Output, CacheRead: long.CacheRead, CacheWrite: long.CacheWrite}}
		}
		if tariff.priced() {
			return tariff, true
		}
	}
	return UsageTariff{}, false
}

// priced is getModelPricingStatus "fixed": the card in force now has a
// nonzero leg.
func (t UsageTariff) priced() bool {
	rates, _ := t.due(time.Now())
	return rates.priced() || rates.CacheRead != 0 || rates.CacheWrite != 0
}

// due is dueEffectiveRate: the latest card in force at at, else the base.
func (t UsageTariff) due(at time.Time) (NeoPiCost, *LongContextTariff) {
	rates, long := t.Base, t.LongContext
	if t.Schedule == nil {
		return rates, long
	}
	ms := at.UnixMilli()
	var card *DatedTariff
	for i := range t.Schedule.Cards {
		if candidate := &t.Schedule.Cards[i]; candidate.EffectiveFrom <= ms && (card == nil || candidate.EffectiveFrom > card.EffectiveFrom) {
			card = candidate
		}
	}
	if card != nil {
		rates, long = card.Rates, card.LongContext
	}
	return rates, long
}

// Cost is calculateUsageCost's total in USD at the request time: the card in
// force, its long-context rates once the whole prompt (uncached, cache-read
// and cache-write input) passes the threshold, the schedule's multiplier,
// and cache writes at the 5-minute rate except reported 1-hour writes, which
// bill at twice the input rate.
func (t UsageTariff) Cost(tokens UsageTokens, at time.Time) float64 {
	rates, long := t.due(at)
	if long != nil {
		prompt := tokens.Uncached + tokens.CacheRead + tokens.CacheWrite
		threshold := int64(long.InputThreshold)
		if prompt > threshold || long.InputThresholdInclusive && prompt == threshold {
			rates = long.Rates
		}
	}
	multiplier := 1.0
	if t.Schedule != nil {
		multiplier = t.Schedule.OffPeakMultiplier
	}
	writes := rates.CacheWrite * float64(tokens.CacheWrite)
	if tokens.CacheWriteTTL {
		residual := max(0, tokens.CacheWrite-tokens.CacheWrite5m-tokens.CacheWrite1h)
		writes = rates.CacheWrite*float64(tokens.CacheWrite5m+residual) + rates.Input*2*float64(tokens.CacheWrite1h)
	}
	return (rates.Input*float64(tokens.Uncached) + rates.Output*float64(tokens.Output) +
		rates.CacheRead*float64(tokens.CacheRead) + writes) * multiplier / 1_000_000
}
