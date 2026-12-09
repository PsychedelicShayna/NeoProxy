package openaiwire

import (
	"encoding/json"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/cursorwire"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/jsjson"
)

// ChatServerItems is the chat server route's parse of a client's history
// (openai-chat-server parseRequest, ported as cursorwire.ParseOpenAIChat) as
// the Responses items the gateway reconstruction reads: user content parts,
// assistant text and function calls (arguments restated from their parse, a
// non-object kept under __raw), and tool results with their text, every
// image already hoisted into the user message that follows. Nothing is
// paired or dropped here; transformMessages' passes do that.
func ChatServerItems(messages []cursorwire.Message) []json.RawMessage {
	items := make([]json.RawMessage, 0, len(messages))
	for _, message := range messages {
		switch message.Role {
		case "user", "developer":
			items = append(items, jsjson.Object(
				jsjson.Field{Name: "role", Value: jsjson.Marshal(message.Role)},
				jsjson.Field{Name: "content", Value: chatContentParts(message)},
			))
		case "assistant":
			for _, block := range message.Blocks {
				switch block.Type {
				case "text":
					items = append(items, jsjson.Object(
						jsjson.Field{Name: "role", Value: jsjson.Marshal("assistant")},
						jsjson.Field{Name: "content", Value: jsjson.Marshal(block.Text)},
					))
				case "toolCall":
					items = append(items, jsjson.Object(
						jsjson.Field{Name: "type", Value: jsjson.Marshal("function_call")},
						jsjson.Field{Name: "call_id", Value: jsjson.Marshal(block.ID)},
						jsjson.Field{Name: "name", Value: jsjson.Marshal(block.Name)},
						jsjson.Field{Name: "arguments", Value: jsjson.Marshal(cursorwire.StringifyJSON(block.Arguments))},
					))
				}
			}
		case "toolResult":
			output := make([]json.RawMessage, 0, len(message.Parts))
			for _, part := range message.Parts {
				output = append(output, jsjson.Object(
					jsjson.Field{Name: "type", Value: jsjson.Marshal("input_text")},
					jsjson.Field{Name: "text", Value: jsjson.Marshal(part.Text)},
				))
			}
			items = append(items, jsjson.Object(
				jsjson.Field{Name: "type", Value: jsjson.Marshal("function_call_output")},
				jsjson.Field{Name: "call_id", Value: jsjson.Marshal(message.ToolCallID)},
				jsjson.Field{Name: "output", Value: jsjson.Marshal(output)},
			))
		}
	}
	return items
}

// chatContentParts is a user or developer message's content as a Responses
// client would send it: plain user text as one input_text part, plain
// developer text as a string (each provider's developer encoding then
// treats it as it treats the Responses route's), or its text and image parts
// in order.
func chatContentParts(message cursorwire.Message) json.RawMessage {
	if message.Plain && message.Role == "developer" {
		return jsjson.Marshal(message.Text)
	}
	if message.Plain {
		return jsjson.Marshal([]json.RawMessage{jsjson.Object(
			jsjson.Field{Name: "type", Value: jsjson.Marshal("input_text")},
			jsjson.Field{Name: "text", Value: jsjson.Marshal(message.Text)},
		)})
	}
	parts := make([]json.RawMessage, 0, len(message.Parts))
	for _, part := range message.Parts {
		if part.Image {
			// convertResponsesInputImage: the chat parse keeps no detail.
			parts = append(parts, jsjson.Object(
				jsjson.Field{Name: "type", Value: jsjson.Marshal("input_image")},
				jsjson.Field{Name: "detail", Value: jsjson.Marshal("auto")},
				jsjson.Field{Name: "image_url", Value: jsjson.Marshal("data:" + part.MimeType + ";base64," + part.Data)},
			))
			continue
		}
		parts = append(parts, jsjson.Object(
			jsjson.Field{Name: "type", Value: jsjson.Marshal("input_text")},
			jsjson.Field{Name: "text", Value: jsjson.Marshal(part.Text)},
		))
	}
	return jsjson.Marshal(parts)
}
