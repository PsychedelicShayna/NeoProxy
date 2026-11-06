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
// client the output text, its computer calls and the error.
type openAIClientTurn struct {
	Chat     amazonBedrockTurn
	Text     string
	Computer []string
}

// openAIResponsesComputerCalls are the computer_call items a Responses SSE
// client receives as done.
func openAIResponsesComputerCalls(lines []string) []string {
	var calls []string
	for _, line := range lines {
		event := gjson.Parse(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "data:")))
		if event.Get("type").String() == "response.output_item.done" && event.Get("item.type").String() == "computer_call" {
			calls = append(calls, event.Get("item").Raw)
		}
	}
	return calls
}

func runOpenAITurn(ctx context.Context, t *testing.T, exec *NeoPiResponsesExecutor, auth *cliproxyauth.Auth, route, body string, info *registry.ModelInfo) openAIClientTurn {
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
		resp, err := exec.Execute(ctx, auth, req, opts)
		if err != nil {
			return openAIClientTurn{Chat: amazonBedrockTurn{Error: err.Error()}}
		}
		return openAIClientTurn{Chat: amazonBedrockTurn{Content: gjson.GetBytes(resp.Payload, "choices.0.message.content").String(),
			Finish: gjson.GetBytes(resp.Payload, "choices.0.finish_reason").String()}}
	}
	result, err := exec.ExecuteStream(ctx, auth, req, opts)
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
		return openAIClientTurn{Text: openAIResponsesText(lines), Computer: openAIResponsesComputerCalls(lines)}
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
		lines := strings.Split(reply, "\n")
		return openAIClientTurn{Text: openAIResponsesText(lines), Computer: openAIResponsesComputerCalls(lines)}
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
				got := runOpenAITurn(context.Background(), t, exec, auth, turn.Route, turn.Body, info)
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
	return openAIClientTurn{Text: turn.Text, Computer: turn.Computer, Chat: amazonBedrockTurn{Content: chat.Content, Reasoning: strings.TrimRight(chat.Reasoning, "\n"),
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

// openAIChatTurn streams one chat turn through exec with metadata set; the
// upstream records what was sent.
func openAIChatTurn(t *testing.T, exec *NeoPiResponsesExecutor, auth *cliproxyauth.Auth, body string, metadata map[string]any) {
	t.Helper()
	var info *registry.ModelInfo
	for _, row := range registry.ResponsesModels(registry.ResponsesOpenAI, "openai", "openai", nil) {
		if row.ID == gjson.Get(body, "model").String() {
			info = row
		}
	}
	if metadata == nil {
		metadata = map[string]any{}
	}
	metadata["cliproxy.resolved_api_key_model_info"] = info
	req := cliproxyexecutor.Request{Model: gjson.Get(body, "model").String(), Payload: []byte(body), Metadata: metadata}
	result, err := exec.ExecuteStream(context.Background(), auth, req, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI, Stream: true, OriginalRequest: []byte(body)})
	if err != nil {
		t.Fatal(err)
	}
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			t.Fatal(chunk.Err)
		}
	}
}

func openAIReply(id string) openAIGatewayReply {
	return openAIGatewayReply{Status: 200, Events: []json.RawMessage{
		json.RawMessage(`{"type":"response.created","response":{"id":"` + id + `","status":"in_progress","output":[]}}`),
		json.RawMessage(`{"type":"response.output_item.done","output_index":0,"item":{"id":"msg_` + id + `","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"ok","annotations":[]}]}}`),
		json.RawMessage(`{"type":"response.completed","response":{"id":"` + id + `","status":"completed","output":[]}}`),
	}}
}

func openAITestSetup(t *testing.T, cfg *config.Config) (*NeoPiResponsesExecutor, *openAIGatewayServer, *cliproxyauth.Auth) {
	t.Helper()
	saved := neoPiGatewaySessions
	neoPiGatewaySessions = neopisession.NewStore(neopisession.MaxSessions)
	t.Cleanup(func() { neoPiGatewaySessions = saved })
	t.Setenv("PI_OPENAI_STATEFUL", "")
	upstream := &openAIGatewayServer{}
	server := httptest.NewServer(upstream)
	t.Cleanup(server.Close)
	exec := NewNeoPiResponsesExecutor(registry.ResponsesOpenAI, cfg)
	exec.StreamSimple = true
	auth := &cliproxyauth.Auth{ID: "openai-a", Provider: registry.ResponsesOpenAI, Attributes: map[string]string{"api_key": "sk-test", "base_url": server.URL + "/v1"}}
	return exec, upstream, auth
}

const (
	openAITurn1 = `{"model":"gpt-5.5","stream":true,"messages":[{"role":"user","content":"one"}]}`
	openAITurn2 = `{"model":"gpt-5.5","stream":true,"messages":[{"role":"user","content":"one"},{"role":"assistant","content":"ok"},{"role":"user","content":"two"}]}`
	openAITurn3 = `{"model":"gpt-5.5","stream":true,"messages":[{"role":"user","content":"one"},{"role":"assistant","content":"ok"},{"role":"user","content":"two"},{"role":"assistant","content":"ok"},{"role":"user","content":"three"}]}`
)

// Payload rules are the last word on every body the chain sends: the first
// full turn, the previous_response_id delta, and the full-history retry after
// a stale baseline. The chain itself compares the bodies before the rules, so
// a rule that removes or rewrites a field never breaks the append baseline.
func TestOpenAIPayloadRulesApplyLastOnEveryChainedBody(t *testing.T) {
	cfg := &config.Config{Payload: config.PayloadConfig{
		Override: []config.PayloadRule{{Models: []config.PayloadModelRule{{Name: "*"}}, Params: map[string]any{"store": false, "metadata.tag": "configured"}}},
		Filter:   []config.PayloadFilterRule{{Models: []config.PayloadModelRule{{Name: "*"}}, Params: []string{"prompt_cache_key"}}},
	}}
	exec, upstream, auth := openAITestSetup(t, cfg)
	stale := openAIGatewayReply{Status: 400, Body: `{"error":{"message":"Previous response with id 'resp_1' not found.","type":"invalid_request_error","param":"previous_response_id","code":"previous_response_not_found"}}`}
	var sent []string
	for _, turn := range []struct {
		body    string
		replies []openAIGatewayReply
	}{{openAITurn1, []openAIGatewayReply{openAIReply("resp_1")}}, {openAITurn2, []openAIGatewayReply{stale, openAIReply("resp_2")}}, {openAITurn3, []openAIGatewayReply{openAIReply("resp_3")}}} {
		upstream.turn(turn.replies)
		openAIChatTurn(t, exec, auth, turn.body, nil)
		for _, request := range upstream.requests() {
			sent = append(sent, request.body)
		}
	}
	if len(sent) != 4 {
		t.Fatalf("requests = %d, want full, chained, retry, chained", len(sent))
	}
	for i, body := range sent {
		if gjson.Get(body, "store").Bool() || gjson.Get(body, "metadata.tag").String() != "configured" || gjson.Get(body, "prompt_cache_key").Exists() {
			t.Errorf("request %d: payload rules did not win: %s", i, body)
		}
	}
	for i, want := range []string{"", "resp_1", "", "resp_2"} {
		if got := gjson.Get(sent[i], "previous_response_id").String(); got != want {
			t.Errorf("request %d previous_response_id = %q, want %q", i, got, want)
		}
	}
}

// A retained chain belongs to one downstream caller and one account: two
// callers with identical histories never chain onto each other's responses,
// and the same conversation on another account replays its history in full.
func TestOpenAIChainsStayWithTheirCallerAndAccount(t *testing.T) {
	exec, upstream, auth := openAITestSetup(t, &config.Config{})
	caller := func(name string) map[string]any { return map[string]any{cliproxyexecutor.CallerScopeMetadataKey: name} }
	previous := func(body string, metadata map[string]any, account *cliproxyauth.Auth, reply string) string {
		upstream.turn([]openAIGatewayReply{openAIReply(reply)})
		openAIChatTurn(t, exec, account, body, metadata)
		requests := upstream.requests()
		if len(requests) != 1 {
			t.Fatalf("requests = %d", len(requests))
		}
		return gjson.Get(requests[0].body, "previous_response_id").String()
	}
	previous(openAITurn1, caller("caller-a"), auth, "resp_a1")
	if got := previous(openAITurn2, caller("caller-b"), auth, "resp_b2"); got != "" {
		t.Errorf("caller B chained onto %q", got)
	}
	if got := previous(openAITurn2, caller("caller-a"), auth, "resp_a2"); got != "resp_a1" {
		t.Errorf("caller A previous_response_id = %q, want resp_a1", got)
	}
	other := &cliproxyauth.Auth{ID: "openai-b", Provider: auth.Provider, Attributes: auth.Attributes}
	if got := previous(openAITurn3, caller("caller-a"), other, "resp_a3"); got != "" {
		t.Errorf("another account chained onto %q", got)
	}
}
