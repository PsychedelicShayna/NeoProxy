package cursorwire

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/jsjson"
	"github.com/tidwall/gjson"
)

// ParseOpenAIResponses is the auth gateway's Responses route parseRequest
// (openai-responses-server.ts) over a Responses body, as far as the Context
// and prompt-cache key go: instructions and system messages become the
// system prompt; user and developer messages keep only their text, a single
// text part collapsing to a string; an assistant message is one text block
// signed with its item id; reasoning and tool calls join the assistant turn
// they follow; tool outputs become tool results. header looks up an inbound
// header for the prompt-cache key.
//
// Native computer use is not bridged: NeoProxy serves no computer tool.
func ParseOpenAIResponses(body []byte, header func(string) string) (*Request, error) {
	root := gjson.ParseBytes(body)
	if !root.IsObject() {
		return nil, fmt.Errorf("openai-responses: request body must be an object")
	}
	if root.Get("prompt_cache_options").Exists() || root.Get("prompt_cache_breakpoint").Exists() {
		return nil, fmt.Errorf("prompt_cache_options and prompt_cache_breakpoint are not supported")
	}
	out := &Request{ModelID: root.Get("model").String(), Stream: root.Get("stream").Type == gjson.True}
	var system []string
	if instructions := root.Get("instructions"); instructions.Type == gjson.String && instructions.String() != "" {
		system = append(system, instructions.String())
	}
	// ensureAssistantPlaceholder: reasoning and tool calls extend the last
	// assistant turn, or open an empty one.
	assistant := func() *Message {
		messages := out.Context.Messages
		if len(messages) == 0 || messages[len(messages)-1].Role != "assistant" {
			out.Context.Messages = append(out.Context.Messages, Message{Role: "assistant", API: "openai-responses", Provider: "openai", Model: out.ModelID, Blocks: []Block{}})
		}
		return &out.Context.Messages[len(out.Context.Messages)-1]
	}
	switch input := root.Get("input"); {
	case input.Type == gjson.String:
		out.Context.Messages = append(out.Context.Messages, Message{Role: "user", Plain: true, Text: input.String()})
	case input.IsArray():
		for _, item := range input.Array() {
			kind := item.Get("type").String()
			if !item.Get("type").Exists() && item.Get("role").Exists() {
				kind = "message"
			}
			switch kind {
			case "message":
				content := item.Get("content")
				switch role := item.Get("role").String(); role {
				case "system":
					msg := responsesInputContent(content)
					flat := msg.Text
					if !msg.Plain {
						var joined strings.Builder
						for _, part := range msg.Parts {
							joined.WriteString(part.Text)
						}
						flat = joined.String()
					}
					hasNativeRefs := false
					for _, part := range content.Array() {
						if kind := part.Get("type").String(); kind == "input_image" || kind == "input_file" {
							hasNativeRefs = true
						}
					}
					if hasNativeRefs {
						msg.Role = "developer"
						out.Context.Messages = append(out.Context.Messages, msg)
					} else if flat != "" {
						system = append(system, flat)
					}
				case "user", "developer":
					msg := responsesInputContent(content)
					msg.Role = role
					out.Context.Messages = append(out.Context.Messages, msg)
				case "assistant":
					out.Context.Messages = append(out.Context.Messages, Message{Role: "assistant", API: "openai-responses", Provider: "openai", Model: out.ModelID,
						Blocks: responsesOutputText(content, item.Get("id"), item.Get("phase"))})
				}
			case "reasoning":
				var text strings.Builder
				for _, part := range item.Get("summary").Array() {
					text.WriteString(part.Get("text").String())
				}
				if text.Len() == 0 {
					for _, part := range item.Get("content").Array() {
						text.WriteString(part.Get("text").String())
					}
				}
				block := Block{Type: "thinking", Thinking: text.String(), ThinkingSignature: string(jsjson.Normalize([]byte(item.Raw)))}
				if id := item.Get("id"); id.Type == gjson.String && id.String() != "" {
					block.ItemID = id.String()
				}
				turn := assistant()
				turn.Blocks = append(turn.Blocks, block)
			case "function_call":
				raw := "{}"
				if arguments := item.Get("arguments"); arguments.Exists() && arguments.Type != gjson.Null {
					raw = arguments.String()
				}
				value, ok := ParseJSON(raw)
				if !ok {
					return nil, fmt.Errorf("openai-responses: function_call %s has invalid JSON arguments", item.Get("call_id").String())
				}
				args, isObject := value.(*JSONObject)
				if !isObject {
					args = &JSONObject{}
				}
				block := Block{Type: "toolCall", ID: item.Get("call_id").String(), Name: item.Get("name").String(), Arguments: args}
				if id := item.Get("id"); id.Type == gjson.String && id.String() != "" {
					block.ThoughtSignature = id.String()
				}
				turn := assistant()
				turn.Blocks = append(turn.Blocks, block)
			case "custom_tool_call":
				args := &JSONObject{}
				args.Set("input", item.Get("input").String())
				name := item.Get("name").String()
				block := Block{Type: "toolCall", ID: item.Get("call_id").String(), Name: name, Arguments: args, CustomWireName: name}
				if id := item.Get("id"); id.Type == gjson.String && id.String() != "" {
					block.ThoughtSignature = id.String()
				}
				turn := assistant()
				turn.Blocks = append(turn.Blocks, block)
			case "function_call_output", "custom_tool_call_output":
				out.Context.Messages = append(out.Context.Messages, Message{Role: "toolResult", ToolCallID: item.Get("call_id").String(),
					Parts: responsesFunctionOutput(item.Get("output"))})
			}
		}
	}
	if len(system) > 0 {
		out.Context.SystemPrompt = system
	}
	for _, tool := range root.Get("tools").Array() {
		if tool.Get("type").String() == "computer" {
			// buildTools' native computer tool: no description or parameters.
			out.Context.Tools = append(out.Context.Tools, Tool{Name: "computer", Parameters: &JSONObject{}, Native: "computer"})
			continue
		}
		if tool.Get("type").String() != "function" {
			continue
		}
		parameters := any(&JSONObject{})
		if raw := tool.Get("parameters"); raw.Exists() && raw.Type != gjson.Null {
			parameters = FromGJSON(raw)
		}
		entry := Tool{Name: tool.Get("name").String(), Description: tool.Get("description").String(), Parameters: parameters}
		if strict := tool.Get("strict"); strict.Type == gjson.True || strict.Type == gjson.False {
			value := strict.Bool()
			entry.Strict = &value
		}
		out.Context.Tools = append(out.Context.Tools, entry)
	}
	out.PromptCacheKey = readBodyCacheKey(root)
	if out.PromptCacheKey == "" && header != nil {
		for _, name := range cacheKeyHeaders {
			if value := header(name); value != "" {
				out.PromptCacheKey = value
				break
			}
		}
	}
	if strings.TrimSpace(out.PromptCacheKey) == "" {
		out.PromptCacheKey = ""
	}
	return out, nil
}

// responsesInputContent is inputContentParts: the text of an input message,
// a single text part as a string.
func responsesInputContent(content gjson.Result) Message {
	if content.Type == gjson.String {
		return Message{Plain: true, Text: content.String()}
	}
	parts := []Part{}
	for _, part := range content.Array() {
		if kind := part.Get("type").String(); kind == "input_text" || kind == "text" {
			parts = append(parts, Part{Text: part.Get("text").String()})
		}
	}
	if len(parts) == 1 {
		return Message{Plain: true, Text: parts[0].Text}
	}
	return Message{Parts: parts}
}

// responsesOutputText is outputTextOf: an assistant message's text, refusals
// included, as one block signed with the item id and phase.
func responsesOutputText(content, id, phase gjson.Result) []Block {
	signature := responsesTextSignature(id, phase)
	if content.Type == gjson.String {
		if content.String() == "" {
			return []Block{}
		}
		return []Block{{Type: "text", Text: content.String(), TextSignature: signature}}
	}
	var text strings.Builder
	for _, part := range content.Array() {
		switch part.Get("type").String() {
		case "output_text", "text":
			text.WriteString(part.Get("text").String())
		case "refusal":
			text.WriteString("[refusal: " + part.Get("refusal").String() + "]")
		}
	}
	if text.Len() == 0 {
		return []Block{}
	}
	return []Block{{Type: "text", Text: text.String(), TextSignature: signature}}
}

// responsesTextSignature is messageTextSignature: encodeTextSignatureV1 of the
// item id and a known phase; a phase without an id gets a fresh message id.
func responsesTextSignature(id, phase gjson.Result) string {
	knownPhase := ""
	if value := phase.String(); phase.Type == gjson.String && (value == "commentary" || value == "final_answer") {
		knownPhase = value
	}
	messageID := ""
	if id.Type == gjson.String && id.String() != "" {
		messageID = id.String()
	} else if knownPhase != "" {
		buf := make([]byte, 16)
		_, _ = rand.Read(buf)
		messageID = "msg_" + hex.EncodeToString(buf)
	} else {
		return ""
	}
	signature := &JSONObject{}
	signature.Set("v", float64(1))
	signature.Set("id", messageID)
	if knownPhase != "" {
		signature.Set("phase", knownPhase)
	}
	return StringifyJSON(signature)
}

// responsesFunctionOutput is functionOutputContent: a tool output's text and
// data-URI images, adjacent output text merged, never empty.
func responsesFunctionOutput(output gjson.Result) []Part {
	if output.Type == gjson.String {
		return []Part{{Text: output.String()}}
	}
	if !output.IsArray() {
		return []Part{{Text: ""}}
	}
	parts := []Part{}
	legacy := ""
	flush := func() {
		if legacy != "" {
			parts = append(parts, Part{Text: legacy})
			legacy = ""
		}
	}
	for _, block := range output.Array() {
		switch block.Get("type").String() {
		case "input_text":
			flush()
			if text := block.Get("text"); text.Type == gjson.String {
				parts = append(parts, Part{Text: text.String()})
			}
		case "output_text", "text":
			legacy += block.Get("text").String()
		case "refusal":
			if refusal := block.Get("refusal").String(); refusal != "" {
				legacy += "[refusal: " + refusal + "]"
			}
		case "input_image":
			flush()
			if data, mimeType, ok := decodeDataURI(block.Get("image_url").String()); ok {
				parts = append(parts, Part{Image: true, Data: data, MimeType: mimeType})
			}
		}
	}
	flush()
	if len(parts) == 0 {
		return []Part{{Text: ""}}
	}
	return parts
}
