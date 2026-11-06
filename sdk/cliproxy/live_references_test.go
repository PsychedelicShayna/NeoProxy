package cliproxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
)

// A models.dev refresh whose content changed re-registers the enriched
// accounts so their published models pick up the new limits and prices now;
// an identical refetch re-registers nothing.
func TestLiveReferenceRefreshReregistersOnlyOnChange(t *testing.T) {
	var mu sync.Mutex
	body := `{"groq":{"models":{"live-ref-test":{"tool_call":true,"limit":{"context":200000,"output":32000},"cost":{"input":1,"output":2}}}}}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		_, _ = w.Write([]byte(body))
	}))
	defer server.Close()
	previousURL, previousHook := neoPiModelsDevURL, reregisterAfterLiveReferences
	neoPiModelsDevURL = server.URL
	resetNeoPiModelsDevSessions()
	reregistered := 0
	reregisterAfterLiveReferences = func(*Service) { reregistered++ }
	t.Cleanup(func() {
		neoPiModelsDevURL, reregisterAfterLiveReferences = previousURL, previousHook
		resetNeoPiModelsDevSessions()
	})

	s := &Service{}
	s.refreshLiveModelReferences(context.Background())
	if reregistered != 1 || registry.LiveReference("live-ref-test") == nil {
		t.Fatalf("first refresh: reregistered %d, reference %v", reregistered, registry.LiveReference("live-ref-test"))
	}
	s.refreshLiveModelReferences(context.Background())
	if reregistered != 1 {
		t.Fatalf("identical refetch re-registered (%d)", reregistered)
	}
	mu.Lock()
	body = `{"groq":{"models":{"live-ref-test":{"tool_call":true,"limit":{"context":400000,"output":64000},"cost":{"input":1,"output":2}}}}}`
	mu.Unlock()
	s.refreshLiveModelReferences(context.Background())
	if reregistered != 2 || registry.LiveReference("live-ref-test").ContextWindow != 400000 {
		t.Fatalf("changed catalog: reregistered %d, context %d", reregistered, registry.LiveReference("live-ref-test").ContextWindow)
	}
}
