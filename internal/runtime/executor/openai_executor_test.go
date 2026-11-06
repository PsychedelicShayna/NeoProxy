package executor

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/neopisession"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	"github.com/tidwall/gjson"
)

// openAIGatewayReply is one scripted upstream answer: a Responses SSE stream,
// or a JSON body with its status.
type openAIGatewayReply struct {
	Status int               `json:"status"`
	Events []json.RawMessage `json:"events"`
	Body   string            `json:"body"`
}

func (r openAIGatewayReply) write(w http.ResponseWriter) {
	if r.Events == nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(r.Status)
		_, _ = io.WriteString(w, r.Body)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(r.Status)
	for _, event := range r.Events {
		_, _ = io.WriteString(w, "event: "+gjson.GetBytes(event, "type").String()+"\ndata: "+string(event)+"\n\n")
	}
}

// openAIGatewayCapture is ../../openaiwire/testdata/neopi_openai_gateway.json.gz:
// NeoPi's OWN auth gateway serving several turns per scenario through one
// gateway instance, so its server-owned session store and the
// previous_response_id chain it carries persist across turns.
type openAIGatewayCapture struct {
	APIKey  string `json:"apiKey"`
	Results []struct {
		Name  string            `json:"name"`
		Env   map[string]string `json:"env"`
		Turns []struct {
			Route    string               `json:"route"`
			Body     string               `json:"body"`
			Replies  []openAIGatewayReply `json:"replies"`
			Upstream []struct {
				URL     string            `json:"url"`
				Headers map[string]string `json:"headers"`
				Body    string            `json:"body"`
			} `json:"upstream"`
			Reply string `json:"reply"`
		} `json:"turns"`
	} `json:"results"`
}

type openAIGatewayRecorded struct {
	uri     string
	headers http.Header
	body    string
}

// openAIGatewayServer answers from the queue set for the current turn and
// records every request.
type openAIGatewayServer struct {
	mu       sync.Mutex
	queue    []openAIGatewayReply
	recorded []openAIGatewayRecorded
}

func (s *openAIGatewayServer) turn(replies []openAIGatewayReply) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queue = append(replies[:0:0], replies...)
	s.recorded = nil
}

func (s *openAIGatewayServer) requests() []openAIGatewayRecorded {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]openAIGatewayRecorded(nil), s.recorded...)
}

func (s *openAIGatewayServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	s.mu.Lock()
	s.recorded = append(s.recorded, openAIGatewayRecorded{uri: r.RequestURI, headers: r.Header.Clone(), body: string(body)})
	var reply openAIGatewayReply
	ok := len(s.queue) > 0
	if ok {
		reply, s.queue = s.queue[0], s.queue[1:]
	}
	s.mu.Unlock()
	if !ok {
		w.WriteHeader(599)
		_, _ = io.WriteString(w, "no scripted reply")
		return
	}
	reply.write(w)
}

// openAIClientTurn is what a client read: the chat turn, or for a Responses
// client the output text and the error.
type openAIClientTurn struct {
	Chat amazonBedrockTurn
	Text string
}

func runOpenAITurn(t *testing.T, exec *NeoPiResponsesExecutor, auth *cliproxyauth.Auth, route, body string, info *registry.ModelInfo) openAIClientTurn {
	t.Helper()
	format := sdktranslator.FormatOpenAI
	if route == "responses" {
		format = sdktranslator.FormatOpenAIResponse
	}
	req := cliproxyexecutor.Request{Model: gjson.Get(body, "model").String(), Payload: []byte(body),
		Metadata: map[string]any{"cliproxy.resolved_api_key_model_info": info}}
	stream := gjson.Get(body, "stream").Bool()
	opts := cliproxyexecutor.Options{SourceFormat: format, Stream: stream, OriginalRequest: []byte(body)}
	if !stream {
		resp, err := exec.Execute(context.Background(), auth, req, opts)
		if err != nil {
			return openAIClientTurn{Chat: amazonBedrockTurn{Error: err.Error()}}
		}
		return openAIClientTurn{Chat: amazonBedrockTurn{Content: gjson.GetBytes(resp.Payload, "choices.0.message.content").String(),
			Finish: gjson.GetBytes(resp.Payload, "choices.0.finish_reason").String()}}
	}
	result, err := exec.ExecuteStream(context.Background(), auth, req, opts)
	if err != nil {
		return openAIClientTurn{Chat: amazonBedrockTurn{Error: err.Error()}}
	}
	var lines []string
	var failure error
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			failure = chunk.Err
			continue
		}
		lines = append(lines, strings.Split(string(chunk.Payload), "\n")...)
	}
	if failure != nil {
		return openAIClientTurn{Chat: amazonBedrockTurn{Error: failure.Error()}}
	}
	if route == "responses" {
		return openAIClientTurn{Text: openAIResponsesText(lines)}
	}
	return openAIClientTurn{Chat: summarizeAmazonBedrockStream(lines)}
}

// openAIResponsesText is the output text a Responses SSE client assembles.
func openAIResponsesText(lines []string) string {
	var text strings.Builder
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		event := gjson.Parse(strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		if event.Get("type").String() == "response.output_text.delta" {
			text.WriteString(event.Get("delta").String())
		}
	}
	return text.String()
}

// openAIClientWant is the client turn NeoPi's gateway answered with. NeoPi
// streams a failure after its 200 and appends the path of a request dump it
// wrote to its own log directory, which has no counterpart.
func openAIClientWant(route, body, reply string) openAIClientTurn {
	if route == "responses" {
		return openAIClientTurn{Text: openAIResponsesText(strings.Split(reply, "\n"))}
	}
	if !gjson.Get(body, "stream").Bool() {
		return openAIClientTurn{Chat: amazonBedrockTurn{Content: gjson.Get(reply, "choices.0.message.content").String(),
			Finish: gjson.Get(reply, "choices.0.finish_reason").String()}}
	}
	want := summarizeAmazonBedrockStream(strings.Split(reply, "\n"))
	if want.Error != "" {
		message, _, _ := strings.Cut(want.Error, "\nraw-http-request=")
		want = amazonBedrockTurn{Error: message}
	}
	return openAIClientTurn{Chat: want}
}

// Every turn of every scenario reaches OpenAI exactly as NeoPi's gateway sent
// it through one long-lived gateway: the full first turn, previous_response_id
// with only the appended items once the baseline holds, a full replay after
// edited history or changed options, the single full-history retry after a
// stale, blocked or Zero Data Retention rejection, the breaker after three
// stale baselines, separate chains per client key, and branch isolation for
// derived keys. The client reads what NeoPi's gateway answered with.
func TestOpenAIMatchesNeoPiGateway(t *testing.T) {
	raw, err := os.ReadFile("../../openaiwire/testdata/neopi_openai_gateway.json.gz")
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
	for _, info := range registry.ResponsesModels(registry.ResponsesOpenAI, "openai", "openai", nil) {
		models[info.ID] = info
	}
	saved := neoPiGatewaySessions
	t.Cleanup(func() { neoPiGatewaySessions = saved })
	for _, tc := range capture.Results {
		t.Run(tc.Name, func(t *testing.T) {
			t.Setenv("PI_OPENAI_STATEFUL", tc.Env["PI_OPENAI_STATEFUL"])
			// One gateway instance per scenario: a fresh session store.
			neoPiGatewaySessions = neopisession.NewStore(neopisession.MaxSessions)
			upstream := &openAIGatewayServer{}
			server := httptest.NewServer(upstream)
			t.Cleanup(server.Close)
			exec := NewNeoPiResponsesExecutor(registry.ResponsesOpenAI, &config.Config{})
			// The gateway serves every turn through streamSimple.
			exec.StreamSimple = true
			auth := &cliproxyauth.Auth{ID: "openai-test", Provider: registry.ResponsesOpenAI,
				Attributes: map[string]string{"api_key": capture.APIKey, "base_url": server.URL + "/v1"}}
			for index, turn := range tc.Turns {
				info := models[gjson.Get(turn.Body, "model").String()]
				if info == nil {
					t.Fatalf("turn %d: no catalog row %s", index+1, gjson.Get(turn.Body, "model").String())
				}
				upstream.turn(turn.Replies)
				got := runOpenAITurn(t, exec, auth, turn.Route, turn.Body, info)
				requests := upstream.requests()
				if tc.Name == "responses-reasoning-tool" && index == 1 {
					// NeoPi's Responses route stamps every echoed assistant turn
					// stopReason "stop", so transformMessages reads a tool-using
					// turn as abandoned and strips its reasoning signature: the
					// encrypted reasoning never replays, the baseline cannot
					// match and NeoPi resends the whole history. The proxy keeps
					// the echoed reasoning and tool items, so the baseline holds
					// and only the tool output is sent.
					if len(requests) != 1 || gjson.Get(requests[0].body, "previous_response_id").String() != "resp_1" ||
						gjson.Get(requests[0].body, "input").Raw != `[{"type":"function_call_output","call_id":"call_1","output":"found"}]` {
						t.Fatalf("turn 2 did not chain the tool output onto resp_1: %+v", requests)
					}
					continue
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
					if request.body != want.Body {
						t.Errorf("turn %d request %d body:\n got %s\nwant %s", index+1, i, request.body, want.Body)
					}
					for name, value := range want.Headers {
						if gotValue := request.headers.Get(name); gotValue != value {
							t.Errorf("turn %d request %d %s = %q, NeoPi %q", index+1, i, name, gotValue, value)
						}
					}
				}
				// The chat framing (chunk boundaries, usage details) is the
				// proxy's shared Responses translation; the turn the client
				// assembles is NeoPi's.
				if want := openAIClientWant(turn.Route, turn.Body, turn.Reply); !reflect.DeepEqual(openAIClientView(got), openAIClientView(want)) {
					t.Errorf("turn %d client:\n got %+v\nwant %+v", index+1, openAIClientView(got), openAIClientView(want))
				}
			}
		})
	}
}

// openAIClientView is what a client assembles from a turn: its text,
// reasoning, tool calls, finish reason, or the error. Three differences
// belong to the proxy's shared layers, not to the provider port: NeoPi's
// chat route encodes a tool call id as call_id|item_id where the shared
// Responses translation sends the call_id (replay drops the item id either
// way); the translation closes a reasoning summary part with a blank line;
// and NeoPi's gateway restates an upstream failure in its own words inside a
// 200 stream, where the proxy surfaces the upstream error itself so it can
// fail over to another credential. The upstream message must still match.
func openAIClientView(turn openAIClientTurn) openAIClientTurn {
	chat := turn.Chat
	calls := make([]string, len(chat.ToolCalls))
	for i, call := range chat.ToolCalls {
		id, rest, _ := strings.Cut(call, " ")
		id, _, _ = strings.Cut(id, "|")
		calls[i] = id + " " + rest
	}
	return openAIClientTurn{Text: turn.Text, Chat: amazonBedrockTurn{Content: chat.Content, Reasoning: strings.TrimRight(chat.Reasoning, "\n"),
		Finish: chat.Finish, ToolCalls: calls, Error: openAIUpstreamMessage(chat.Error)}}
}

// openAIUpstreamMessage is the upstream error message a failure carries: the
// proxy's upstream JSON body, or NeoPi's "<status> <message>" first line.
func openAIUpstreamMessage(failure string) string {
	if failure == "" {
		return ""
	}
	if message := gjson.Get(failure, "error.message"); message.Exists() {
		return message.String()
	}
	first, _, _ := strings.Cut(failure, "\n")
	if status, message, ok := strings.Cut(first, " "); ok && len(status) == 3 && strings.Trim(status, "0123456789") == "" {
		return message
	}
	return first
}
