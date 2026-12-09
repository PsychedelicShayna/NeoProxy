package openaiwire

import (
	"encoding/json"
	"errors"
	"os"
	"regexp"
	"strings"
	"sync"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/codexwire"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/cursorwire"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/jsjson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/tidwall/gjson"
)

// chainStaleFailureLimit is OPENAI_RESPONSES_CHAIN_STALE_FAILURE_LIMIT.
const chainStaleFailureLimit = 3

var (
	previousResponseMention = regexp.MustCompile(`(?i)previous[ _]?response`)
	staleBaselineMention    = regexp.MustCompile(`(?i)not[ _]?found|invalid|expired|stale|unsupported`)
	zeroDataRetention       = regexp.MustCompile(`(?i)zero[ _-]?data[ _-]?retention`)
	promptBlocked           = regexp.MustCompile(`(?i)invalid_prompt|Request blocked`)
)

// ResponsesRecordKey is the provider-session key of an openai-responses
// provider's record (OPENAI_RESPONSES_PROVIDER_SESSION_STATE_PREFIX + provider).
func ResponsesRecordKey(provider string) string { return "openai-responses:" + provider }

// StatefulEnabled is isOpenAIResponsesStatefulEnabled for a gateway request:
// on by default only against the official OpenAI API, since chaining forces
// store:true and third-party Responses proxies ignore or reject
// previous_response_id; PI_OPENAI_STATEFUL overrides the default. A host that
// stores server-side only when storage is opted in never chains: NeoProxy
// does not opt in (storesResponsesServerSide's default).
func StatefulEnabled(compat *registry.NeoPiCompat) bool {
	if compat == nil || compat.StoreResponses {
		return false
	}
	return envFlag(os.Getenv("PI_OPENAI_STATEFUL"), compat.OfficialEndpoint)
}

// envFlag is parseFlag: the default when unset or empty, else whether value
// is one of NeoPi's truthy spellings.
func envFlag(value string, def bool) bool {
	if value == "" {
		return def
	}
	switch value {
	case "1", "Y", "y", "TRUE", "true", "YES", "yes", "ON", "on":
		return true
	}
	return false
}

// ResponsesRecord is the stateful-chaining part of
// OpenAIResponsesProviderSessionState: one chain per endpoint, model and
// routing session.
type ResponsesRecord struct {
	mu     sync.Mutex
	chains map[string]*Chain
}

// NewResponsesRecord returns an empty record.
func NewResponsesRecord() *ResponsesRecord { return &ResponsesRecord{chains: map[string]*Chain{}} }

// Chain is getOpenAIResponsesChainState: the chain for baseURL, model and
// routing session, created on first use.
func (r *ResponsesRecord) Chain(baseURL, modelID, sessionID string) *Chain {
	key := baseURL + "\x00" + modelID + "\x00" + sessionID
	r.mu.Lock()
	defer r.mu.Unlock()
	if chain, ok := r.chains[key]; ok {
		return chain
	}
	chain := &Chain{}
	r.chains[key] = chain
	return chain
}

// Close is the record's close(): every chain is forgotten.
func (r *ResponsesRecord) Close() {
	r.mu.Lock()
	r.chains = map[string]*Chain{}
	r.mu.Unlock()
}

// ResetAccount is resetOpenAIResponsesAccountScopedState: a stored response
// belongs to the account that created it, so every append baseline goes; the
// chaining circuit breaker is endpoint-scoped and stays. Each chain moves to
// a new epoch, so a turn the previous account started cannot publish its
// response as the new account's baseline when it finishes.
func (r *ResponsesRecord) ResetAccount() {
	r.mu.Lock()
	chains := make([]*Chain, 0, len(r.chains))
	for _, chain := range r.chains {
		chains = append(chains, chain)
	}
	r.mu.Unlock()
	for _, chain := range chains {
		chain.mu.Lock()
		chain.resetLocked()
		chain.epoch++
		chain.mu.Unlock()
	}
}

// Chain is OpenAIResponsesChainState: the last successful turn's wire params
// and replay-sanitized output, and the stale-baseline circuit breaker. epoch
// counts account resets; a turn's later updates apply only within the epoch
// it opened in.
type Chain struct {
	mu                sync.Mutex
	canAppend         bool
	lastParams        json.RawMessage
	lastResponseID    string
	lastResponseItems []json.RawMessage
	staleFailures     int
	disabled          bool
	epoch             uint64
}

func (c *Chain) accountEpoch() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.epoch
}

// resetLocked is resetOpenAIResponsesChainState: the server-side append
// baseline is forgotten, the failure history kept.
func (c *Chain) resetLocked() {
	c.canAppend = false
	c.lastParams = nil
	c.lastResponseID = ""
	c.lastResponseItems = nil
}

// open shapes the turn's first request from its full params: a chain still
// in service stores the response (platform chaining resolves stored
// responses only) and sends previous_response_id plus the delta input when
// the baseline strictly prefixes the request. It returns the full params as
// the turn will record them, the body to send, the previous response id the
// body carries, and whether the turn still belongs to this account epoch.
func (c *Chain) open(full []byte, epoch uint64) (params, body []byte, previousID string, current bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if epoch != c.epoch {
		return full, full, "", false
	}
	if c.disabled {
		return full, full, "", true
	}
	request := parseObject(full)
	request.set("store", jsjson.Marshal(true))
	params = request.bytes()
	if c.canAppend {
		if delta := codexwire.DeltaInput(c.lastParams, c.lastResponseItems, params); len(delta) > 0 && c.lastResponseID != "" {
			request.set("previous_response_id", jsjson.Marshal(c.lastResponseID))
			request.set("input", jsjson.Marshal(delta))
			return params, request.bytes(), c.lastResponseID, true
		}
		// History mutated or options changed: break the chain, replay in full.
		c.resetLocked()
	}
	return params, params, "", true
}

// rejected handles an error opening a chained request. It reports whether the
// server rejected the baseline; then the chain is reset (disabled outright on
// Zero Data Retention, otherwise counted toward the breaker) and replay holds
// the full params to retry with: still stored unless the org keeps nothing.
func (c *Chain) rejected(err error, params []byte, epoch uint64) (replay []byte, ok bool) {
	var httpErr *HTTPError
	if !errors.As(err, &httpErr) {
		return nil, false
	}
	message := httpErr.Error()
	code := gjson.GetBytes(httpErr.Body, "error.code").String()
	zdr := previousResponseMention.MatchString(message) && zeroDataRetention.MatchString(message)
	blocked := code == "invalid_prompt" || promptBlocked.MatchString(message)
	stale := code == "previous_response_not_found" || previousResponseMention.MatchString(message) && staleBaselineMention.MatchString(message)
	if !zdr && !blocked && !stale {
		return nil, false
	}
	c.mu.Lock()
	if c.epoch == epoch {
		c.resetLocked()
		if zdr {
			c.disabled = true
			c.staleFailures = chainStaleFailureLimit
		} else {
			c.staleFailures++
			if c.staleFailures >= chainStaleFailureLimit {
				c.disabled = true
			}
		}
	}
	c.mu.Unlock()
	request := parseObject(params)
	request.set("store", jsjson.Marshal(!zdr))
	return request.bytes(), true
}

// complete records a successful turn: its full params always, and its
// response as the append baseline only when every native output item survives
// replay sanitization. Only a successful chained turn clears the breaker. A
// turn from an earlier epoch (another account) records nothing.
func (c *Chain) complete(params []byte, output *chainOutput, chained, supportsImageDetailOriginal bool, epoch uint64) {
	replayable := codexwire.SanitizeAssistantReplay(output.items, supportsImageDetailOriginal)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.epoch != epoch {
		return
	}
	c.lastParams = params
	if replayable != nil && output.responseID != "" && len(replayable) == len(output.items) {
		c.lastResponseID = output.responseID
		c.lastResponseItems = replayable
		c.canAppend = true
		if chained {
			c.staleFailures = 0
		}
		return
	}
	c.canAppend = false
	c.lastResponseID = ""
	c.lastResponseItems = nil
}

// fail forgets the baseline after a turn that did not complete in its epoch.
func (c *Chain) fail(epoch uint64) {
	c.mu.Lock()
	if c.epoch == epoch {
		c.resetLocked()
	}
	c.mu.Unlock()
}

// chainOutput collects what processResponsesStream reports for the chain: the
// response id and each native output item as response.output_item.done
// delivers it, function-call arguments made replayable.
type chainOutput struct {
	responseID string
	items      []json.RawMessage
	streamed   map[string]*strings.Builder
	done       map[string]string
}

func (o *chainOutput) reset() {
	*o = chainOutput{streamed: map[string]*strings.Builder{}, done: map[string]string{}}
}

func (o *chainOutput) observe(event gjson.Result) {
	switch event.Get("type").String() {
	case "response.created":
		if id := event.Get("response.id"); id.Type == gjson.String {
			o.responseID = id.String()
		}
	case "response.function_call_arguments.delta":
		key := event.Get("item_id").String()
		if o.streamed[key] == nil {
			o.streamed[key] = &strings.Builder{}
		}
		o.streamed[key].WriteString(event.Get("delta").String())
	case "response.function_call_arguments.done":
		if args := event.Get("arguments"); args.Type == gjson.String {
			o.done[event.Get("item_id").String()] = args.String()
		}
	case "response.output_item.done":
		item := event.Get("item")
		if !item.IsObject() {
			return
		}
		native := json.RawMessage(item.Raw)
		if item.Get("type").String() == "function_call" {
			native = o.replayableCall(item)
		}
		o.items = append(o.items, native)
	case "response.completed", "response.incomplete", "response.done":
		if id := event.Get("response.id"); id.Type == gjson.String && id.String() != "" {
			o.responseID = id.String()
		}
	}
}

// replayableCall is the function_call branch's
// replayableToolCallArguments(item.arguments, args): arguments that parse
// stay as sent; unparsable ones are replaced by the repaired arguments the
// tool ran with, unless repair failed too.
func (o *chainOutput) replayableCall(item gjson.Result) json.RawMessage {
	raw := item.Get("arguments")
	if raw.Type == gjson.String && json.Valid([]byte(raw.String())) {
		return json.RawMessage(item.Raw)
	}
	key := item.Get("id").String()
	if key == "" {
		key = item.Get("call_id").String()
	}
	var executed any
	switch done := o.done[key]; {
	case strings.TrimSpace(done) != "":
		executed = cursorwire.ParseToolCallArguments(done)
	case raw.Type == gjson.String && raw.String() != "":
		executed = cursorwire.ParseToolCallArguments(raw.String())
	default:
		text := ""
		if streamed := o.streamed[key]; streamed != nil {
			text = streamed.String()
		}
		executed = cursorwire.ParseToolCallArguments(text)
	}
	if diagnostic, ok := executed.(*cursorwire.JSONObject); ok {
		if _, failed := diagnostic.Get("__parseError"); failed {
			return json.RawMessage(item.Raw)
		}
	}
	call := parseObject([]byte(item.Raw))
	call.set("arguments", jsjson.Marshal(cursorwire.StringifyJSON(executed)))
	return call.bytes()
}
