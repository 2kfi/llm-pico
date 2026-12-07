// Package messages translates Anthropic's Messages API onto the chat-completions
// shape the proxy speaks internally.
//
// The outbound direction already lives in the Anthropic adapter, which turns a
// chat request into a Messages request. This package is the mirror image: it
// accepts /anthropic/v1/messages from an Anthropic client and reuses the same
// dispatch pipeline, so a Claude-shaped caller can be served by any configured
// provider.
package messages

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/arkan/llm-pico/internal/httpx"
)

// Prepared is a Messages create request translated into a chat-completions
// request.
type Prepared struct {
	Chat      []byte
	Model     string
	Stream    bool
	MaxTokens int
	Fields    map[string]any
}

// Prepare translates a decoded /anthropic/v1/messages body.
func Prepare(fields map[string]any) (*Prepared, *httpx.Error) {
	p := &Prepared{Model: str(fields["model"]), Fields: fields}
	if v, ok := fields["stream"].(bool); ok {
		p.Stream = v
	}
	if v := number(fields["max_tokens"]); v > 0 {
		p.MaxTokens = int(v)
	}

	chat := map[string]any{"model": p.Model}
	messages := []any{}
	if system := systemText(fields["system"]); system != "" {
		messages = append(messages, map[string]any{"role": "system", "content": system})
	}

	raw, ok := fields["messages"].([]any)
	if !ok {
		return nil, httpx.BadRequest("field 'messages' must be an array")
	}
	if len(raw) == 0 {
		return nil, httpx.BadRequest("field 'messages' must not be empty")
	}
	for i, value := range raw {
		item, ok := value.(map[string]any)
		if !ok {
			return nil, httpx.BadRequest(fmt.Sprintf("messages[%d] must be an object", i))
		}
		converted, apiErr := convertMessage(item, i)
		if apiErr != nil {
			return nil, apiErr
		}
		messages = append(messages, converted...)
	}
	chat["messages"] = messages

	if p.Stream {
		chat["stream"] = true
		// Usage on the terminal chunk is what settles the reservation.
		chat["stream_options"] = map[string]any{"include_usage": true}
	}
	if p.MaxTokens > 0 {
		chat["max_tokens"] = p.MaxTokens
	}
	for _, name := range []string{"temperature", "top_p"} {
		if v, ok := fields[name]; ok {
			chat[name] = v
		}
	}
	if stops, ok := fields["stop_sequences"].([]any); ok && len(stops) > 0 {
		chat["stop"] = stops
	}
	if metadata, ok := fields["metadata"].(map[string]any); ok {
		if id := str(metadata["user_id"]); id != "" {
			chat["user"] = id
		}
	}

	if tools, ok := fields["tools"]; ok {
		converted, apiErr := convertTools(tools)
		if apiErr != nil {
			return nil, apiErr
		}
		if len(converted) > 0 {
			chat["tools"] = converted
		}
	}
	if choice, ok := fields["tool_choice"]; ok {
		converted, apiErr := convertToolChoice(choice)
		if apiErr != nil {
			return nil, apiErr
		}
		if converted != nil {
			chat["tool_choice"] = converted
		}
	}

	if thinking, ok := fields["thinking"].(map[string]any); ok && str(thinking["type"]) == "enabled" {
		budget := int(number(thinking["budget_tokens"]))
		// The Anthropic adapter honours the exact budget; the effort preset
		// lets OpenAI and Gemini upstreams enable thinking too.
		if budget > 0 {
			chat["thinking_budget"] = budget
			chat["reasoning_effort"] = effortForBudget(budget)
		}
	}

	body, err := json.Marshal(chat)
	if err != nil {
		return nil, httpx.Internal("failed to encode translated request")
	}
	p.Chat = body
	return p, nil
}

// systemText flattens Anthropic's top-level system string or block array.
func systemText(v any) string {
	switch system := v.(type) {
	case string:
		return system
	case []any:
		var parts []string
		for _, raw := range system {
			block, ok := raw.(map[string]any)
			if !ok || str(block["type"]) != "text" {
				continue
			}
			if text := str(block["text"]); text != "" {
				parts = append(parts, text)
			}
		}
		return strings.Join(parts, "\n")
	}
	return ""
}

// convertMessage maps one Anthropic message onto chat messages. Tool results
// become separate tool-role messages because chat completions has no block
// shape that can carry them.
func convertMessage(item map[string]any, i int) ([]any, *httpx.Error) {
	role := str(item["role"])
	if role != "user" && role != "assistant" {
		return nil, httpx.BadRequest(fmt.Sprintf("messages[%d].role must be 'user' or 'assistant'", i))
	}
	switch content := item["content"].(type) {
	case string:
		if content == "" {
			return nil, nil
		}
		return []any{map[string]any{"role": role, "content": content}}, nil
	case []any:
		return convertBlocks(role, content, i)
	case nil:
		return nil, httpx.BadRequest(fmt.Sprintf("messages[%d].content is required", i))
	default:
		return nil, httpx.BadRequest(fmt.Sprintf("messages[%d].content must be a string or an array of content blocks", i))
	}
}

func convertBlocks(role string, blocks []any, i int) ([]any, *httpx.Error) {
	var parts, calls, results []any
	for j, raw := range blocks {
		block, ok := raw.(map[string]any)
		if !ok {
			return nil, httpx.BadRequest(fmt.Sprintf("messages[%d].content[%d] must be an object", i, j))
		}
		switch kind := str(block["type"]); kind {
		case "text":
			if text := str(block["text"]); text != "" {
				parts = append(parts, map[string]any{"type": "text", "text": text})
			}
		case "image":
			source, _ := block["source"].(map[string]any)
			url := imageURL(source)
			if url == "" {
				return nil, httpx.BadRequest(fmt.Sprintf(
					"messages[%d].content[%d] needs a base64 or url image source", i, j))
			}
			parts = append(parts, map[string]any{"type": "image_url", "image_url": map[string]any{"url": url}})
		case "tool_use":
			if role != "assistant" {
				return nil, httpx.BadRequest("tool_use blocks are only valid in assistant messages")
			}
			name := str(block["name"])
			if name == "" {
				return nil, httpx.BadRequest(fmt.Sprintf("messages[%d].content[%d] tool_use needs a name", i, j))
			}
			id := str(block["id"])
			if id == "" {
				id = "toolu_" + newID()
			}
			calls = append(calls, map[string]any{
				"id":   id,
				"type": "function",
				"function": map[string]any{
					"name":      name,
					"arguments": argumentsString(block["input"]),
				},
			})
		case "tool_result":
			if role != "user" {
				return nil, httpx.BadRequest("tool_result blocks are only valid in user messages")
			}
			id := str(block["tool_use_id"])
			if id == "" {
				return nil, httpx.BadRequest(fmt.Sprintf("messages[%d].content[%d] tool_result needs a tool_use_id", i, j))
			}
			results = append(results, map[string]any{
				"role":         "tool",
				"tool_call_id": id,
				"content":      toolResultText(block["content"]),
			})
		case "thinking", "redacted_thinking":
			// Opaque replay state from a previous assistant turn; the chat
			// history already carries the answer and tool calls.
		default:
			return nil, httpx.BadRequest(fmt.Sprintf(
				"messages[%d].content[%d] type '%s' is not supported", i, j, kind))
		}
	}

	out := results
	if len(parts) > 0 || len(calls) > 0 {
		message := map[string]any{"role": role}
		switch {
		case len(parts) == 1 && role != "assistant" && str(parts[0].(map[string]any)["type"]) == "text":
			message["content"] = parts[0].(map[string]any)["text"]
		case len(parts) == 0:
			message["content"] = nil
		default:
			message["content"] = parts
		}
		if len(calls) > 0 {
			message["tool_calls"] = calls
		}
		out = append(out, message)
	}
	return out, nil
}

func imageURL(source map[string]any) string {
	switch str(source["type"]) {
	case "base64":
		data := str(source["data"])
		if data == "" {
			return ""
		}
		return "data:" + str(source["media_type"]) + ";base64," + data
	case "url":
		return str(source["url"])
	}
	return ""
}

// toolResultText flattens a tool result's string or text-block content.
func toolResultText(v any) string {
	switch content := v.(type) {
	case nil:
		return ""
	case string:
		return content
	case []any:
		var texts []string
		for _, raw := range content {
			if block, ok := raw.(map[string]any); ok && str(block["type"]) == "text" {
				if text := str(block["text"]); text != "" {
					texts = append(texts, text)
				}
			}
		}
		if len(texts) > 0 {
			return strings.Join(texts, "\n")
		}
	}
	encoded, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(encoded)
}

// convertTools maps Anthropic's flat tool declarations onto chat's nested
// function tools.
func convertTools(v any) ([]any, *httpx.Error) {
	list, ok := v.([]any)
	if !ok {
		return nil, httpx.BadRequest("field 'tools' must be an array")
	}
	out := make([]any, 0, len(list))
	for _, raw := range list {
		tool, ok := raw.(map[string]any)
		if !ok {
			return nil, httpx.BadRequest("every tool must be an object")
		}
		kind := str(tool["type"])
		if kind != "" && kind != "custom" {
			return nil, httpx.BadRequest(fmt.Sprintf(
				"tool type '%s' is a hosted tool and cannot be proxied; only custom tools are supported", kind))
		}
		name := str(tool["name"])
		if name == "" {
			return nil, httpx.BadRequest("every tool needs a name")
		}
		fn := map[string]any{"name": name}
		if description := str(tool["description"]); description != "" {
			fn["description"] = description
		}
		if schema, ok := tool["input_schema"]; ok {
			fn["parameters"] = schema
		} else {
			fn["parameters"] = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		out = append(out, map[string]any{"type": "function", "function": fn})
	}
	return out, nil
}

func convertToolChoice(v any) (any, *httpx.Error) {
	choice, ok := v.(map[string]any)
	if !ok {
		return nil, nil
	}
	switch kind := str(choice["type"]); kind {
	case "", "auto":
		return "auto", nil
	case "any":
		return "required", nil
	case "none":
		return "none", nil
	case "tool":
		name := str(choice["name"])
		if name == "" {
			return nil, httpx.BadRequest("tool_choice type 'tool' requires a name")
		}
		return map[string]any{"type": "function", "function": map[string]any{"name": name}}, nil
	default:
		return nil, httpx.BadRequest(fmt.Sprintf("tool_choice type '%s' is not supported", kind))
	}
}

// effortForBudget approximates an Anthropic thinking budget as the effort
// preset other upstreams understand.
func effortForBudget(budget int) string {
	switch {
	case budget < 2048:
		return "low"
	case budget < 8192:
		return "medium"
	default:
		return "high"
	}
}

// argumentsString keeps a tool_use input as the JSON string chat completions
// expects.
func argumentsString(v any) string {
	switch input := v.(type) {
	case nil:
		return "{}"
	case string:
		return input
	default:
		encoded, err := json.Marshal(input)
		if err != nil {
			return "{}"
		}
		return string(encoded)
	}
}

func str(v any) string {
	s, _ := v.(string)
	return s
}

func number(v any) float64 {
	n, _ := v.(float64)
	return n
}

func newID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "0000000000000000"
	}
	return hex.EncodeToString(b[:])
}
