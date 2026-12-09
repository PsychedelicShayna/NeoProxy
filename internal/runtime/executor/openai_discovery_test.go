package executor

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// An OpenAI key's discovery lists GET /models with its bearer and returns
// every known model, including one the listing leaves out, plus every
// announced id, the new one with the limits the listing reports.
func TestOpenAIDiscoveryListsWithTheKeyAndKeepsTheKnownCatalog(t *testing.T) {
	seeds := registry.ResponsesSeed(registry.ResponsesOpenAI)
	var gotPath, gotAuth string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotAuth = r.URL.Path, r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"`+seeds[0].ID+`","object":"model"},{"id":"gpt-next-preview","object":"model","context_length":600000,"max_completion_tokens":96000}]}`)
	}))
	defer server.Close()
	auth := &cliproxyauth.Auth{ID: "openai-discovery", Provider: registry.ResponsesOpenAI, Attributes: map[string]string{"api_key": "sk-discovery", "base_url": server.URL + "/v1"}}
	models, err := FetchResponsesModels(context.Background(), &config.Config{}, auth)
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != "/v1/models" || gotAuth != "Bearer sk-discovery" {
		t.Fatalf("discovery sent %s with %q", gotPath, gotAuth)
	}
	byID := map[string]*registry.ModelInfo{}
	for _, model := range models {
		byID[model.ID] = model
	}
	if len(models) != len(seeds)+1 {
		t.Fatalf("models = %d, want every known model plus the new one (%d)", len(models), len(seeds)+1)
	}
	if missing := seeds[len(seeds)-1].ID; byID[missing] == nil {
		t.Errorf("known model %s left out of the listing was dropped", missing)
	}
	added := byID["gpt-next-preview"]
	if added == nil || added.ContextLength != 600000 || added.MaxCompletionTokens != 96000 || added.OwnedBy != "openai" {
		t.Fatalf("announced model = %+v", added)
	}
}
