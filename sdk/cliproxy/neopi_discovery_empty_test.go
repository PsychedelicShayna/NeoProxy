package cliproxy

import (
	"testing"
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// A successful empty roster leaves the known catalog served (the union of an
// empty listing and the known models is the known models) and is retried at
// the failure cadence, not cached for the full TTL (model-manager.ts).
func TestNeoPiDiscoveryRetriesEmptyRosterEarly(t *testing.T) {
	d := &neoPiDiscovery{provider: "x", ttl: 2 * time.Hour, retry: 5 * time.Minute, bundled: func(*coreauth.Auth) []*ModelInfo { return []*ModelInfo{{ID: "seed"}} },
		entries: map[string]*neoPiDiscoveryEntry{}}
	auth := &coreauth.Auth{ID: "a", Provider: "x"}
	now := time.Now()
	d.entries["a"] = &neoPiDiscoveryEntry{models: []*ModelInfo{}, fetchedAt: now}
	if models, stale := d.models(auth, now.Add(time.Minute)); len(models) != 1 || models[0].ID != "seed" || stale {
		t.Fatalf("within the retry window: %v, stale=%v; want the known catalog, fresh", models, stale)
	}
	if models, stale := d.models(auth, now.Add(6*time.Minute)); len(models) != 1 || !stale {
		t.Fatalf("after the retry window: %d models, stale=%v; want the known catalog and stale", len(models), stale)
	}
	d.entries["a"] = &neoPiDiscoveryEntry{models: []*ModelInfo{{ID: "m"}}, fetchedAt: now}
	if _, stale := d.models(auth, now.Add(6*time.Minute)); stale {
		t.Fatal("a non-empty roster keeps the full TTL")
	}
}
