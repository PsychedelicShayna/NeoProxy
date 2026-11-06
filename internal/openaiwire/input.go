package openaiwire

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf16"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/codexwire"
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

// buildInput replays native history, or reconstructs assistant text and
// computer items at the Responses server boundary, before repairing orphan
// tools and hoisting messages wedged inside tool batches. computerUse is the
// model's native computer-use support.
func buildInput(raw []json.RawMessage, compat *registry.NeoPiCompat, reconstructAssistantHistory bool, replay reasoningReplay, computerUse bool) []json.RawMessage {
	if compat.FilterReasoningHistory {
		filtered := raw[:0:0]
		for _, item := range raw {
			if gjson.GetBytes(item, "type").String() != "reasoning" {
				filtered = append(filtered, item)
			}
		}
		raw = filtered
	}
	items := codexwire.SanitizeHistoryReplay(raw, compat.SupportsImageDetailOriginal)
	if reconstructAssistantHistory {
		items = reconstructAssistantMessages(items)
		items = pairGatewayToolResults(items, computerUse)
		items = reconstructComputerItems(items, computerUse)
	}
	items = adaptReplayItems(items, computerUse)
	items = ensureRequiredReasoningReplay(items, replay)
	items = repairOrphanToolOutputs(items)
	items = repairOrphanToolCalls(items)
	return hoistInterleavedToolBatchMessages(items)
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

// reconstructAssistantMessages is the Responses server's outputTextOf followed
// by convertResponsesAssistantMessage. Native replay has already sanitized the
// other input items; only reconstructed assistant text receives output status.
func reconstructAssistantMessages(items []json.RawMessage) []json.RawMessage {
	out := make([]json.RawMessage, 0, len(items))
	for _, item := range items {
		message := gjson.ParseBytes(item)
		kind := message.Get("type")
		if message.Get("role").String() != "assistant" ||
			(kind.Exists() && kind.Type != gjson.Null && kind.String() != "message") {
			out = append(out, item)
			continue
		}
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
			continue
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
		out = append(out, jsjson.Object(fields...))
	}
	return out
}

// noResultProvided is the text of transformMessages' synthetic tool result.
const noResultProvided = "No result provided"

// pairGatewayToolResults is transformMessages' result pairing over the
// Responses server's history, where consecutive assistant items form one
// assistant turn. A call whose result has not arrived when its turn ends (at
// the next turn, a user, developer or system item, or the end of input) takes
// the earliest later result for it, else a synthetic "No result provided"
// one. A result answering no call becomes a stale-tool-result user note, or
// nothing when a call still awaits its result or the note would be empty; a
// result outside its call's window is dropped where it stands.
func pairGatewayToolResults(items []json.RawMessage, computerUse bool) []json.RawMessage {
	type call struct{ id, kind string }
	valid := map[string]bool{}
	for _, item := range items {
		if kind := toolCallKind(gjson.GetBytes(item, "type").String()); kind != "" {
			valid[callID(item)] = true
		}
	}
	out := make([]json.RawMessage, 0, len(items))
	resolved := map[string]bool{}
	consumed := map[int]bool{}
	var pending []call
	start := -1
	inTurn := false
	flush := func() {
		for _, c := range pending {
			if resolved[c.id] {
				continue
			}
			resolved[c.id] = true
			if later := laterToolResult(items, start, c.id, consumed); later >= 0 {
				consumed[later] = true
				out = append(out, items[later])
				continue
			}
			out = append(out, syntheticToolResult(c.id, c.kind, computerUse))
		}
		pending = nil
	}
	for index, item := range items {
		parsed := gjson.ParseBytes(item)
		kind := parsed.Get("type").String()
		switch {
		case toolCallKind(kind) != "" || kind == "reasoning" || parsed.Get("role").String() == "assistant":
			if !inTurn {
				flush()
				start, inTurn = index, true
			}
			if callKind := toolCallKind(kind); callKind != "" {
				pending = append(pending, call{id: callID(item), kind: callKind})
			}
			out = append(out, item)
		case toolOutputKind(kind) != "":
			inTurn = false
			id := callID(item)
			if consumed[index] || resolved[id] {
				continue
			}
			waiting, answers := false, false
			for _, c := range pending {
				waiting = waiting || !resolved[c.id]
				answers = answers || c.id == id
			}
			switch {
			case answers:
				resolved[id] = true
				out = append(out, item)
			case !valid[id] && !waiting:
				if note := staleToolResult(parsed, id); note != nil {
					out = append(out, note)
				}
			}
		default:
			inTurn = false
			flush()
			out = append(out, item)
		}
	}
	flush()
	return out
}

// laterToolResult is takeRealToolResult: the earliest unconsumed result for
// id positioned after the call's turn began, or -1.
func laterToolResult(items []json.RawMessage, after int, id string, consumed map[int]bool) int {
	for index := after + 1; index < len(items); index++ {
		if !consumed[index] && toolOutputKind(gjson.GetBytes(items[index], "type").String()) != "" && callID(items[index]) == id {
			return index
		}
	}
	return -1
}

// syntheticToolResult is the "No result provided" result as the provider
// encodes it: a function output, or for a computer call the note
// appendResponsesToolResultMessages writes in place of a screenshot.
func syntheticToolResult(id, kind string, computerUse bool) json.RawMessage {
	switch {
	case kind != "computer":
		return jsjson.Object(
			jsjson.Field{Name: "type", Value: jsjson.Marshal("function_call_output")},
			jsjson.Field{Name: "call_id", Value: jsjson.Marshal(id)},
			jsjson.Field{Name: "output", Value: jsjson.Marshal(noResultProvided)},
		)
	case computerUse:
		return assistantNote(fmt.Sprintf("[Computer tool failed before a screenshot was produced; call_id=%s]: %s", id, noResultProvided))
	}
	return assistantNote(fmt.Sprintf("[Orphan computer result; call_id=%s]: %s", id, noResultProvided))
}

// staleToolResult is the stale-tool-result user note for a result answering
// no call: its text parts (functionOutputContent's), nil when none has text.
// The server names no tool for it, except "computer" for a screenshot, which
// has no text.
func staleToolResult(output gjson.Result, id string) json.RawMessage {
	if toolOutputKind(output.Get("type").String()) == "computer" {
		return nil
	}
	var parts []string
	value := output.Get("output")
	switch {
	case value.Type == gjson.String:
		parts = []string{value.String()}
	case value.IsArray():
		legacy := ""
		for _, block := range value.Array() {
			switch block.Get("type").String() {
			case "input_text":
				if legacy != "" {
					parts, legacy = append(parts, legacy), ""
				}
				if text := block.Get("text"); text.Type == gjson.String {
					parts = append(parts, text.String())
				}
			case "output_text", "text":
				legacy += block.Get("text").String()
			case "refusal":
				if refusal := block.Get("refusal").String(); refusal != "" {
					legacy += "[refusal: " + refusal + "]"
				}
			}
		}
		if legacy != "" {
			parts = append(parts, legacy)
		}
	}
	var text []string
	for _, part := range parts {
		if strings.TrimSpace(part) != "" {
			text = append(text, part)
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

// reconstructComputerItems is the Responses server's computer history (a
// computer toolCall and its screenshot toolResult) as
// convertResponsesAssistantMessage and appendResponsesToolResultMessages
// encode it. A model with native computer use takes a completed
// computer_call whose actions are always a list, and a computer_call_output
// answering one; a model without it takes notes carrying only the actions or
// the screenshot.
func reconstructComputerItems(items []json.RawMessage, computerUse bool) []json.RawMessage {
	out := make([]json.RawMessage, 0, len(items))
	calls := map[string]bool{}
	for _, item := range items {
		parsed := gjson.ParseBytes(item)
		id := parsed.Get("call_id").String()
		switch parsed.Get("type").String() {
		case "computer_call":
			actions := json.RawMessage("[]")
			if list := parsed.Get("actions"); list.IsArray() && len(list.Array()) > 0 {
				actions = jsjson.Normalize([]byte(list.Raw))
			} else if action := parsed.Get("action"); jsTruthy(action) {
				actions = jsjson.Marshal([]json.RawMessage{jsjson.Normalize([]byte(action.Raw))})
			}
			if !computerUse {
				out = append(out, assistantNote(fmt.Sprintf("[Previous computer call; call_id=%s]: %s", id, actions)))
				continue
			}
			calls[id] = true
			fields := []jsjson.Field{{Name: "type", Value: jsjson.Marshal("computer_call")}}
			if itemID := parsed.Get("id"); itemID.Exists() {
				fields = append(fields, jsjson.Field{Name: "id", Value: jsjson.Normalize([]byte(itemID.Raw))})
			}
			fields = append(fields, jsjson.Field{Name: "call_id", Value: jsjson.Marshal(id)}, jsjson.Field{Name: "actions", Value: actions})
			if checks := parsed.Get("pending_safety_checks"); checks.Exists() {
				fields = append(fields, jsjson.Field{Name: "pending_safety_checks", Value: jsjson.Normalize([]byte(checks.Raw))})
			}
			out = append(out, jsjson.Object(append(fields, jsjson.Field{Name: "status", Value: jsjson.Marshal("completed")})...))
		case "computer_call_output":
			output := parsed.Get("output")
			if !computerUse {
				screenshot := ""
				if output.Exists() {
					screenshot = string(jsjson.Normalize([]byte(output.Raw)))
				}
				out = append(out, assistantNote(fmt.Sprintf("[Previous computer result; call_id=%s]: %s", id, screenshot)))
				continue
			}
			if !calls[id] {
				out = append(out, item)
				continue
			}
			fields := []jsjson.Field{{Name: "type", Value: jsjson.Marshal("computer_call_output")}, {Name: "call_id", Value: jsjson.Marshal(id)}}
			if output.Exists() {
				fields = append(fields, jsjson.Field{Name: "output", Value: jsjson.Normalize([]byte(output.Raw))})
			}
			checks := json.RawMessage("[]")
			if acknowledged := parsed.Get("acknowledged_safety_checks"); acknowledged.Exists() && acknowledged.Type != gjson.Null {
				checks = jsjson.Normalize([]byte(acknowledged.Raw))
			}
			out = append(out, jsjson.Object(append(fields, jsjson.Field{Name: "acknowledged_safety_checks", Value: checks})...))
		default:
			out = append(out, item)
		}
	}
	return out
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
