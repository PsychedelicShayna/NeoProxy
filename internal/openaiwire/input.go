package openaiwire

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode/utf16"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/codexwire"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/cursorwire"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/jsjson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const (
	orphanOutputLimit         = 16000
	orphanToolCallPlaceholder = "[No tool output recorded: the tool call was interrupted before it produced a result.]"
	// syntheticReasoningPlaceholder is SYNTHETIC_REASONING_REPLAY_PLACEHOLDER:
	// the reasoning_text of a replayed turn whose own reasoning is gone.
	syntheticReasoningPlaceholder = "reasoning unavailable"
)

// reasoningReplay is buildResponsesInput's requiresReasoningReplayForAllTurns
// and requiresReasoningReplayForToolCalls: the replayed assistant turns that
// must carry a reasoning item with reasoning_text (DeepSeek-family hosts).
type reasoningReplay struct {
	allTurns, toolCalls bool
}

// buildInput replays native history, or reconstructs it at the Responses or
// chat server boundary (ctx.ReconstructAssistantHistory, ctx.ChatServerHistory),
// before repairing orphan tools and hoisting messages wedged inside tool
// batches.
func buildInput(raw []json.RawMessage, model *registry.NeoPiModel, ctx Context, replay reasoningReplay) []json.RawMessage {
	compat := model.Compat
	if compat.FilterReasoningHistory {
		filtered := raw[:0:0]
		for _, item := range raw {
			if gjson.GetBytes(item, "type").String() != "reasoning" {
				filtered = append(filtered, item)
			}
		}
		raw = filtered
	}
	if ctx.ReconstructAssistantHistory {
		// The server's parse and transformMessages' first pass see the
		// client's items before any replay sanitizing does.
		raw = dropMalformedGatewayCalls(parseGatewayCallArguments(raw))
	}
	items := codexwire.SanitizeHistoryReplay(raw, compat.SupportsImageDetailOriginal)
	if ctx.ReconstructAssistantHistory {
		items = reconstructGatewayHistory(items, model, ctx.ChatServerHistory)
	}
	items = adaptReplayItems(items, model.SupportsComputerUse)
	items = ensureRequiredReasoningReplay(items, replay)
	items = repairOrphanToolOutputs(items)
	items = repairOrphanToolCalls(items)
	return hoistInterleavedToolBatchMessages(items)
}

// parseGatewayCallArguments is the server's function-call parse as the
// provider re-serializes it (stringifyJson of the parsed arguments): absent
// or null arguments are {}, a JSON value that is no object is {}, and an
// object is restated in JSON.stringify form. Arguments that are not JSON,
// which the server rejects, are left as sent.
func parseGatewayCallArguments(items []json.RawMessage) []json.RawMessage {
	out, cloned := items, false
	for index, raw := range items {
		if gjson.GetBytes(raw, "type").String() != "function_call" {
			continue
		}
		arguments := "{}"
		if args := gjson.GetBytes(raw, "arguments"); args.Exists() && args.Type != gjson.Null {
			if args.Type != gjson.String || !gjson.Valid(args.String()) {
				continue
			}
			if parsed := gjson.Parse(args.String()); parsed.IsObject() {
				arguments = string(jsjson.Normalize([]byte(parsed.Raw)))
			}
			if arguments == args.String() {
				continue
			}
		}
		rewritten, err := sjson.SetBytes(raw, "arguments", arguments)
		if err != nil {
			continue
		}
		if !cloned {
			out, cloned = slices.Clone(items), true
		}
		out[index] = rewritten
	}
	return out
}

// ensureRequiredReasoningReplay is ensureRequiredResponsesReasoningReplay:
// an assistant turn that must carry reasoning and has none gains a synthetic
// reasoning item first, and its reasoning items without reasoning_text gain
// it (withRequiredReasoningText).
func ensureRequiredReasoningReplay(items []json.RawMessage, replay reasoningReplay) []json.RawMessage {
	if !replay.allTurns && !replay.toolCalls {
		return items
	}
	out := make([]json.RawMessage, 0, len(items)+1)
	turnStart := 0
	for index := 0; index <= len(items); index++ {
		if index < len(items) && !assistantTurnBoundary(items[index]) {
			continue
		}
		hasContent, hasReasoning, hasToolCall := false, false, false
		for _, item := range items[turnStart:index] {
			if gjson.GetBytes(item, "type").String() == "reasoning" {
				hasReasoning = true
				continue
			}
			hasContent = true
			if batchKind(item) == "call" {
				hasToolCall = true
			}
		}
		required := hasContent && (replay.allTurns || replay.toolCalls && hasToolCall)
		if required && !hasReasoning {
			out = append(out, syntheticReasoningItem(syntheticReasoningPlaceholder))
		}
		for _, item := range items[turnStart:index] {
			if required && gjson.GetBytes(item, "type").String() == "reasoning" {
				item = withRequiredReasoningText(item)
			}
			out = append(out, item)
		}
		if index < len(items) {
			out = append(out, items[index])
		}
		turnStart = index + 1
	}
	return out
}

// assistantTurnBoundary is isResponsesAssistantTurnBoundary: a tool output,
// a compaction, or an item of another role ends an assistant turn.
func assistantTurnBoundary(item json.RawMessage) bool {
	parsed := gjson.ParseBytes(item)
	kind := parsed.Get("type").String()
	if toolOutputKind(kind) != "" || kind == "compaction" {
		return true
	}
	role := parsed.Get("role")
	return role.Exists() && role.String() != "assistant"
}

// syntheticReasoningItem is createSyntheticResponsesReasoningItem without an
// id: a reasoning item carrying text as its reasoning_text.
func syntheticReasoningItem(text string) json.RawMessage {
	return jsjson.Object(
		jsjson.Field{Name: "type", Value: jsjson.Marshal("reasoning")},
		jsjson.Field{Name: "summary", Value: json.RawMessage("[]")},
		jsjson.Field{Name: "content", Value: jsjson.Marshal([]json.RawMessage{reasoningText(text)})},
	)
}

func reasoningText(text string) json.RawMessage {
	return jsjson.Object(
		jsjson.Field{Name: "type", Value: jsjson.Marshal("reasoning_text")},
		jsjson.Field{Name: "text", Value: jsjson.Marshal(text)},
	)
}

// withRequiredReasoningText fills a reasoning item's missing reasoning_text
// from its summary, else the placeholder. An item carrying encrypted_content
// is the server's opaque reasoning and replays untouched.
func withRequiredReasoningText(item json.RawMessage) json.RawMessage {
	parsed := gjson.ParseBytes(item)
	if parsed.Get("encrypted_content").Type == gjson.String {
		return item
	}
	for _, part := range parsed.Get("content").Array() {
		if part.Get("type").String() == "reasoning_text" && strings.TrimSpace(part.Get("text").String()) != "" {
			return item
		}
	}
	var summary []string
	for _, part := range parsed.Get("summary").Array() {
		if text := part.Get("text").String(); strings.TrimSpace(text) != "" {
			summary = append(summary, text)
		}
	}
	text := strings.Join(summary, "\n\n")
	if text == "" {
		text = syntheticReasoningPlaceholder
	}
	filled, err := sjson.SetRawBytes(item, "content", jsjson.Marshal([]json.RawMessage{reasoningText(text)}))
	if err != nil {
		return item
	}
	return filled
}

// isAssistantMessage reports an explicit assistant message item.
func isAssistantMessage(item gjson.Result) bool {
	kind := item.Get("type")
	return item.Get("role").String() == "assistant" && (!kind.Exists() || kind.Type == gjson.Null || kind.String() == "message")
}

// reconstructAssistantMessage is the Responses server's outputTextOf followed
// by convertResponsesAssistantMessage; ok is false when it carries no text.
// Only reconstructed assistant text receives output status.
func reconstructAssistantMessage(message gjson.Result) (json.RawMessage, bool) {
	var text strings.Builder
	content := message.Get("content")
	if content.Type == gjson.String {
		text.WriteString(content.String())
	} else {
		for _, part := range content.Array() {
			switch part.Get("type").String() {
			case "output_text", "text":
				text.WriteString(part.Get("text").String())
			case "refusal":
				text.WriteString("[refusal: ")
				text.WriteString(part.Get("refusal").String())
				text.WriteByte(']')
			}
		}
	}
	if text.Len() == 0 {
		return nil, false
	}
	fields := []jsjson.Field{
		{Name: "type", Value: jsjson.Marshal("message")},
		{Name: "role", Value: jsjson.Marshal("assistant")},
		{Name: "content", Value: jsjson.Marshal([]json.RawMessage{jsjson.Object(
			jsjson.Field{Name: "type", Value: jsjson.Marshal("output_text")},
			jsjson.Field{Name: "text", Value: jsjson.Marshal(strings.ToValidUTF8(text.String(), "\uFFFD"))},
			jsjson.Field{Name: "annotations", Value: json.RawMessage("[]")},
		)})},
		{Name: "status", Value: jsjson.Marshal("completed")},
	}
	// outputTextOf carries a signature for these two phases even without an
	// incoming id. The converter drops unpaired message ids, not the phase.
	if phase := message.Get("phase").String(); phase == "commentary" || phase == "final_answer" {
		fields = append(fields, jsjson.Field{Name: "phase", Value: jsjson.Marshal(phase)})
	}
	return jsjson.Object(fields...), true
}

// noResultProvided is the text of transformMessages' synthetic tool result.
const noResultProvided = "No result provided"

// maxToolCallIDLength is MAX_TOOL_CALL_ID_LENGTH.
const maxToolCallIDLength = 64

// gatewayItem is how the Responses server files a history item: an explicit
// assistant message opens a new assistant turn; reasoning and tool calls
// join the last message when it is an assistant turn and open one otherwise;
// tool outputs are tool results; anything else is a non-assistant message.
type gatewayItem int

const (
	gatewayOther gatewayItem = iota
	gatewayAssistantMessage
	gatewayAssistantPart
	gatewayResult
)

func classifyGatewayItem(item gjson.Result) gatewayItem {
	kind := item.Get("type").String()
	switch {
	case isAssistantMessage(item):
		return gatewayAssistantMessage
	case toolCallKind(kind) != "" || kind == "reasoning":
		return gatewayAssistantPart
	case toolOutputKind(kind) != "":
		return gatewayResult
	}
	return gatewayOther
}

// gatewayTurns walks items in the Responses server's assistant turns,
// reporting each item's class and whether it opens a new assistant turn.
func gatewayTurns(items []json.RawMessage, visit func(index int, item gjson.Result, class gatewayItem, opens bool)) {
	inAssistant := false
	for index, raw := range items {
		item := gjson.ParseBytes(raw)
		class := classifyGatewayItem(item)
		opens := class == gatewayAssistantMessage || class == gatewayAssistantPart && !inAssistant
		inAssistant = class == gatewayAssistantMessage || class == gatewayAssistantPart
		visit(index, item, class, opens)
	}
}

// responsesCallID is normalizeResponsesToolCallId's callId: the wire call_id
// of a composite `call_id|item_id` id is its first segment.
func responsesCallID(id string) string {
	if sep := strings.IndexAny(id, "\n|"); sep > 0 {
		return id[:sep]
	}
	return id
}

// gatewayCallComponents are the call_ components of every tool call in the
// history; the Responses server mints all its calls Responses-family.
func gatewayCallComponents(items []json.RawMessage) map[string]bool {
	components := map[string]bool{}
	for _, item := range items {
		if toolCallKind(gjson.GetBytes(item, "type").String()) != "" {
			id := callID(item)
			if pipe := strings.IndexByte(id, '|'); pipe > 0 {
				id = id[:pipe]
			}
			components[id] = true
		}
	}
	return components
}

// pairingKey is toolCallPairingKey: a composite id whose call_ component a
// call minted pairs on that component, any other id on itself.
func pairingKey(id string, components map[string]bool) string {
	if pipe := strings.IndexByte(id, '|'); pipe > 0 && components[id[:pipe]] {
		return id[:pipe]
	}
	return id
}

// appendDuplicateSuffix is appendDuplicateSuffix: the suffix lands on every
// segment of a composite id, each segment kept within the id length budget.
func appendDuplicateSuffix(id, suffix string) string {
	segments := strings.Split(id, "|")
	for i, segment := range segments {
		if len(segment)+len(suffix) > maxToolCallIDLength {
			segment = segment[:max(0, maxToolCallIDLength-len(suffix))]
		}
		segments[i] = segment + suffix
	}
	return strings.Join(segments, "|")
}

// withCallID replaces an item's call_id.
func withCallID(item json.RawMessage, id string) json.RawMessage {
	if callID(item) == id {
		return item
	}
	if rewritten, err := sjson.SetBytes(item, "call_id", id); err == nil {
		return rewritten
	}
	return item
}

// deduplicateGatewayCallIDs is deduplicateToolCallIds: a call id reused by a
// later call takes a _dupN suffix, and the result that follows it is routed
// to the renamed call. A turn's first use of an id drops renames still
// pending from earlier turns, whose results never arrived.
func deduplicateGatewayCallIDs(items []json.RawMessage, components map[string]bool) []json.RawMessage {
	out := slices.Clone(items)
	seen := map[string]int{}
	rewrites := map[string][]string{}
	var touched map[string]bool
	gatewayTurns(items, func(index int, item gjson.Result, class gatewayItem, opens bool) {
		if opens {
			touched = map[string]bool{}
		}
		id := callID(items[index])
		key := pairingKey(id, components)
		switch {
		case class == gatewayResult:
			queue := rewrites[key]
			if len(queue) == 0 {
				return
			}
			if rewrites[key] = queue[1:]; len(rewrites[key]) == 0 {
				delete(rewrites, key)
			}
			if queue[0] != "" {
				out[index] = withCallID(items[index], queue[0])
			}
		case class == gatewayAssistantPart && toolCallKind(item.Get("type").String()) != "":
			if !touched[key] {
				touched[key] = true
				delete(rewrites, key)
			}
			previous := seen[key]
			if previous == 0 {
				seen[key] = 1
				rewrites[key] = append(rewrites[key], "")
				return
			}
			duplicate := previous
			replacement := appendDuplicateSuffix(id, fmt.Sprintf("_dup%d", duplicate))
			for seen[pairingKey(replacement, components)] > 0 {
				duplicate++
				replacement = appendDuplicateSuffix(id, fmt.Sprintf("_dup%d", duplicate))
			}
			seen[key], seen[pairingKey(replacement, components)] = duplicate+1, 1
			rewrites[key] = append(rewrites[key], replacement)
			out[index] = withCallID(items[index], replacement)
		}
	})
	return out
}

// gatewayToolCallName is the Responses targets' tool-call name policy
// (tool-call-names.kdl: ascii charset, at most 128 characters).
var gatewayToolCallName = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)

// gatewayCallName is the name the Responses server gives a call: computer
// calls are named "computer".
func gatewayCallName(item gjson.Result) gjson.Result {
	if item.Get("type").String() == "computer_call" {
		return gjson.Parse(`"computer"`)
	}
	return item.Get("name")
}

// dropMalformedGatewayCalls is sanitizeMalformedToolCalls: a call with a
// blank id or a name the target cannot declare is dropped, with the result
// that answers that occurrence (paired positionally per id within one
// assistant-to-results window), and an assistant turn left with nothing.
func dropMalformedGatewayCalls(items []json.RawMessage) []json.RawMessage {
	malformed := func(item gjson.Result) bool {
		name := gatewayCallName(item)
		return jsBlank(item.Get("call_id").String()) || name.Type != gjson.String || !gatewayToolCallName.MatchString(name.String())
	}
	found := false
	for _, raw := range items {
		if item := gjson.ParseBytes(raw); toolCallKind(item.Get("type").String()) != "" && malformed(item) {
			found = true
			break
		}
	}
	if !found {
		return items
	}
	out := make([]json.RawMessage, 0, len(items))
	queues := map[string][]bool{}
	gatewayTurns(items, func(index int, item gjson.Result, class gatewayItem, opens bool) {
		if opens || class == gatewayOther {
			clear(queues)
		}
		id := item.Get("call_id").String()
		switch class {
		case gatewayAssistantPart:
			if toolCallKind(item.Get("type").String()) != "" {
				drop := malformed(item)
				queues[id] = append(queues[id], drop)
				if drop {
					return
				}
			}
		case gatewayResult:
			if queue := queues[id]; len(queue) > 0 {
				if queues[id] = queue[1:]; len(queues[id]) == 0 {
					delete(queues, id)
				}
				if queue[0] {
					return
				}
			}
		}
		out = append(out, items[index])
	})
	return out
}

// validToolCallID is isValidToolCallId.
var validToolCallID = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

// retargetCallID is normalizeResponsesToolCallIdForTransform for a call the
// Responses server minted, replayed to another provider's target: a valid id
// stays, any other becomes its sanitized call id and a hashed item id.
func retargetCallID(id string) string {
	if validToolCallID.MatchString(id) {
		return id
	}
	callPart, itemPart := id, id
	if sep := strings.IndexAny(id, "\n|"); sep > 0 {
		callPart, itemPart = id[:sep], id[sep+1:]
	}
	item := "fc_" + codexwire.BunHash36(itemPart)
	if len(item) > maxToolCallIDLength {
		item = item[:maxToolCallIDLength]
	}
	return codexwire.SanitizeCallID(callPart) + "|" + item
}

// retargetGatewayCallIDs is transformMessages' first-pass id normalization
// toward another provider's target: each call takes its retargeted id, and a
// later result for it follows, matched by its exact id or, for a composite
// result of a Responses-family call (not a chat-route one), by its call
// component.
func retargetGatewayCallIDs(items []json.RawMessage, chatOrigin bool) []json.RawMessage {
	out := slices.Clone(items)
	exact := map[string]string{}
	byComponent := map[string]string{}
	component := func(id string) string {
		if pipe := strings.IndexByte(id, '|'); pipe > 0 {
			return id[:pipe]
		}
		return id
	}
	for index, raw := range items {
		kind := gjson.GetBytes(raw, "type").String()
		id := callID(raw)
		switch {
		case toolCallKind(kind) != "":
			normalized := retargetCallID(id)
			if normalized != id {
				exact[id] = normalized
				out[index] = withCallID(raw, normalized)
			}
			if !chatOrigin {
				byComponent[component(id)] = normalized
			}
		case toolOutputKind(kind) != "":
			normalized, ok := exact[id]
			if !ok && strings.Contains(id, "|") {
				normalized = byComponent[component(id)]
			}
			if normalized != "" && normalized != id {
				out[index] = withCallID(raw, normalized)
			}
		}
	}
	return out
}

// gatewayTurnProvider and gatewayTurnAPI are the identity the Responses
// server stamps on every reconstructed assistant turn.
const (
	gatewayTurnProvider = "openai"
	gatewayTurnAPI      = "openai-responses"
)

// reconstructGatewayHistory is the Responses server's history as the
// provider receives it: parsed into assistant turns (assistant text
// reconstructed as completed output_text), passed through transformMessages
// (malformed calls dropped, call ids normalized for another provider's
// target, deduplicated, and results paired), and each call and result
// encoded by its call's kind and the model's computer-use support.
//
// Pairing: a call whose result has not arrived when its turn ends (at the
// next turn, a non-assistant message, or the end of input) takes the
// earliest later result for it, else a synthetic "No result provided" one. A
// result answering no call becomes a stale-tool-result user note, or nothing
// when a call still awaits its result or the note would be empty; a result
// outside its call's window is dropped where it stands.
func reconstructGatewayHistory(items []json.RawMessage, model *registry.NeoPiModel, chatOrigin bool) []json.RawMessage {
	computerUse := model.SupportsComputerUse
	if chatOrigin || model.Provider != gatewayTurnProvider || model.API != gatewayTurnAPI {
		items = retargetGatewayCallIDs(items, chatOrigin)
	}
	components := map[string]bool{}
	if !chatOrigin {
		components = gatewayCallComponents(items)
	}
	items = deduplicateGatewayCallIDs(items, components)
	type call struct {
		id, key, kind string
	}
	kinds := map[string]string{}
	for _, item := range items {
		if kind := toolCallKind(gjson.GetBytes(item, "type").String()); kind != "" {
			kinds[pairingKey(callID(item), components)] = kind
		}
	}
	out := make([]json.RawMessage, 0, len(items))
	resolved := map[string]bool{}
	consumed := map[int]bool{}
	var pending []call
	start := -1
	flush := func() {
		for _, c := range pending {
			if resolved[c.key] {
				continue
			}
			resolved[c.key] = true
			if later := laterToolResult(items, start, c.key, components, consumed); later >= 0 {
				consumed[later] = true
				out = append(out, encodeGatewayResult(c.kind, gjson.ParseBytes(items[later]), "", model))
				continue
			}
			out = append(out, encodeGatewayResult(c.kind, gjson.Result{}, c.id, model))
		}
		pending = nil
	}
	gatewayTurns(items, func(index int, item gjson.Result, class gatewayItem, opens bool) {
		if opens {
			flush()
			start = index
		}
		switch class {
		case gatewayAssistantMessage:
			if message, ok := reconstructAssistantMessage(item); ok {
				out = append(out, message)
			}
		case gatewayAssistantPart:
			kind := toolCallKind(item.Get("type").String())
			if kind == "" {
				out = append(out, items[index])
				return
			}
			id := callID(items[index])
			pending = append(pending, call{id: id, key: pairingKey(id, components), kind: kind})
			out = append(out, encodeGatewayCall(kind, item, items[index], computerUse))
		case gatewayResult:
			id := callID(items[index])
			key := pairingKey(id, components)
			if consumed[index] || resolved[key] {
				return
			}
			waiting, answers := false, ""
			for _, c := range pending {
				waiting = waiting || !resolved[c.key]
				if c.key == key {
					answers = c.kind
				}
			}
			switch {
			case answers != "":
				resolved[key] = true
				out = append(out, encodeGatewayResult(answers, item, "", model))
			case kinds[key] == "" && !waiting:
				if note := staleToolResult(item, id); note != nil {
					out = append(out, note)
				}
			}
		default:
			flush()
			out = append(out, items[index])
		}
	})
	flush()
	return out
}

// laterToolResult is takeRealToolResult: the earliest unconsumed result for
// key positioned after the call's turn began, or -1.
func laterToolResult(items []json.RawMessage, after int, key string, components map[string]bool, consumed map[int]bool) int {
	for index := after + 1; index < len(items); index++ {
		if !consumed[index] && toolOutputKind(gjson.GetBytes(items[index], "type").String()) != "" &&
			pairingKey(callID(items[index]), components) == key {
			return index
		}
	}
	return -1
}

// computerActions is the computer call's actions: its non-empty actions
// list, else its single action, else none.
func computerActions(call gjson.Result) json.RawMessage {
	if list := call.Get("actions"); list.IsArray() && len(list.Array()) > 0 {
		return jsjson.Normalize([]byte(list.Raw))
	}
	if action := call.Get("action"); jsTruthy(action) {
		return jsjson.Marshal([]json.RawMessage{jsjson.Normalize([]byte(action.Raw))})
	}
	return json.RawMessage("[]")
}

// NormalizeComputerCallEvent rewrites the computer_call items of an upstream
// Responses stream event into the shape NeoPi's Responses server re-encodes
// them in (computerCallMetadata, then its added/done/output encoders): id,
// call_id, actions as a list, pending_safety_checks (default none) and the
// status, in_progress when added and completed otherwise. Other events are
// returned unchanged.
func NormalizeComputerCallEvent(event []byte) []byte {
	switch gjson.GetBytes(event, "type").String() {
	case "response.output_item.added":
		return normalizeComputerItemAt(event, "item", "in_progress")
	case "response.output_item.done":
		return normalizeComputerItemAt(event, "item", "completed")
	case "response.completed", "response.incomplete", "response.done":
		for index := range gjson.GetBytes(event, "response.output").Array() {
			event = normalizeComputerItemAt(event, fmt.Sprintf("response.output.%d", index), "completed")
		}
	}
	return event
}

func normalizeComputerItemAt(event []byte, path, status string) []byte {
	item := gjson.GetBytes(event, path)
	if item.Get("type").String() != "computer_call" {
		return event
	}
	fields := []jsjson.Field{{Name: "type", Value: jsjson.Marshal("computer_call")}}
	if id := item.Get("id"); id.Exists() {
		fields = append(fields, jsjson.Field{Name: "id", Value: jsjson.Normalize([]byte(id.Raw))})
	}
	checks := json.RawMessage("[]")
	if pending := item.Get("pending_safety_checks"); pending.Exists() && pending.Type != gjson.Null {
		checks = jsjson.Normalize([]byte(pending.Raw))
	}
	fields = append(fields,
		jsjson.Field{Name: "call_id", Value: jsjson.Marshal(item.Get("call_id").String())},
		jsjson.Field{Name: "actions", Value: computerActions(item)},
		jsjson.Field{Name: "pending_safety_checks", Value: checks},
		jsjson.Field{Name: "status", Value: jsjson.Marshal(status)},
	)
	if rewritten, err := sjson.SetRawBytes(event, path, jsjson.Object(fields...)); err == nil {
		return rewritten
	}
	return event
}

// encodeGatewayCall is convertResponsesAssistantMessage's tool call on its
// wire call_id: a computer call natively (a completed computer_call whose
// actions are always a list) or, without computer use, as a note carrying
// only its actions.
func encodeGatewayCall(kind string, call gjson.Result, raw json.RawMessage, computerUse bool) json.RawMessage {
	id := responsesCallID(call.Get("call_id").String())
	if kind != "computer" {
		return withCallID(raw, id)
	}
	actions := computerActions(call)
	if !computerUse {
		return assistantNote(fmt.Sprintf("[Previous computer call; call_id=%s]: %s", id, actions))
	}
	fields := []jsjson.Field{{Name: "type", Value: jsjson.Marshal("computer_call")}}
	if itemID := call.Get("id"); itemID.Exists() {
		fields = append(fields, jsjson.Field{Name: "id", Value: jsjson.Normalize([]byte(itemID.Raw))})
	}
	fields = append(fields, jsjson.Field{Name: "call_id", Value: jsjson.Marshal(id)}, jsjson.Field{Name: "actions", Value: actions})
	if checks := call.Get("pending_safety_checks"); checks.Exists() {
		fields = append(fields, jsjson.Field{Name: "pending_safety_checks", Value: jsjson.Normalize([]byte(checks.Raw))})
	}
	return jsjson.Object(append(fields, jsjson.Field{Name: "status", Value: jsjson.Marshal("completed")})...)
}

// encodeGatewayResult is appendResponsesToolResultMessages for a result
// answering a call of callKind: without computer use any screenshot becomes
// a note carrying it, whatever call it answers; with it, a screenshot
// answering a computer call goes natively and one answering a function call
// as an empty function output; any other result of a computer call is the
// failed-before-a-screenshot note (an orphan note without computer use); a
// function result is its encoded content. A zero result is
// transformMessages' synthetic "No result provided" for the call
// syntheticID.
func encodeGatewayResult(callKind string, result gjson.Result, syntheticID string, model *registry.NeoPiModel) json.RawMessage {
	computerUse := model.SupportsComputerUse
	id := syntheticID
	screenshot := false
	if result.Exists() {
		id = result.Get("call_id").String()
		screenshot = toolOutputKind(result.Get("type").String()) == "computer"
	}
	id = responsesCallID(id)
	switch {
	case screenshot && !computerUse:
		text := ""
		if output := result.Get("output"); output.Exists() {
			text = string(jsjson.Normalize([]byte(output.Raw)))
		}
		return assistantNote(fmt.Sprintf("[Previous computer result; call_id=%s]: %s", id, text))
	case callKind == "computer" && screenshot:
		output := result.Get("output")
		fields := []jsjson.Field{{Name: "type", Value: jsjson.Marshal("computer_call_output")}, {Name: "call_id", Value: jsjson.Marshal(id)}}
		if output.Exists() {
			fields = append(fields, jsjson.Field{Name: "output", Value: jsjson.Normalize([]byte(output.Raw))})
		}
		checks := json.RawMessage("[]")
		if acknowledged := result.Get("acknowledged_safety_checks"); acknowledged.Exists() && acknowledged.Type != gjson.Null {
			checks = jsjson.Normalize([]byte(acknowledged.Raw))
		}
		return jsjson.Object(append(fields, jsjson.Field{Name: "acknowledged_safety_checks", Value: checks})...)
	case callKind == "computer":
		text := noResultProvided
		if result.Exists() {
			_, text = encodeToolOutput(functionOutputBlocks(result.Get("output")), model)
			text = truncateOutputNote(text)
		}
		if computerUse {
			return assistantNote(fmt.Sprintf("[Computer tool failed before a screenshot was produced; call_id=%s]: %s", id, text))
		}
		return assistantNote(fmt.Sprintf("[Orphan computer result; call_id=%s]: %s", id, text))
	}
	var output json.RawMessage
	switch {
	case !result.Exists():
		output = jsjson.Marshal(noResultProvided)
	case screenshot:
		output = jsjson.Marshal("")
	default:
		output, _ = encodeToolOutput(functionOutputBlocks(result.Get("output")), model)
	}
	return jsjson.Object(
		jsjson.Field{Name: "type", Value: jsjson.Marshal("function_call_output")},
		jsjson.Field{Name: "call_id", Value: jsjson.Marshal(id)},
		jsjson.Field{Name: "output", Value: output},
	)
}

// toolBlock is one block of a tool result's content: text, or an image as a
// decoded data URI, a URL reference or an OpenAI file id.
type toolBlock struct {
	text                        string
	image                       bool
	data, mimeType, url, fileID string
	detail                      string
}

// encodeToolOutput is encodeResponsesToolResultOutput: an image-capable
// model receives the ordered content array when the result has images; any
// other result is the text form (images replaced by the vision placeholder,
// or noted as attached when there is no text). outputText is the text form.
func encodeToolOutput(blocks []toolBlock, model *registry.NeoPiModel) (output json.RawMessage, outputText string) {
	supportsImages := slices.Contains(model.Input, "image")
	var texts []string
	hasImages := false
	for _, block := range blocks {
		if block.image {
			hasImages = true
		} else {
			texts = append(texts, block.text)
		}
	}
	text := strings.Join(texts, "\n")
	switch {
	case hasImages && !supportsImages:
		parts := []string{}
		if text != "" {
			parts = append(parts, text)
		}
		outputText = strings.Join(append(parts, nonVisionImagePlaceholder), "\n")
	case text != "":
		outputText = text
	case hasImages:
		outputText = "(see attached image)"
	}
	if !hasImages || !supportsImages {
		return jsjson.Marshal(outputText), outputText
	}
	content := make([]json.RawMessage, 0, len(blocks))
	for _, block := range blocks {
		if !block.image {
			content = append(content, jsjson.Object(
				jsjson.Field{Name: "type", Value: jsjson.Marshal("input_text")},
				jsjson.Field{Name: "text", Value: jsjson.Marshal(block.text)},
			))
			continue
		}
		detail := block.detail
		if detail == "" || detail == "original" && !model.Compat.SupportsImageDetailOriginal {
			detail = "auto"
		}
		fields := []jsjson.Field{{Name: "type", Value: jsjson.Marshal("input_image")}, {Name: "detail", Value: jsjson.Marshal(detail)}}
		switch {
		case block.fileID != "":
			fields = append(fields, jsjson.Field{Name: "file_id", Value: jsjson.Marshal(block.fileID)})
		case block.url != "":
			fields = append(fields, jsjson.Field{Name: "image_url", Value: jsjson.Marshal(block.url)})
		default:
			fields = append(fields, jsjson.Field{Name: "image_url", Value: jsjson.Marshal("data:" + block.mimeType + ";base64," + block.data)})
		}
		content = append(content, jsjson.Object(fields...))
	}
	return jsjson.Marshal(content), outputText
}

// truncateOutputNote caps a note's tool output at orphanOutputLimit UTF-16
// units, marking the cut.
func truncateOutputNote(text string) string {
	if units := utf16.Encode([]rune(text)); len(units) > orphanOutputLimit {
		return string(utf16.Decode(units[:orphanOutputLimit])) + "\n...[truncated]"
	}
	return text
}

// functionOutputBlocks is functionOutputContent: a string output is one text
// block; an array's input_text blocks each become one, output_text, text and
// refusal blocks run together between them, and input_image blocks become
// images (a decoded data URI, else a URL reference, else an OpenAI file);
// anything else yields one empty text block.
func functionOutputBlocks(value gjson.Result) []toolBlock {
	if value.Type == gjson.String {
		return []toolBlock{{text: value.String()}}
	}
	var blocks []toolBlock
	legacy := ""
	flush := func() {
		if legacy != "" {
			blocks, legacy = append(blocks, toolBlock{text: legacy}), ""
		}
	}
	for _, block := range value.Array() {
		switch block.Get("type").String() {
		case "input_text":
			flush()
			if text := block.Get("text"); text.Type == gjson.String {
				blocks = append(blocks, toolBlock{text: text.String()})
			}
		case "output_text", "text":
			if text := block.Get("text"); text.Type == gjson.String {
				legacy += text.String()
			}
		case "refusal":
			if refusal := block.Get("refusal"); refusal.Type == gjson.String && refusal.String() != "" {
				legacy += "[refusal: " + refusal.String() + "]"
			}
		case "input_image":
			flush()
			image := toolBlock{image: true}
			switch detail := block.Get("detail").String(); detail {
			case "auto", "low", "high", "original":
				image.detail = detail
			}
			url := block.Get("image_url").String()
			if data, mimeType, ok := cursorwire.DecodeDataURI(url); ok {
				image.data, image.mimeType = data, mimeType
			} else if url != "" {
				image.url = url
			} else if fileID := block.Get("file_id").String(); fileID != "" {
				image.fileID = fileID
			} else {
				continue
			}
			blocks = append(blocks, image)
		}
	}
	flush()
	if len(blocks) == 0 {
		return []toolBlock{{}}
	}
	return blocks
}

// jsBlank is `text.trim().length === 0` under JavaScript's whitespace set.
func jsBlank(text string) bool {
	return strings.TrimFunc(text, func(r rune) bool {
		switch r {
		case '\t', '\n', '\v', '\f', '\r', ' ', 0xA0, 0x1680, 0x2028, 0x2029, 0x202F, 0x205F, 0x3000, 0xFEFF:
			return true
		}
		return r >= 0x2000 && r <= 0x200A
	}) == ""
}

// staleToolResult is the stale-tool-result user note for a result answering
// no call: its non-blank text parts, nil when none. The server names no tool
// for it, except "computer" for a screenshot, which has no text.
func staleToolResult(output gjson.Result, id string) json.RawMessage {
	if toolOutputKind(output.Get("type").String()) == "computer" {
		return nil
	}
	var text []string
	for _, block := range functionOutputBlocks(output.Get("output")) {
		if !block.image && !jsBlank(block.text) {
			text = append(text, block.text)
		}
	}
	if len(text) == 0 {
		return nil
	}
	return jsjson.Object(
		jsjson.Field{Name: "role", Value: jsjson.Marshal("user")},
		jsjson.Field{Name: "content", Value: jsjson.Marshal([]json.RawMessage{jsjson.Object(
			jsjson.Field{Name: "type", Value: jsjson.Marshal("input_text")},
			jsjson.Field{Name: "text", Value: jsjson.Marshal(fmt.Sprintf("<stale-tool-result tool=\"\" id=\"%s\">\n%s\n</stale-tool-result>", id, strings.Join(text, "\n")))},
		)})},
	)
}

// jsTruthy is JavaScript truthiness for a JSON value.
func jsTruthy(value gjson.Result) bool {
	switch value.Type {
	case gjson.Null, gjson.False:
		return false
	case gjson.String:
		return value.String() != ""
	case gjson.Number:
		return value.Float() != 0
	}
	return value.Exists()
}

func toolCallKind(itemType string) string {
	switch itemType {
	case "function_call":
		return "function"
	case "custom_tool_call":
		return "custom"
	case "computer_call":
		return "computer"
	}
	return ""
}

func toolOutputKind(itemType string) string {
	switch itemType {
	case "function_call_output":
		return "function"
	case "custom_tool_call_output":
		return "custom"
	case "computer_call_output":
		return "computer"
	}
	return ""
}

func callID(item json.RawMessage) string {
	if id := gjson.GetBytes(item, "call_id"); id.Type == gjson.String {
		return id.String()
	}
	return ""
}

func assistantNote(text string) json.RawMessage {
	return jsjson.Object(
		jsjson.Field{Name: "type", Value: jsjson.Marshal("message")},
		jsjson.Field{Name: "role", Value: jsjson.Marshal("assistant")},
		jsjson.Field{Name: "content", Value: jsjson.Marshal(text)},
	)
}

// adaptReplayItems is adaptResponsesReplayItemsForModel for a model without
// freeform custom tools. A model without native computer use takes computer
// items as notes. A downstream custom tool keeps its declared name: the
// client's name is both NeoPi's internal and wire name.
func adaptReplayItems(items []json.RawMessage, computerUse bool) []json.RawMessage {
	out := make([]json.RawMessage, 0, len(items))
	for _, item := range items {
		parsed := gjson.ParseBytes(item)
		switch kind := parsed.Get("type").String(); kind {
		case "custom_tool_call":
			fields := []jsjson.Field{{Name: "type", Value: jsjson.Marshal("function_call")}}
			if id := parsed.Get("id"); id.Type == gjson.String && id.String() != "" {
				fields = append(fields, jsjson.Field{Name: "id", Value: jsjson.Marshal(id.String())})
			}
			// JSON.stringify({ input }) drops an undefined input.
			arguments := jsjson.Object()
			if value := parsed.Get("input"); value.Exists() {
				arguments = jsjson.Object(jsjson.Field{Name: "input", Value: jsjson.Normalize([]byte(value.Raw))})
			}
			fields = append(fields,
				jsjson.Field{Name: "call_id", Value: json.RawMessage(rawOrUndefined(parsed.Get("call_id")))},
				jsjson.Field{Name: "name", Value: json.RawMessage(rawOrUndefined(parsed.Get("name")))},
				jsjson.Field{Name: "arguments", Value: jsjson.Marshal(string(arguments))},
			)
			if namespace := parsed.Get("namespace"); namespace.Exists() && namespace.String() != "" {
				fields = append(fields, jsjson.Field{Name: "namespace", Value: json.RawMessage(namespace.Raw)})
			}
			out = append(out, jsjson.Object(fields...))
		case "custom_tool_call_output":
			out = append(out, jsjson.Object(
				jsjson.Field{Name: "type", Value: jsjson.Marshal("function_call_output")},
				jsjson.Field{Name: "call_id", Value: json.RawMessage(rawOrUndefined(parsed.Get("call_id")))},
				jsjson.Field{Name: "output", Value: json.RawMessage(rawOrUndefined(parsed.Get("output")))},
			))
		case "computer_call", "computer_call_output":
			if computerUse {
				out = append(out, item)
				continue
			}
			id := callID(item)
			if id == "" {
				id = "unknown"
			}
			label := "result"
			if kind == "computer_call" {
				label = "call"
			}
			out = append(out, assistantNote(fmt.Sprintf("[Previous computer %s; call_id=%s]: %s", label, id, item)))
		default:
			out = append(out, item)
		}
	}
	return out
}

// rawOrUndefined keeps a present value; an absent one serializes as null,
// which JSON.stringify would drop. Downstream custom items always carry both.
func rawOrUndefined(value gjson.Result) string {
	if value.Exists() {
		return value.Raw
	}
	return "null"
}

// repairOrphanToolOutputs is repairOrphanResponsesToolOutputs: an output with
// no preceding call becomes an assistant note.
func repairOrphanToolOutputs(input []json.RawMessage) []json.RawMessage {
	preceding := map[string]bool{}
	out := make([]json.RawMessage, 0, len(input))
	for _, item := range input {
		kind := gjson.GetBytes(item, "type").String()
		id := callID(item)
		if callKind := toolCallKind(kind); callKind != "" && id != "" {
			preceding[callKind+"\x00"+id] = true
		}
		outputKind := toolOutputKind(kind)
		if outputKind == "" || id == "" || preceding[outputKind+"\x00"+id] {
			out = append(out, item)
			continue
		}
		toolName := "tool"
		if outputKind == "computer" {
			toolName = "computer"
		}
		text := ""
		switch output := gjson.GetBytes(item, "output"); {
		case output.Type == gjson.String:
			text = output.String()
		case !output.Exists() || output.Type == gjson.Null:
		default:
			text = string(jsjson.Normalize([]byte(output.Raw)))
		}
		if units := utf16.Encode([]rune(text)); len(units) > orphanOutputLimit {
			text = string(utf16.Decode(units[:orphanOutputLimit])) + "\n...[truncated]"
		}
		out = append(out, assistantNote(fmt.Sprintf("[Orphan %s result; call_id=%s]: %s", toolName, id, text)))
	}
	return out
}

// repairOrphanToolCalls is repairOrphanResponsesToolCalls: a call with no
// later output gains a placeholder output (computer calls become a note).
func repairOrphanToolCalls(input []json.RawMessage) []json.RawMessage {
	later := map[string]bool{}
	orphan := map[int]bool{}
	for index := len(input) - 1; index >= 0; index-- {
		kind := gjson.GetBytes(input[index], "type").String()
		id := callID(input[index])
		if outputKind := toolOutputKind(kind); outputKind != "" && id != "" {
			later[outputKind+"\x00"+id] = true
		}
		if callKind := toolCallKind(kind); callKind != "" && id != "" && !later[callKind+"\x00"+id] {
			orphan[index] = true
		}
	}
	if len(orphan) == 0 {
		return input
	}
	out := make([]json.RawMessage, 0, len(input)+len(orphan))
	for index, item := range input {
		if !orphan[index] {
			out = append(out, item)
			continue
		}
		kind := toolCallKind(gjson.GetBytes(item, "type").String())
		id := callID(item)
		if kind == "computer" {
			out = append(out, assistantNote(fmt.Sprintf("[Computer call interrupted before a screenshot was recorded; call_id=%s]", id)))
			continue
		}
		outputType := "function_call_output"
		if kind == "custom" {
			outputType = "custom_tool_call_output"
		}
		out = append(out, item, jsjson.Object(
			jsjson.Field{Name: "type", Value: jsjson.Marshal(outputType)},
			jsjson.Field{Name: "call_id", Value: jsjson.Marshal(id)},
			jsjson.Field{Name: "output", Value: jsjson.Marshal(orphanToolCallPlaceholder)},
		))
	}
	return out
}

func batchKind(item json.RawMessage) string {
	parsed := gjson.ParseBytes(item)
	kind := parsed.Get("type").String()
	switch {
	case toolCallKind(kind) != "":
		return "call"
	case toolOutputKind(kind) != "":
		return "output"
	case kind == "message" && parsed.Get("role").String() == "assistant":
		return "assistant-message"
	}
	return "other"
}

// hoistInterleavedToolBatchMessages is hoistInterleavedResponsesToolBatchMessages:
// assistant messages wedged inside a call→output batch move before the batch.
func hoistInterleavedToolBatchMessages(items []json.RawMessage) []json.RawMessage {
	kinds := make([]string, len(items))
	for i, item := range items {
		kinds[i] = batchKind(item)
	}
	hasEarlierBatchCall := func(index int, id string) bool {
		for probe := index - 1; probe >= 0; probe-- {
			if kinds[probe] == "other" {
				return false
			}
			if kinds[probe] == "call" && callID(items[probe]) == id {
				return true
			}
		}
		return false
	}
	bucketOf := map[int]int{}
	insertBefore := map[int][]int{}
	for index := range items {
		if kinds[index] != "output" || (index > 0 && kinds[index-1] == "output") {
			continue
		}
		pending := map[string]bool{}
		for probe := index; probe < len(items) && kinds[probe] == "output"; probe++ {
			if id := callID(items[probe]); id != "" {
				pending[id] = true
			}
		}
		start, sawCall := index, false
		var messages []int
	walk:
		for start > 0 {
			switch kinds[start-1] {
			case "call":
				sawCall = true
				if id := callID(items[start-1]); id != "" {
					delete(pending, id)
				}
			case "output":
				id := callID(items[start-1])
				if id == "" || !hasEarlierBatchCall(start-1, id) {
					break walk
				}
				owns := false
				for owned := range pending {
					if hasEarlierBatchCall(start-1, owned) {
						owns = true
						break
					}
				}
				if !owns {
					break walk
				}
				pending[id] = true
			case "assistant-message":
				messages = append(messages, start-1)
			default:
				break walk
			}
			start--
		}
		if !sawCall || len(messages) == 0 {
			continue
		}
		for i, j := 0, len(messages)-1; i < j; i, j = i+1, j-1 {
			messages[i], messages[j] = messages[j], messages[i]
		}
		target := insertBefore[start]
		for _, message := range messages {
			if previousStart, ok := bucketOf[message]; ok {
				previous := insertBefore[previousStart]
				for slot, candidate := range previous {
					if candidate == message {
						insertBefore[previousStart] = append(previous[:slot:slot], previous[slot+1:]...)
						break
					}
				}
				if previousStart == start {
					target = insertBefore[start]
				}
			}
			bucketOf[message] = start
			target = append(target, message)
		}
		insertBefore[start] = target
	}
	if len(bucketOf) == 0 {
		return items
	}
	out := make([]json.RawMessage, 0, len(items))
	for index, item := range items {
		for _, message := range insertBefore[index] {
			out = append(out, items[message])
		}
		if _, moved := bucketOf[index]; moved {
			continue
		}
		out = append(out, item)
	}
	return out
}
