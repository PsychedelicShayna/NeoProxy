package cliproxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// An xAI sign-in already registered with a newly announced model the catalog
// does not know (no limits, as grok-4.6 was) publishes that model's limits as
// soon as a models.dev refresh brings them: the refresh re-registers the
// account and the registry serves the enriched model.
func TestLiveReferenceRefreshUpdatesAnAlreadyRegisteredModel(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"groq":{"models":{"grok-live-integration":{"tool_call":true,"limit":{"context":512000,"output":64000},"cost":{"input":2,"output":8}}}}}`))
	}))
	defer server.Close()
	previousURL := neoPiModelsDevURL
	neoPiModelsDevURL = server.URL
	resetNeoPiModelsDevSessions()
	liveReferencesDigest.Lock()
	liveReferencesDigest.sum = [32]byte{}
	liveReferencesDigest.Unlock()
	t.Cleanup(func() {
		neoPiModelsDevURL = previousURL
		resetNeoPiModelsDevSessions()
	})

	manager := coreauth.NewManager(nil, nil, nil)
	auth := &coreauth.Auth{ID: "xai-live-integration", Provider: "xai", Status: coreauth.StatusActive, Attributes: map[string]string{"auth_kind": "oauth"}}
	if _, err := manager.Register(context.Background(), auth); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })
	setXAICatalog(t, auth, &xaiModelCatalogEntry{fetchedAt: time.Now(), models: []executor.XAIListedModel{{ID: "grok-live-integration"}}})
	s := &Service{cfg: &config.Config{}, coreManager: manager}

	published := func() *ModelInfo {
		for _, model := range registry.GetGlobalRegistry().GetModelsForClient(auth.ID) {
			if model.ID == "grok-live-integration" {
				return model
			}
		}
		return nil
	}
	s.refreshModelRegistrationForAuth(auth)
	before := published()
	if before == nil || before.ContextLength != 0 {
		t.Fatalf("before the refresh: %+v, want the announced model with unknown limits", before)
	}
	s.refreshLiveModelReferences(context.Background())
	after := published()
	if after == nil || after.ContextLength != 512000 || after.MaxCompletionTokens != 64000 {
		t.Fatalf("after the refresh: %+v, want models.dev's 512000/64000", after)
	}
}
