package executor

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"strings"
	"testing"

	azureauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/azure"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/openaiwire"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/tidwall/gjson"
)

// azureGatewayEndpoint is the address NeoPi's resolveAzureConfig picked for a
// scenario's AZURE_OPENAI_* settings.
func azureGatewayEndpoint(env map[string]string) string {
	if base := strings.TrimSpace(env["AZURE_OPENAI_BASE_URL"]); base != "" {
		return strings.TrimRight(base, "/")
	}
	return openaiwire.AzureResourceBaseURL(env["AZURE_OPENAI_RESOURCE_NAME"])
}

type azureLoopback func(*http.Request) (*http.Response, error)

func (f azureLoopback) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// Every Azure turn reaches the account's endpoint exactly as NeoPi's gateway
// sent it: the api-key header, the api-version query, the deployment the
// account maps the model to, and azure-openai-responses buildParams' body,
// for chat and Responses clients alike. The account carries the endpoint,
// API version and deployment map NeoPi reads from AZURE_OPENAI_*. The client
// reads what NeoPi's gateway answered with.
func TestAzureMatchesNeoPiGateway(t *testing.T) {
	raw, err := os.ReadFile("testdata/neopi_azure_gateway.json.gz")
	if err != nil {
		t.Fatal(err)
	}
	zr, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	var capture openAIGatewayCapture
	if err = json.NewDecoder(zr).Decode(&capture); err != nil {
		t.Fatal(err)
	}
	if len(capture.Results) == 0 {
		t.Fatal("capture has no scenarios")
	}
	models := map[string]*registry.ModelInfo{}
	for _, info := range registry.ResponsesModels(registry.ResponsesAzure, "azure", "openai-compatibility", nil) {
		models[info.ID] = info
	}
	if len(models) != 44 {
		t.Fatalf("azure catalog has %d rows, NeoPi's bundle 44", len(models))
	}
	for _, tc := range capture.Results {
		t.Run(tc.Name, func(t *testing.T) {
			upstream := &openAIGatewayServer{}
			server := httptest.NewServer(upstream)
			t.Cleanup(server.Close)
			loopback, errURL := url.Parse(server.URL)
			if errURL != nil {
				t.Fatal(errURL)
			}
			// The account names the endpoint NeoPi resolved (its host decides
			// computer-use support); every request is answered by the loopback.
			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", azureLoopback(func(req *http.Request) (*http.Response, error) {
				req = req.Clone(req.Context())
				req.URL.Scheme, req.URL.Host, req.Host = loopback.Scheme, loopback.Host, ""
				return http.DefaultTransport.RoundTrip(req)
			}))
			exec := NewNeoPiResponsesExecutor(registry.ResponsesAzure, &config.Config{})
			// The gateway serves every turn through streamSimple.
			exec.StreamSimple = true
			key := azureauth.Serialize(azureauth.Credential{APIKey: capture.APIKey, APIVersion: tc.Env["AZURE_OPENAI_API_VERSION"],
				Deployments: tc.Env["AZURE_OPENAI_DEPLOYMENT_NAME_MAP"]})
			auth := &cliproxyauth.Auth{ID: "azure-test", Provider: azureauth.Provider,
				Attributes: map[string]string{"api_key": key, "base_url": azureGatewayEndpoint(tc.Env), "compat_name": azureauth.Provider}}
			for index, turn := range tc.Turns {
				info := models[gjson.Get(turn.Body, "model").String()]
				if info == nil {
					t.Fatalf("turn %d: no catalog row %s", index+1, gjson.Get(turn.Body, "model").String())
				}
				upstream.turn(turn.Replies)
				got := runOpenAITurn(ctx, t, exec, auth, turn.Route, turn.Body, info)
				requests := upstream.requests()
				// NeoPi's Responses route stamps the echoed tool turn stopReason
				// "stop", so transformMessages reads it as abandoned and turns its
				// reasoning into <think> text. The proxy replays the client's
				// native reasoning item instead; everything else must match.
				replayed := func(body string) string { return body }
				if tc.Name == "responses-reasoning-tool-replay" {
					replayed = func(body string) string {
						return strings.Replace(body,
							`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"<think>\nThinking.\n</think>","annotations":[]}],"status":"completed"}`,
							`{"type":"reasoning","summary":[{"type":"summary_text","text":"Thinking."}],"encrypted_content":"enc_1"}`, 1)
					}
				}
				if len(requests) != len(turn.Upstream) {
					t.Fatalf("turn %d: requests = %d, NeoPi sent %d", index+1, len(requests), len(turn.Upstream))
				}
				for i, request := range requests {
					want := turn.Upstream[i]
					wantURL, errURL := url.Parse(want.URL)
					if errURL != nil {
						t.Fatal(errURL)
					}
					if request.uri != wantURL.RequestURI() {
						t.Errorf("turn %d request %d path = %s, NeoPi %s", index+1, i, request.uri, wantURL.RequestURI())
					}
					if wantBody := replayed(want.Body); request.body != wantBody {
						t.Errorf("turn %d request %d body:\n got %s\nwant %s", index+1, i, request.body, wantBody)
					}
					for name, value := range want.Headers {
						if name == "content-length" || name == "host" {
							continue
						}
						if gotValue := request.headers.Get(name); gotValue != value {
							t.Errorf("turn %d request %d %s = %q, NeoPi %q", index+1, i, name, gotValue, value)
						}
					}
					if request.headers.Get("Authorization") != "" {
						t.Errorf("turn %d request %d sent Authorization %q; Azure takes the key as api-key only", index+1, i, request.headers.Get("Authorization"))
					}
				}
				if want := openAIClientWant(turn.Route, turn.Body, turn.Reply); !reflect.DeepEqual(openAIClientView(got), openAIClientView(want)) {
					t.Errorf("turn %d client:\n got %+v\nwant %+v", index+1, openAIClientView(got), openAIClientView(want))
				}
			}
		})
	}
}
