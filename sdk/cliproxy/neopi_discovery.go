package cliproxy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/factorydroid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/gitlabduo"
	umansauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/umans"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

// neoPiDiscovery caches the roster a NeoPi-ported provider discovers per
// account. NeoPi treats discovery as authoritative and serves its bundled
// seed until it answers, so registration reads the cached listing and starts
// a background fetch when it is missing or stale; a successful fetch
// re-registers the account.
type neoPiDiscovery struct {
	provider string
	// ttl is how long a listing stays fresh; retry backs off after a failure;
	// a zero timeout means no deadline on the fetch.
	ttl, retry, timeout time.Duration
	// bundled is the roster served until discovery answers; Factory Droid's
	// seed is narrowed for the account's scope.
	bundled func(*coreauth.Auth) []*ModelInfo
	fetch   func(context.Context, *config.Config, *coreauth.Auth) ([]*ModelInfo, error)
	// match selects the accounts the discovery serves when provider alone
	// cannot (keys at an address, one provider with two NeoPi catalogs).
	match func(*coreauth.Auth) bool
	// scope names the account scope a listing belongs to, when a refresh can
	// move one account to another (Factory Droid's org, residency and
	// inference region); a listing from another scope is not served.
	scope func(*coreauth.Auth) string

	mu      sync.Mutex
	entries map[string]*neoPiDiscoveryEntry
}

type neoPiDiscoveryEntry struct {
	models []*ModelInfo
	// scope is the account scope the listing was fetched for.
	scope string
	// shortLived marks a listing that named no models: its roster stands
	// for this cycle only and is refetched after the retry interval.
	shortLived bool
	fetchedAt  time.Time
	failedAt   time.Time
	inFlight   bool
}

// neoPiDiscoverySweepEvery is how often stale listings are refetched for
// accounts that never re-register (imported, refresh-locked ones).
const neoPiDiscoverySweepEvery = 15 * time.Minute

// neoPiStaticSeed is a seed roster every account shares.
func neoPiStaticSeed(models func() []*ModelInfo) func(*coreauth.Auth) []*ModelInfo {
	return func(*coreauth.Auth) []*ModelInfo { return models() }
}

var (
	// kimiDiscovery lists GET /coding/v1/models.
	kimiDiscovery = &neoPiDiscovery{provider: "kimi", ttl: 6 * time.Hour, retry: 5 * time.Minute, timeout: 30 * time.Second,
		bundled: neoPiStaticSeed(registry.KimiBundledModels), fetch: executor.FetchKimiModels, entries: map[string]*neoPiDiscoveryEntry{}}
	// devinDiscovery calls GetCliModelConfigs: NeoPi's model manager default
	// 2h cache TTL and its 15s discovery bound.
	devinDiscovery = &neoPiDiscovery{provider: "devin", ttl: 2 * time.Hour, retry: 5 * time.Minute, timeout: 15 * time.Second,
		bundled: neoPiStaticSeed(registry.DevinBundledModels), fetch: executor.FetchDevinModels, entries: map[string]*neoPiDiscoveryEntry{}}
	// cursorDiscovery calls GetUsableModels, AvailableModels and
	// GetDefaultModelForCli: the model manager's default 2h cache TTL; each
	// RPC carries its own 5s (AvailableModels 2s) deadline inside the bound.
	cursorDiscovery = &neoPiDiscovery{provider: "cursor", ttl: 2 * time.Hour, retry: 5 * time.Minute, timeout: 15 * time.Second,
		bundled: neoPiStaticSeed(registry.CursorBundledModels), fetch: executor.FetchCursorModels, entries: map[string]*neoPiDiscoveryEntry{}}

	// museCodeDiscovery lists a Meta sign-in's models: NeoPi's muse-code
	// manager (authoritative `/v1/models` over the subscription key).
	museCodeDiscovery = newResponsesDiscovery(registry.ResponsesMuseCode, "meta")
	// metaAPIKeyDiscovery lists a Meta Model API key's models.
	metaAPIKeyDiscovery = newResponsesDiscovery(registry.ResponsesMeta, "meta")
	// sakanaDiscovery, abliterationDiscovery and bedrockMantleDiscovery list the
	// openai-compatibility keys at those gateways, NeoPi's authoritative
	// `/v1/models` managers.
	sakanaDiscovery        = newResponsesDiscovery(registry.ResponsesSakana, "")
	abliterationDiscovery  = newResponsesDiscovery(registry.ResponsesAbliterate, "")
	bedrockMantleDiscovery = newResponsesDiscovery(registry.ResponsesBedrockMantle, "")
	// openaiDiscovery lists an OpenAI Platform key's `/v1/models` and keeps the
	// whole known catalog beside every announced id.
	openaiDiscovery = newResponsesDiscovery(registry.ResponsesOpenAI, "openai")
	// googleDiscovery lists GET /v1beta/models; NeoPi keeps its bundled rows and
	// overlays the listing, so its bundled catalog stays authoritative.
	googleDiscovery = &neoPiDiscovery{provider: "gemini", ttl: 2 * time.Hour, retry: 5 * time.Minute, timeout: 0,
		bundled: neoPiStaticSeed(registry.GoogleBundledModels), fetch: executor.FetchGoogleModels, entries: map[string]*neoPiDiscoveryEntry{}}
	// umansDiscovery lists an openai-compatibility key at the Umans address:
	// NeoPi's authoritative GET /v1/models/info manager (2h cache), which sets
	// no timeout; a zero timeout runs the fetch without a deadline.
	umansDiscovery = &neoPiDiscovery{provider: umansauth.Provider, ttl: 2 * time.Hour, retry: 5 * time.Minute,
		match:   func(a *coreauth.Auth) bool { return umansauth.IsBaseURL(a.Attributes["base_url"]) },
		bundled: neoPiStaticSeed(registry.UmansBundledModels), fetch: executor.FetchUmansModels, entries: map[string]*neoPiDiscoveryEntry{}}
	// factoryDroidDiscovery narrows the KDL registry with the account's
	// feature flags and org policy. NeoPi refetches it on every refresh
	// (alwaysRefetchDynamicModels: cached eligibility is not current
	// entitlement), so a listing stays fresh only until the next sweep; the
	// fetch sets no timeout.
	factoryDroidDiscovery = &neoPiDiscovery{provider: "factory-droid", ttl: neoPiDiscoverySweepEvery, retry: 5 * time.Minute,
		bundled: executor.FactoryDroidSeedModels, fetch: executor.FetchFactoryDroidModels, scope: factoryDroidDiscoveryScope,
		entries: map[string]*neoPiDiscoveryEntry{}}
	// githubCopilotDiscovery lists GET /models on the account's Copilot
	// endpoint: NeoPi's model manager default 2h cache TTL; the plan endpoint
	// probe and the listing run without NeoPi's 10s bound.
	githubCopilotDiscovery = &neoPiDiscovery{provider: "github-copilot", ttl: 2 * time.Hour, retry: 5 * time.Minute,
		bundled: neoPiStaticSeed(registry.GitHubCopilotSeedModels), fetch: executor.FetchGitHubCopilotModels, entries: map[string]*neoPiDiscoveryEntry{}}
	// gitlabDuoAgentDiscovery lists the models GitLab offers the account's Duo
	// namespace: NeoPi's model manager default 2h cache TTL over its static
	// fallback, partitioned by the GitLab token as NeoPi's cache id is.
	gitlabDuoAgentDiscovery = &neoPiDiscovery{provider: "gitlab-duo-agent", ttl: 2 * time.Hour, retry: 5 * time.Minute,
		bundled: neoPiStaticSeed(registry.GitLabDuoAgentSeedModels), fetch: executor.FetchGitLabDuoAgentModels, scope: gitlabDuoAgentDiscoveryScope,
		entries: map[string]*neoPiDiscoveryEntry{}}

	neoPiDiscoveries = []*neoPiDiscovery{kimiDiscovery, devinDiscovery, cursorDiscovery, googleDiscovery, umansDiscovery, museCodeDiscovery, metaAPIKeyDiscovery, sakanaDiscovery, abliterationDiscovery, bedrockMantleDiscovery, openaiDiscovery, factoryDroidDiscovery, githubCopilotDiscovery, gitlabDuoAgentDiscovery}
)

// factoryDroidDiscoveryScope is the account scope NeoPi namespaces a Factory
// listing by (factoryDroidModelCacheProviderId): the credential's account,
// its organization, residency and inference region.
func factoryDroidDiscoveryScope(a *coreauth.Auth) string {
	credential, ok := factorydroid.RecordCredential(a.Metadata)
	if !ok {
		return ""
	}
	return factorydroid.ModelCacheScope(credential)
}

// gitlabDuoAgentDiscoveryScope is a fingerprint of the account's GitLab
// token (a key, else the sign-in's access token): NeoPi's cache id hashes
// it, so a refreshed sign-in lists its models again.
func gitlabDuoAgentDiscoveryScope(a *coreauth.Auth) string {
	token := strings.TrimSpace(a.Attributes["api_key"])
	if credential, ok := gitlabduo.RecordCredential(a.Metadata); token == "" && ok {
		token = credential.Access
	}
	if token == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:8])
}

// newResponsesDiscovery is the discovery of one NeoPi Responses provider: the
// model manager's 2h cache over executor.FetchResponsesModels. NeoPi bounds
// openai-compatible discovery at 10s; the repository bans deadlines after the
// connection is up, so the fetch runs without one.
// provider is the engine provider its accounts carry, or "" for the
// openai-compatibility keys served by address.
func newResponsesDiscovery(neoPiProvider, provider string) *neoPiDiscovery {
	return &neoPiDiscovery{provider: provider, ttl: 2 * time.Hour, retry: 5 * time.Minute,
		match: func(a *coreauth.Auth) bool { return executor.ResponsesProviderOfAuth(a) == neoPiProvider },
		bundled: func(*coreauth.Auth) []*ModelInfo {
			owner, modelType := "meta", "meta"
			switch {
			case neoPiProvider == registry.ResponsesOpenAI:
				owner, modelType = "openai", "openai"
			case provider == "":
				owner, modelType = neoPiProvider, "openai-compatibility"
			}
			return registry.ResponsesModels(neoPiProvider, owner, modelType, nil)
		},
		fetch: executor.FetchResponsesModels, entries: map[string]*neoPiDiscoveryEntry{}}
}

// models returns the models to register for a and whether its cached listing
// needs a (re)fetch.
func (d *neoPiDiscovery) models(a *coreauth.Auth, now time.Time) ([]*ModelInfo, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	entry := d.entries[a.ID]
	if entry == nil || entry.scope != d.scopeOf(a) {
		return liveBundled(d.bundled(a)), true
	}
	// A successful empty listing stands for this cycle but, as in NeoPi's
	// model manager, is not cached as authoritative: it retries after d.retry.
	ttl := d.ttl
	if entry.shortLived || entry.models != nil && len(entry.models) == 0 {
		ttl = d.retry
	}
	fresh := !entry.fetchedAt.IsZero() && now.Sub(entry.fetchedAt) < ttl
	backingOff := !entry.failedAt.IsZero() && now.Sub(entry.failedAt) < d.retry
	stale := !fresh && !backingOff && !entry.inFlight
	if entry.models == nil {
		return liveBundled(d.bundled(a)), stale
	}
	// The served roster is the union of the listing and the known catalog: a
	// known model the listing leaves out (pulled from discoverability, never
	// announced, or not entitled to this account) stays offered, after the
	// listed rows. An account that cannot serve it learns so through the
	// conductor's per-account model cooldown on its model-not-found answer.
	out := make([]*ModelInfo, 0, len(entry.models))
	listed := make(map[string]bool, len(entry.models))
	for _, model := range entry.models {
		clone := *model
		clone.NeoPi = model.NeoPi.Clone()
		out = append(out, &clone)
		listed[model.ID] = true
	}
	for _, model := range liveBundled(d.bundled(a)) {
		if !listed[model.ID] {
			out = append(out, model)
		}
	}
	return out, stale
}

// liveBundled returns copies of rows only the bundled catalog vouches for,
// refreshed with their own provider's live models.dev limits and prices.
func liveBundled(models []*ModelInfo) []*ModelInfo {
	out := make([]*ModelInfo, len(models))
	for i, model := range models {
		clone := *model
		registry.RefreshBundledFromLiveReference(&clone)
		out[i] = &clone
	}
	return out
}

// registerNeoPiDiscovered returns a's models for registration, queueing a
// fetch when its listing is stale. Limits and prices neither the listing nor
// the known catalog supplies are filled from the live models.dev reference.
func (s *Service) registerNeoPiDiscovered(d *neoPiDiscovery, a *coreauth.Auth) []*ModelInfo {
	models, stale := d.models(a, time.Now())
	if stale {
		s.queueNeoPiDiscovery(d, a)
	}
	return enrichWithLiveReferences(models)
}

// enrichWithLiveReferences returns copies of models with what their own
// sources left unknown filled from the live reference.
func enrichWithLiveReferences(models []*ModelInfo) []*ModelInfo {
	out := make([]*ModelInfo, len(models))
	for i, model := range models {
		clone := *model
		registry.EnrichWithLiveReference(&clone)
		out[i] = &clone
	}
	return out
}

// queueNeoPiDiscovery fetches a's listing in the background unless a fetch
// is already running, then re-registers the account with the result.
func (s *Service) queueNeoPiDiscovery(d *neoPiDiscovery, a *coreauth.Auth) {
	if s == nil || a == nil || a.ID == "" {
		return
	}
	cfg := s.currentConfig()
	if cfg != nil && cfg.Home.Enabled {
		return
	}
	d.mu.Lock()
	entry := d.entries[a.ID]
	// A listing for another scope is replaced, never joined: its fetch
	// publishes into the entry it started with.
	if scope := d.scopeOf(a); entry == nil || entry.scope != scope {
		entry = &neoPiDiscoveryEntry{scope: scope}
		d.entries[a.ID] = entry
	}
	if entry.inFlight {
		d.mu.Unlock()
		return
	}
	entry.inFlight = true
	d.mu.Unlock()

	snapshot := a.Clone()
	go func() {
		// A zero timeout is deadline-free: after the connection is up no
		// discovery read may be cut off (AGENTS.md).
		ctx, cancel := context.Background(), context.CancelFunc(nil)
		if d.timeout > 0 {
			ctx, cancel = context.WithTimeout(ctx, d.timeout)
		} else {
			ctx, cancel = context.WithCancel(ctx)
		}
		defer cancel()
		models, err := d.fetch(ctx, cfg, snapshot)
		var empty *registry.NeoPiEmptyListing
		shortLived := errors.As(err, &empty)
		if shortLived {
			models, err = empty.Models, nil
		}
		d.mu.Lock()
		entry.inFlight = false
		if err != nil {
			entry.failedAt = time.Now()
		} else {
			entry.models, entry.shortLived, entry.fetchedAt, entry.failedAt = models, shortLived, time.Now(), time.Time{}
		}
		current := d.entries[snapshot.ID] == entry
		d.mu.Unlock()
		if !current {
			// The account moved to another scope while this fetch ran.
			return
		}
		if err != nil {
			log.WithError(err).Warnf("%s: model discovery failed for %s", d.provider, snapshot.ID)
			return
		}
		log.Infof("%s: discovered %d models for %s", d.provider, len(models), snapshot.ID)
		if s.coreManager == nil {
			return
		}
		if latest, ok := s.coreManager.GetByID(snapshot.ID); ok && latest != nil && !latest.Disabled && d.serves(latest) {
			s.refreshModelRegistrationForAuth(latest)
		}
	}()
}

// forgetNeoPiDiscovery drops the cached listings of a removed account.
func forgetNeoPiDiscovery(id string) {
	for _, d := range neoPiDiscoveries {
		d.mu.Lock()
		delete(d.entries, id)
		d.mu.Unlock()
	}
}

// runNeoPiDiscovery refetches stale listings so accounts that never
// re-register still follow plan changes.
func (s *Service) runNeoPiDiscovery(ctx context.Context) {
	ticker := time.NewTicker(neoPiDiscoverySweepEvery)
	defer ticker.Stop()
	s.refreshLiveModelReferences(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		s.refreshLiveModelReferences(ctx)
		if s.coreManager == nil {
			continue
		}
		now := time.Now()
		for _, a := range s.coreManager.List() {
			if a == nil || a.Disabled {
				continue
			}
			for _, d := range neoPiDiscoveries {
				if !d.serves(a) {
					continue
				}
				if _, stale := d.models(a, now); stale {
					s.queueNeoPiDiscovery(d, a)
				}
			}
		}
	}
}

// scopeOf is the account scope a listing for a belongs to.
func (d *neoPiDiscovery) scopeOf(a *coreauth.Auth) string {
	if d.scope == nil || a == nil {
		return ""
	}
	return d.scope(a)
}

// serves reports whether the discovery lists a's models.
func (d *neoPiDiscovery) serves(a *coreauth.Auth) bool {
	if a == nil {
		return false
	}
	if d.match != nil {
		return d.match(a)
	}
	return a.Provider == d.provider
}

// metaDiscoveryFor selects the NeoPi catalog a Meta account lists: a sign-in
// is Muse Code's, a key is the Model API's.
func metaDiscoveryFor(a *coreauth.Auth) *neoPiDiscovery {
	if museCodeDiscovery.serves(a) {
		return museCodeDiscovery
	}
	return metaAPIKeyDiscovery
}

// neoPiResponsesModelsFor replaces the configured model list of an
// openai-compatibility key at a Sakana, Abliteration or Bedrock Mantle address
// with NeoPi's discovered catalog, and of an Azure account with NeoPi's Azure
// catalog; any other account keeps fallback.
func (s *Service) neoPiResponsesModelsFor(a *coreauth.Auth, fallback []*ModelInfo) []*ModelInfo {
	owner := strings.TrimSpace(a.Attributes["compat_name"])
	if owner == "" {
		owner = strings.TrimSpace(a.Provider)
	}
	if executor.ResponsesProviderOfAuth(a) == registry.ResponsesAzure {
		// NeoPi has no Azure discovery: its catalog is the bundled rows, with
		// limits and prices refreshed from the live reference.
		return withConfiguredAliases(liveBundled(registry.ResponsesModels(registry.ResponsesAzure, owner, "openai-compatibility", nil)), fallback)
	}
	for _, d := range []*neoPiDiscovery{sakanaDiscovery, abliterationDiscovery, bedrockMantleDiscovery} {
		if !d.serves(a) {
			continue
		}
		models := s.registerNeoPiDiscovered(d, a)
		for _, model := range models {
			model.OwnedBy = owner
		}
		return withConfiguredAliases(models, fallback)
	}
	return fallback
}

// withConfiguredAliases adds the configured client-facing aliases to an
// account's NeoPi rows: each rides on its canonical row, so the upstream id
// and its bytes stay NeoPi's and the proxy's routing name stays the
// operator's.
func withConfiguredAliases(models, configured []*ModelInfo) []*ModelInfo {
	byID := make(map[string]*ModelInfo, len(models))
	for _, model := range models {
		byID[model.ID] = model
	}
	for _, entry := range configured {
		if entry == nil || entry.ID == entry.MetadataModelID || entry.MetadataModelID == "" || byID[entry.ID] != nil {
			continue
		}
		canonical := byID[entry.MetadataModelID]
		if canonical == nil {
			continue
		}
		alias := *canonical
		alias.NeoPi = canonical.NeoPi.Clone()
		alias.ID = entry.ID
		alias.MetadataModelID = canonical.ID
		if entry.DisplayName != "" {
			alias.DisplayName = entry.DisplayName
		}
		models = append(models, &alias)
	}
	return models
}

// umansModelsFor replaces the (empty) configured model list of an
// openai-compatibility key at the Umans address with NeoPi's discovered
// catalog, owned by the entry; any other account keeps fallback.
func (s *Service) umansModelsFor(a *coreauth.Auth, fallback []*ModelInfo) []*ModelInfo {
	if !umansDiscovery.serves(a) {
		return fallback
	}
	owner := strings.TrimSpace(a.Attributes["compat_name"])
	if owner == "" {
		owner = strings.TrimSpace(a.Provider)
	}
	models := s.registerNeoPiDiscovered(umansDiscovery, a)
	for _, model := range models {
		model.OwnedBy, model.Type = owner, "openai-compatibility"
	}
	return models
}

// gitlabDuoModelsFor replaces the (empty) configured model list of an
// openai-compatibility key at GitLab's address (a personal access token,
// NeoPi's GITLAB_TOKEN) with NeoPi's bundled GitLab Duo roster, owned by the
// entry; any other account keeps fallback. GitLab Duo has no discovery.
func gitlabDuoModelsFor(a *coreauth.Auth, fallback []*ModelInfo) []*ModelInfo {
	if a == nil || !gitlabduo.IsBaseURL(a.Attributes["base_url"]) {
		return fallback
	}
	owner := strings.TrimSpace(a.Attributes["compat_name"])
	if owner == "" {
		owner = strings.TrimSpace(a.Provider)
	}
	models := registry.GitLabDuoModels()
	for _, model := range models {
		model.OwnedBy, model.Type = owner, "openai-compatibility"
	}
	return models
}
