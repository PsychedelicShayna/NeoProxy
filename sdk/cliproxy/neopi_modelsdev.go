package cliproxy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/klauspost/compress/zstd"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/openaiwire"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
)

// neoPiModelsDevURL is where the models.dev catalog is fetched; tests point it
// at a loopback server with setNeoPiModelsDevURL.
var neoPiModelsDevURL atomic.Pointer[string]

func init() {
	url := registry.NeoPiModelsDevURL
	neoPiModelsDevURL.Store(&url)
}

// setNeoPiModelsDevURL points the catalog fetch at url and returns the
// previous address.
func setNeoPiModelsDevURL(url string) string {
	return *neoPiModelsDevURL.Swap(&url)
}

// neoPiZstdMagic is the zstd frame magic NeoPi sniffs (little-endian).
const neoPiZstdMagic = 0xFD2FB528

// neoPiCatalogSession is NeoPi's catalog session for one network route: the
// last payload and its ETag, revalidated with a conditional GET, and the
// request in flight that concurrent callers share.
type neoPiCatalogSession struct {
	mu       sync.Mutex
	payload  []byte
	etag     string
	inflight *neoPiCatalogFetch
}

// neoPiCatalogFetch is one shared catalog request; done closes when it ends.
type neoPiCatalogFetch struct {
	done    chan struct{}
	payload []byte
	err     error
}

// neoPiModelsDevSessions holds a session per network route (see
// neoPiCatalogSessionKey), as NeoPi scopes sessions to the fetch
// implementation that owns the network.
var neoPiModelsDevSessions sync.Map

// neoPiCatalogSessionKey identifies the network a selected transport takes:
// the proxy in use, the direct route, or a comparable transport by value
// (a pointer by identity). A transport without a safe identity (a closure, a
// non-comparable value) has none, and its calls share no session.
func neoPiCatalogSessionKey(selection helps.TransportSelection) (any, bool) {
	switch {
	case selection.ProxyURL != "":
		return "proxy " + selection.ProxyURL, true
	case selection.Transport == nil:
		return "direct", true
	case reflect.ValueOf(selection.Transport).Comparable():
		return selection.Transport, true
	}
	return nil, false
}

// neoPiFetchModelsDev is fetchWellKnownModels: the catalog, decompressed when
// the body is a zstd frame. Callers on one route share a single request and
// each stops waiting when its own context ends. A failed or unusable fetch
// falls back to the last payload (nil when there is none), as NeoPi's stale
// fallback does. NeoPi bounds this optional fetch with a deadline; NeoProxy
// sets none after the connection is established.
func neoPiFetchModelsDev(ctx context.Context, cfg *config.Config, auth *coreauth.Auth) []byte {
	selection := helps.SelectTransport(ctx, cfg, auth)
	session := &neoPiCatalogSession{}
	if key, ok := neoPiCatalogSessionKey(selection); ok {
		value, _ := neoPiModelsDevSessions.LoadOrStore(key, session)
		session = value.(*neoPiCatalogSession)
	}
	session.mu.Lock()
	fetch := session.inflight
	if fetch == nil {
		fetch = &neoPiCatalogFetch{done: make(chan struct{})}
		session.inflight = fetch
		cached, etag := session.payload, session.etag
		// The shared request outlives the caller that started it; it keeps
		// the address in force when it began.
		url := *neoPiModelsDevURL.Load()
		go func(ctx context.Context) {
			payload, nextETag, err := neoPiFetchModelsDevPayload(ctx, selection, url, cached, etag)
			session.mu.Lock()
			if err == nil {
				session.payload, session.etag = payload, nextETag
			}
			session.inflight = nil
			fetch.payload, fetch.err = payload, err
			session.mu.Unlock()
			close(fetch.done)
		}(context.WithoutCancel(ctx))
	}
	session.mu.Unlock()
	select {
	case <-fetch.done:
		if fetch.err == nil {
			return fetch.payload
		}
		log.WithError(fetch.err).Debug("models.dev catalog unavailable")
	case <-ctx.Done():
	}
	session.mu.Lock()
	defer session.mu.Unlock()
	return session.payload
}

// liveReferencesDigest is the content digest of the models.dev payload the
// live references were last built from.
var liveReferencesDigest struct {
	sync.Mutex
	sum [32]byte
}

// reregisterAfterLiveReferences re-registers the accounts whose published
// rosters the live references enrich; tests replace it with
// setReregisterAfterLiveReferences.
var reregisterAfterLiveReferences atomic.Pointer[func(*Service)]

func init() {
	reregister := (*Service).reregisterNeoPiDiscovered
	reregisterAfterLiveReferences.Store(&reregister)
}

// setReregisterAfterLiveReferences replaces the re-registration hook and
// returns the previous one.
func setReregisterAfterLiveReferences(hook func(*Service)) func(*Service) {
	return *reregisterAfterLiveReferences.Swap(&hook)
}

// refreshLiveModelReferences refetches the models.dev catalog over the
// server's own route (revalidated with its ETag) and makes it the live
// reference that fills limits and prices no provider or bundled row knows.
// When its content changed, the accounts it enriches are re-registered so
// their published models pick it up now rather than at their next listing.
func (s *Service) refreshLiveModelReferences(ctx context.Context) {
	var cfg *config.Config
	if s != nil {
		s.cfgMu.RLock()
		cfg = s.cfg
		s.cfgMu.RUnlock()
	}
	reregister := *reregisterAfterLiveReferences.Load()
	payload := neoPiFetchModelsDev(ctx, cfg, nil)
	if len(payload) == 0 {
		return
	}
	sum := sha256.Sum256(payload)
	liveReferencesDigest.Lock()
	changed := sum != liveReferencesDigest.sum && registry.SetLiveModelsDevReferences(payload)
	if changed {
		liveReferencesDigest.sum = sum
	}
	liveReferencesDigest.Unlock()
	if changed {
		reregister(s)
	}
}

// reregisterNeoPiDiscovered re-registers every enabled account whose
// published roster the live references enrich: those a NeoPi discovery
// serves, xAI's discovered sign-ins and keys, and Claude and Codex accounts.
func (s *Service) reregisterNeoPiDiscovered() {
	if s == nil || s.coreManager == nil {
		return
	}
	for _, a := range s.coreManager.List() {
		if a == nil || a.Disabled {
			continue
		}
		enriched := xaiUsesModelDiscovery(a) || strings.EqualFold(a.Provider, "claude") || strings.EqualFold(a.Provider, "codex")
		for _, d := range neoPiDiscoveries {
			enriched = enriched || d.serves(a)
		}
		if enriched {
			s.refreshModelRegistrationForAuth(a)
		}
	}
}

// neoPiFetchModelsDevPayload is fetchCatalogPayload: a conditional GET of url
// that answers the cached payload on 304. It returns the payload and its ETag.
func neoPiFetchModelsDevPayload(ctx context.Context, selection helps.TransportSelection, url string, cached []byte, etag string) ([]byte, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("Accept", "application/zstd, application/json")
	req.Header.Set("User-Agent", openaiwire.NeoPiUserAgent)
	if cached != nil && etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	resp, err := selection.Client(ctx, 0).Do(req)
	if err != nil {
		return nil, "", err
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.WithError(errClose).Debug("models.dev catalog: close body")
		}
	}()
	if resp.StatusCode == http.StatusNotModified && cached != nil {
		return cached, etag, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, "", fmt.Errorf("models catalog fetch failed: %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, neoPiDiscoveryBodyLimit))
	if err != nil {
		return nil, "", err
	}
	if len(body) >= 4 && binary.LittleEndian.Uint32(body) == neoPiZstdMagic {
		decoder, errDecoder := zstd.NewReader(bytes.NewReader(body), zstd.WithDecoderMaxMemory(neoPiDiscoveryBodyLimit))
		if errDecoder != nil {
			return nil, "", errDecoder
		}
		body, err = io.ReadAll(io.LimitReader(decoder, neoPiDiscoveryBodyLimit))
		decoder.Close()
		if err != nil {
			return nil, "", err
		}
	}
	// JSON.parse: an unparseable catalog is a failed fetch.
	if !gjson.ValidBytes(body) {
		return nil, "", fmt.Errorf("models catalog is not JSON")
	}
	return body, resp.Header.Get("ETag"), nil
}

// fetchNeoPiSiliconFlowModels is SiliconFlow's fetchDynamicModels: the
// models.dev catalog first (optional enrichment), then the account's /models
// listing, joined by NeoPiSiliconFlowListing.
func fetchNeoPiSiliconFlowModels(ctx context.Context, cfg *config.Config, auth *coreauth.Auth, provider, key, base string) ([]*ModelInfo, error) {
	modelsDev := neoPiFetchModelsDev(ctx, cfg, auth)
	endpoint := base + "/models"
	body, err := neoPiDiscoveryGet(ctx, cfg, auth, provider, endpoint, key)
	if err != nil {
		return nil, err
	}
	models, err := registry.NeoPiSiliconFlowListing(provider, base, body, modelsDev)
	if err != nil {
		return nil, fmt.Errorf("%s models: %s: %w", provider, endpoint, err)
	}
	return models, nil
}
