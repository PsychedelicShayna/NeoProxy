package neopool_test

import (
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/neopool"
)

// An Azure OpenAI key keeps what NeoPi reads from AZURE_OPENAI_*: a resource
// name becomes the account's endpoint and the API version and deployment map
// ride in its credential. Nothing is probed. Naming an arbitrary endpoint
// sends requests there, so only an administrator may.
func TestAzureKeyCarriesEndpointVersionAndDeployments(t *testing.T) {
	f := newAccessFixture(t)
	t.Cleanup(neopool.SetAccessTransportForTest(refuseTransport{t}))
	itemOf(t, f.json("owner-a", "POST", "/v8/neo/access/api-key",
		`{"provider":"azure","apiKey":"azure-key-0123","fields":{"resource":" contoso ","apiVersion":"2025-04-01-preview","deployments":"gpt-5.5=prod-gpt55"}}`, 201))
	cfg, err := os.ReadFile(f.cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`base-url: https://contoso.openai.azure.com/openai/v1`,
		`api-key: '{"apiKey":"azure-key-0123","apiVersion":"2025-04-01-preview","deployments":"gpt-5.5=prod-gpt55"}'`,
	} {
		if !strings.Contains(string(cfg), want) {
			t.Fatalf("engine config lacks %s:\n%s", want, cfg)
		}
	}

	endpoint := `{"provider":"azure","apiKey":"azure-key-4567","fields":{"resource":"https://contoso-eu.cognitiveservices.azure.com/openai/v1/"}}`
	if w := f.do("owner-a", "POST", "/v8/neo/access/api-key", []byte(endpoint), ""); w.Code != http.StatusForbidden {
		t.Fatalf("a contributor named an endpoint: %d %s", w.Code, w.Body.String())
	}
	itemOf(t, f.json("admin", "POST", "/v8/neo/access/api-key", endpoint, 201))
	if cfg, err = os.ReadFile(f.cfgPath); err != nil {
		t.Fatal(err)
	}
	if want := "base-url: https://contoso-eu.cognitiveservices.azure.com/openai/v1\n"; !strings.Contains(string(cfg), want) {
		t.Fatalf("engine config lacks %s:\n%s", want, cfg)
	}

	for body, reason := range map[string]string{
		`{"provider":"azure","apiKey":"k","fields":{}}`:                                      "Enter the Azure OpenAI resource name.",
		`{"provider":"azure","apiKey":"k","fields":{"resource":"contoso.openai.azure.com"}}`: "such as my-resource",
	} {
		if w := f.do("owner-a", "POST", "/v8/neo/access/api-key", []byte(body), ""); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), reason) {
			t.Errorf("%s: %d %s", body, w.Code, w.Body.String())
		}
	}
}
