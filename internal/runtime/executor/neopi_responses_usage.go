package executor

import (
	"encoding/json"
	"math"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/cursorwire"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/openaiwire"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// neoPiResponsesUsage reads a terminal Responses event's usage as NeoPi's
// populateResponsesUsageFromResponse does (openai-shared.ts): orchestration
// tokens are a separate bucket, and the primary totals already include them
// when the reported total sits closer to them than to primary plus
// orchestration. A report that excludes them adds them to the billed buckets.
func neoPiResponsesUsage(event []byte) (usage.Detail, bool) {
	detail, ok := helps.ParseCodexUsage(event)
	if !ok {
		return detail, ok
	}
	node := gjson.GetBytes(event, "response.usage")
	orchInput := node.Get("input_tokens_details.orchestration_input_tokens").Int()
	orchCached := node.Get("input_tokens_details.orchestration_input_cached_tokens").Int()
	orchOutput := node.Get("output_tokens_details.orchestration_output_tokens").Int()
	if orchInput+orchOutput <= 0 && orchCached <= 0 {
		return detail, ok
	}
	reportedIn, reportedOut := node.Get("input_tokens").Int(), node.Get("output_tokens").Int()
	total := node.Get("total_tokens")
	primary := float64(reportedIn + reportedOut)
	separate := primary + float64(orchInput+orchOutput)
	includes := total.Exists() && total.Type == gjson.Number && orchInput+orchOutput > 0 &&
		math.Abs(total.Float()-primary) <= math.Abs(total.Float()-separate)
	if includes {
		return detail, ok
	}
	orchCached = min(orchInput, orchCached)
	detail.InputTokens += orchInput
	detail.OutputTokens += orchOutput
	detail.CachedTokens += orchCached
	detail.CacheReadTokens += orchCached
	if total.Exists() && total.Type == gjson.Number {
		detail.TotalTokens = total.Int()
	} else {
		detail.TotalTokens = detail.InputTokens + detail.OutputTokens
	}
	detail.TokenBreakdown = usage.NewSubsetTokenBreakdown(detail.InputTokens, detail.CacheReadTokens, detail.CacheCreationTokens, detail.OutputTokens, detail.ReasoningTokens, detail.TotalTokens)
	return detail, ok
}

// restoreResponsesSourceFields puts back the request fields NeoPi's stream
// options carry and the Codex-shaped translation drops: sampling, the
// presence penalty, the output limit and an explicit reasoning summary
// (including null).
func restoreResponsesSourceFields(source, body []byte) []byte {
	root := gjson.ParseBytes(source)
	for _, path := range []string{"temperature", "top_p", "presence_penalty", "max_output_tokens"} {
		if value := root.Get(path); value.Type == gjson.Number && !gjson.GetBytes(body, path).Exists() {
			if next, err := sjson.SetRawBytes(body, path, []byte(value.Raw)); err == nil {
				body = next
			}
		}
	}
	if summary := root.Get("reasoning.summary"); summary.Exists() && (summary.Type == gjson.Null || summary.Type == gjson.String) {
		raw := []byte(summary.Raw)
		if summary.Type == gjson.String && summary.String() == "none" {
			raw = []byte("null")
		}
		if next, err := sjson.SetRawBytes(body, "reasoning.summary", raw); err == nil {
			body = next
		}
	}
	return body
}

// restoreNeoPiSourceIntent removes translator-only defaults while retaining
// fields and native user history explicitly supplied by a Responses client.
// A chat client reaches NeoPi's gateway as its own parse of the chat body, so
// the Codex translation's chat defaults are undone too. resolvedModel is the
// model the request runs as after alias resolution; a thinking suffix there
// (an alias such as muse-smart -> muse-spark-1.3(high)) is explicit intent.
func restoreNeoPiSourceIntent(from sdktranslator.Format, source []byte, resolvedModel string, conversation *openaiwire.Context, options *openaiwire.Options) {
	if from == sdktranslator.FormatOpenAIResponse {
		options.Include = nil
		for _, value := range gjson.GetBytes(source, "include").Array() {
			if value.Type == gjson.String {
				options.Include = append(options.Include, value.String())
			}
		}
		if gjson.GetBytes(source, "input").Type != gjson.String {
			return
		}
	} else {
		kept := options.Include[:0]
		for _, value := range options.Include {
			if value != "reasoning.encrypted_content" {
				kept = append(kept, value)
			}
		}
		options.Include = kept
	}
	if from == sdktranslator.FormatOpenAI {
		restoreChatSourceIntent(source, resolvedModel, conversation, options)
	}
	conversation.Input = openaiwire.NormalizeConstructedUserMessages(conversation.Input)
}

// restoreChatSourceIntent undoes the chat-to-Codex translation's defaults
// that NeoPi's chat parse (openai-chat-server.ts parseRequest) never sees:
// system messages become the context's system prompt rather than developer
// input items, no reasoning effort is requested unless the client named one,
// and a function tool is strict only by the client's own word.
func restoreChatSourceIntent(source []byte, resolvedModel string, conversation *openaiwire.Context, options *openaiwire.Options) {
	root := gjson.ParseBytes(source)
	if parsed, err := cursorwire.ParseOpenAIChat(source, func(string) string { return "" }); err == nil {
		// The translation emits one developer message item per system or
		// developer chat message, in order, and nothing else with that role.
		var roles []string
		for _, message := range root.Get("messages").Array() {
			if role := message.Get("role").String(); role == "system" || role == "developer" {
				roles = append(roles, role)
			}
		}
		var developerItems []int
		for index, item := range conversation.Input {
			parsedItem := gjson.ParseBytes(item)
			if parsedItem.Get("type").String() == "message" && parsedItem.Get("role").String() == "developer" {
				developerItems = append(developerItems, index)
			}
		}
		if len(roles) == len(developerItems) {
			drop := map[int]bool{}
			for i, role := range roles {
				if role == "system" {
					drop[developerItems[i]] = true
				}
			}
			kept := conversation.Input[:0:0]
			for index, item := range conversation.Input {
				if !drop[index] {
					kept = append(kept, item)
				}
			}
			conversation.Input = kept
			conversation.SystemPrompts = parsed.Context.SystemPrompt
		}
	}
	explicit := root.Get("reasoning_effort").Exists() || thinking.ParseSuffix(root.Get("model").String()).HasSuffix || thinking.ParseSuffix(resolvedModel).HasSuffix
	if !explicit {
		options.Effort, options.DisableReasoning = "", false
	}
	// The translation drops the sampling controls Codex rejects; NeoPi's chat
	// parse keeps them, preferring max_completion_tokens over max_tokens.
	number := func(paths ...string) *float64 {
		for _, path := range paths {
			if value := root.Get(path); value.Type == gjson.Number {
				n := value.Float()
				return &n
			}
		}
		return nil
	}
	if value := number("temperature"); value != nil {
		options.Temperature = value
	}
	if value := number("top_p"); value != nil {
		options.TopP = value
	}
	if value := number("presence_penalty"); value != nil {
		options.PresencePenalty = value
	}
	if value := number("max_completion_tokens", "max_tokens"); value != nil {
		options.MaxTokens = value
	}
	declared := map[string]bool{}
	for _, tool := range root.Get("tools").Array() {
		if tool.Get("function.strict").Exists() {
			declared[tool.Get("function.name").String()] = true
		}
	}
	for i, tool := range conversation.Tools {
		parsedTool := gjson.ParseBytes(tool)
		if parsedTool.Get("type").String() != "function" || declared[parsedTool.Get("name").String()] || !parsedTool.Get("strict").Exists() {
			continue
		}
		if stripped, err := sjson.DeleteBytes(tool, "strict"); err == nil {
			conversation.Tools[i] = json.RawMessage(stripped)
		}
	}
}
