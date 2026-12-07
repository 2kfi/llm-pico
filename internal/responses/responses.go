// Package responses translates between OpenAI's Responses API and the
// chat-completions shape the proxy speaks internally.
//
// Every upstream adapter already normalises to chat completions, so translating
// at this boundary gives the Responses API to OpenAI, Gemini, Anthropic and
// compatible upstreams alike with no adapter changes. Hosted tools (web search,
// file search, computer use) have no chat equivalent and are rejected with a
// clear message instead of being silently dropped.
package responses

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/arkan/llm-pico/internal/httpx"
)

// Prepared is a Responses create request translated into a chat-completions
// request. Messages is the chat history the request produced, kept so a later
// previous_response_id turn can prepend it.
type Prepared struct {
	Chat     []byte
	Messages []any
	// Input is the Responses-shaped list of items this request submitted,
	// kept for GET /v1/responses/{id}/input_items.
	Input     []any
	Model     string
	Stream    bool
	Store     bool
	MaxTokens int
	Fields    map[string]any
}

// Prepare translates a decoded Responses request body. previous holds the chat
// messages of a prior response when the caller sent previous_response_id.
func Prepare(fields map[string]any, previous []any) (*Prepared, *httpx.Error) {
	p := &Prepared{Model: str(fields["model"]), Fields: fields, Store: true}
	if v, ok := fields["store"].(bool); ok {
		p.Store = v
	}
	if v, ok := fields["stream"].(bool); ok {
		p.Stream = v
	}
	if v := number(fields["max_output_tokens"]); v > 0 {
		p.MaxTokens = int(v)
	}
	if v, ok := fields["background"].(bool); ok && v {
		return nil, httpx.BadRequest("background mode is not supported")
	}
	if _, ok := fields["conversation"]; ok {
		return nil, httpx.BadRequest("field 'conversation' is not supported; use previous_response_id")
	}
	if _, ok := fields["prompt"]; ok {
		return nil, httpx.BadRequest("field 'prompt' (stored prompt templates) is not supported")
	}
	if mods, ok := fields["modalities"].([]any); ok {
		for _, m := range mods {
			if str(m) == "audio" {
				return nil, httpx.BadRequest("audio output is not supported on this endpoint")
			}
		}
	}

	chat := map[string]any{"model": p.Model}
	messages := []any{}
	if instr := str(fields["instructions"]); instr != "" {
		messages = append(messages, map[string]any{"role": "system", "content": instr})
	}
	messages = append(messages, previous...)

	switch input := fields["input"].(type) {
	case string:
		messages = append(messages, map[string]any{"role": "user", "content": input})
		p.Input = []any{inputMessage(input)}
	case []any:
		p.Input = make([]any, 0, len(input))
		for i, raw := range input {
			item, ok := raw.(map[string]any)
			if !ok {
				return nil, httpx.BadRequest(fmt.Sprintf("input[%d] must be an object", i))
			}
			out, apiErr := inputItem(item)
			if apiErr != nil {
				return nil, apiErr
			}
			messages = append(messages, out...)
			p.Input = append(p.Input, normalizeInputItem(item))
		}
	case nil:
		return nil, httpx.BadRequest("field 'input' is required")
	default:
		return nil, httpx.BadRequest("field 'input' must be a string or an array of input items")
	}
	chat["messages"] = messages
	p.Messages = messages

	if p.Stream {
		chat["stream"] = true
		// Usage on the terminal chunk is what settles the reservation.
		chat["stream_options"] = map[string]any{"include_usage": true}
	}
	if p.MaxTokens > 0 {
		chat["max_tokens"] = p.MaxTokens
	}
	for _, name := range []string{"temperature", "top_p", "presence_penalty", "frequency_penalty", "seed", "user"} {
		if v, ok := fields[name]; ok {
			chat[name] = v
		}
	}
	if reasoning, ok := fields["reasoning"].(map[string]any); ok {
		if effort := str(reasoning["effort"]); effort != "" {
			chat["reasoning_effort"] = effort
		}
	}
	if text, ok := fields["text"].(map[string]any); ok {
		format, apiErr := responseFormat(text["format"])
		if apiErr != nil {
			return nil, apiErr
		}
		if format != nil {
			chat["response_format"] = format
		}
	}
	if tools, ok := fields["tools"]; ok {
		converted, apiErr := convertTools(tools)
		if apiErr != nil {
			return nil, apiErr
		}
		chat["tools"] = converted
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
	if v, ok := fields["parallel_tool_calls"]; ok {
		chat["parallel_tool_calls"] = v
	}

	body, err := json.Marshal(chat)
	if err != nil {
		return nil, httpx.Internal("failed to encode translated request")
	}
	p.Chat = body
	return p, nil
}

// inputMessage renders a string input as the message item the Responses API
// lists for a request.
func inputMessage(text string) map[string]any {
	return map[string]any{
		"id":      "msg_" + newID(),
		"type":    "message",
		"status":  "completed",
		"role":    "user",
		"content": []any{map[string]any{"type": "input_text", "text": text}},
	}
}

// normalizeInputItem copies a submitted item and gives it the id the list
// endpoint reports; the caller's map is left untouched.
func normalizeInputItem(item map[string]any) map[string]any {
	out := make(map[string]any, len(item)+1)
	for k, v := range item {
		out[k] = v
	}
	kind := str(out["type"])
	if kind == "" {
		kind = "message"
		out["type"] = kind
	}
	if _, ok := out["id"]; ok {
		return out
	}
	switch kind {
	case "message":
		out["id"] = "msg_" + newID()
	case "function_call":
		out["id"] = "fc_" + newID()
	case "function_call_output":
		out["id"] = "fco_" + newID()
	case "reasoning":
		out["id"] = "rs_" + newID()
	default:
		out["id"] = "item_" + newID()
	}
	return out
}

// inputItem converts one Responses input item into zero or more chat messages.
func inputItem(item map[string]any) ([]any, *httpx.Error) {
	kind := str(item["type"])
	if kind == "" {
		kind = "message"
	}
	switch kind {
	case "message":
		role := str(item["role"])
		if role == "" {
			role = "user"
		}
		content, apiErr := convertContent(item["content"], role)
		if apiErr != nil {
			return nil, apiErr
		}
		return []any{map[string]any{"role": role, "content": content}}, nil

	case "function_call":
		callID := str(item["call_id"])
		if callID == "" {
			callID = "call_" + newID()
		}
		call := map[string]any{
			"id":   callID,
			"type": "function",
			"function": map[string]any{
				"name":      str(item["name"]),
				"arguments": argumentsString(item["arguments"]),
			},
		}
		return []any{map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{call}}}, nil

	case "function_call_output":
		return []any{map[string]any{
			"role":         "tool",
			"tool_call_id": str(item["call_id"]),
			"content":      toolOutput(item["output"]),
		}}, nil

	case "reasoning":
		// Reasoning items are opaque replay state. Chat upstreams take the
		// assistant message and tool calls, which are already in the history.
		return nil, nil

	case "item_reference":
		return nil, httpx.BadRequest("input item type 'item_reference' is not supported; send the item itself")

	default:
		return nil, httpx.BadRequest(fmt.Sprintf(
			"input item type '%s' is not supported; only messages, function calls and function results can be proxied", kind))
	}
}

// convertContent maps Responses message content onto chat message content.
func convertContent(v any, role string) (any, *httpx.Error) {
	switch content := v.(type) {
	case nil:
		return "", nil
	case string:
		return content, nil
	case []any:
		parts := make([]any, 0, len(content))
		for i, raw := range content {
			part, ok := raw.(map[string]any)
			if !ok {
				return nil, httpx.BadRequest(fmt.Sprintf("content[%d] must be an object", i))
			}
			converted, apiErr := convertPart(part)
			if apiErr != nil {
				return nil, apiErr
			}
			if converted != nil {
				parts = append(parts, converted)
			}
		}
		return parts, nil
	default:
		return nil, httpx.BadRequest("message content must be a string or an array of content parts")
	}
}

func convertPart(part map[string]any) (any, *httpx.Error) {
	switch kind := str(part["type"]); kind {
	case "input_text", "output_text", "text":
		return map[string]any{"type": "text", "text": str(part["text"])}, nil

	case "input_image":
		url := str(part["image_url"])
		if url == "" {
			if str(part["file_id"]) != "" {
				return nil, httpx.BadRequest("image file_id inputs are not supported; send a URL or data URI in image_url")
			}
			return nil, httpx.BadRequest("input_image requires an 'image_url'")
		}
		image := map[string]any{"url": url}
		if detail := str(part["detail"]); detail != "" {
			image["detail"] = detail
		}
		return map[string]any{"type": "image_url", "image_url": image}, nil

	case "input_audio":
		audio, ok := part["input_audio"].(map[string]any)
		if !ok {
			return nil, httpx.BadRequest("input_audio requires an 'input_audio' object")
		}
		return map[string]any{"type": "input_audio", "input_audio": audio}, nil

	case "input_file":
		return nil, httpx.BadRequest("file inputs are not supported; inline the text or send an image data URI")

	case "refusal":
		return map[string]any{"type": "text", "text": str(part["refusal"])}, nil

	default:
		return nil, httpx.BadRequest(fmt.Sprintf("content part type '%s' is not supported", kind))
	}
}

// responseFormat maps text.format onto chat completions response_format.
func responseFormat(v any) (any, *httpx.Error) {
	format, ok := v.(map[string]any)
	if !ok {
		return nil, nil
	}
	switch kind := str(format["type"]); kind {
	case "", "text":
		return nil, nil
	case "json_object":
		return map[string]any{"type": "json_object"}, nil
	case "json_schema":
		schema := map[string]any{}
		for _, name := range []string{"name", "description", "schema", "strict"} {
			if field, ok := format[name]; ok {
				schema[name] = field
			}
		}
		if str(schema["name"]) == "" {
			return nil, httpx.BadRequest("text.format.name is required when text.format.type is json_schema")
		}
		return map[string]any{"type": "json_schema", "json_schema": schema}, nil
	default:
		return nil, httpx.BadRequest(fmt.Sprintf("text.format type '%s' is not supported", kind))
	}
}

// convertTools maps Responses' flat function tools onto chat's nested shape.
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
		if kind == "" {
			kind = "function"
		}
		if kind != "function" {
			return nil, httpx.BadRequest(fmt.Sprintf(
				"tool type '%s' is a hosted tool and cannot be proxied; only function tools are supported", kind))
		}
		fn := map[string]any{"name": str(tool["name"])}
		for _, name := range []string{"description", "parameters", "strict"} {
			if field, ok := tool[name]; ok {
				fn[name] = field
			}
		}
		out = append(out, map[string]any{"type": "function", "function": fn})
	}
	return out, nil
}

func convertToolChoice(v any) (any, *httpx.Error) {
	switch choice := v.(type) {
	case string:
		switch choice {
		case "auto", "none", "required":
			return choice, nil
		}
		return nil, httpx.BadRequest(fmt.Sprintf("tool_choice '%s' is not supported", choice))
	case map[string]any:
		if str(choice["type"]) != "function" {
			return nil, httpx.BadRequest("only function tool_choice is supported")
		}
		name := str(choice["name"])
		if name == "" {
			if fn, ok := choice["function"].(map[string]any); ok {
				name = str(fn["name"])
			}
		}
		if name == "" {
			return nil, httpx.BadRequest("function tool_choice requires a 'name'")
		}
		return map[string]any{"type": "function", "function": map[string]any{"name": name}}, nil
	}
	return nil, nil
}

// argumentsString keeps a function call's arguments as the JSON string chat
// completions expect, accepting an object from callers that send one.
func argumentsString(v any) string {
	switch args := v.(type) {
	case nil:
		return "{}"
	case string:
		return args
	default:
		encoded, err := json.Marshal(args)
		if err != nil {
			return "{}"
		}
		return string(encoded)
	}
}

// toolOutput flattens a function_call_output's output into chat tool content.
func toolOutput(v any) string {
	switch output := v.(type) {
	case nil:
		return ""
	case string:
		return output
	case []any:
		var texts []string
		for _, raw := range output {
			if part, ok := raw.(map[string]any); ok {
				if text := str(part["text"]); text != "" {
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

// chatUsage is the subset of a chat completion's usage block the Responses
// shape exposes.
type chatUsage struct {
	PromptTokens        int `json:"prompt_tokens"`
	CompletionTokens    int `json:"completion_tokens"`
	TotalTokens         int `json:"total_tokens"`
	PromptTokensDetails struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	CompletionTokensDetails struct {
		ReasoningTokens int `json:"reasoning_tokens"`
	} `json:"completion_tokens_details"`
}

// chatReply is the decoded upstream chat completion.
type chatReply struct {
	Choices []struct {
		Message struct {
			Content          string `json:"content"`
			Refusal          string `json:"refusal"`
			ReasoningContent string `json:"reasoning_content"`
			ToolCalls        []struct {
				ID               string `json:"id"`
				ThoughtSignature string `json:"thought_signature"`
				Function         struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
			Annotations []map[string]any `json:"annotations"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage chatUsage `json:"usage"`
}

// Result is the translated response plus the assistant message to append to the
// stored conversation.
type Result struct {
	Body      []byte
	ID        string
	Assistant map[string]any
}

// FromChat translates a buffered chat completion into a Responses object.
func FromChat(body []byte, p *Prepared) (*Result, error) {
	var reply chatReply
	if err := json.Unmarshal(body, &reply); err != nil {
		return nil, fmt.Errorf("decode upstream response: %w", err)
	}
	if len(reply.Choices) == 0 {
		return nil, fmt.Errorf("upstream returned no choices")
	}
	choice := reply.Choices[0]

	text := outputState{
		Reasoning: choice.Message.ReasoningContent,
		Text:      choice.Message.Content,
		Refusal:   choice.Message.Refusal,
	}
	for _, annotation := range choice.Message.Annotations {
		text.Annotations = append(text.Annotations, annotationObject(annotation))
	}
	for _, call := range choice.Message.ToolCalls {
		text.Tools = append(text.Tools, toolCall{
			ID:        call.ID,
			Name:      call.Function.Name,
			Arguments: call.Function.Arguments,
			Signature: call.ThoughtSignature,
		})
	}

	id := "resp_" + newID()
	response := buildResponse(p, id, time.Now().Unix(), "completed", text, reply.Usage, choice.FinishReason)
	encoded, err := json.Marshal(response)
	if err != nil {
		return nil, err
	}
	return &Result{Body: encoded, ID: id, Assistant: assistantMessage(text)}, nil
}

// outputState is everything a response can contain, in generation order.
type outputState struct {
	Reasoning   string
	Text        string
	Refusal     string
	Annotations []any
	Tools       []toolCall
}

type toolCall struct {
	ID        string
	Name      string
	Arguments string
	// Signature is Gemini 3's opaque replay token; it rides the stored chat
	// history so a tool loop survives a second turn.
	Signature string
}

// buildResponse renders the Responses object shared by buffered and streamed
// replies.
func buildResponse(p *Prepared, id string, created int64, status string, state outputState, u chatUsage, finish string) map[string]any {
	incomplete := any(nil)
	switch finish {
	case "length":
		status = "incomplete"
		incomplete = map[string]any{"reason": "max_output_tokens"}
	case "content_filter":
		status = "incomplete"
		incomplete = map[string]any{"reason": "content_filter"}
	}

	response := map[string]any{
		"id":                   id,
		"object":               "response",
		"created_at":           created,
		"status":               status,
		"background":           false,
		"error":                nil,
		"incomplete_details":   incomplete,
		"instructions":         p.Fields["instructions"],
		"max_output_tokens":    p.Fields["max_output_tokens"],
		"model":                p.Model,
		"output":               itemsFor(status, state),
		"parallel_tool_calls":  valueOr(p.Fields["parallel_tool_calls"], true),
		"previous_response_id": p.Fields["previous_response_id"],
		"reasoning":            valueOr(p.Fields["reasoning"], map[string]any{"effort": nil, "summary": nil}),
		"store":                p.Store,
		"temperature":          valueOr(p.Fields["temperature"], 1),
		"text":                 valueOr(p.Fields["text"], map[string]any{"format": map[string]any{"type": "text"}}),
		"tool_choice":          valueOr(p.Fields["tool_choice"], "auto"),
		"tools":                valueOr(p.Fields["tools"], []any{}),
		"top_p":                valueOr(p.Fields["top_p"], 1),
		"truncation":           valueOr(p.Fields["truncation"], "disabled"),
		"usage":                usageObject(u, finish),
		"metadata":             valueOr(p.Fields["metadata"], map[string]any{}),
		"user":                 p.Fields["user"],
	}
	return response
}

// itemsFor keeps the opening in-progress event empty: output only exists once
// the model has produced something.
func itemsFor(status string, state outputState) []any {
	if status == "in_progress" {
		return []any{}
	}
	return outputItems(state)
}

func usageObject(u chatUsage, finish string) map[string]any {
	total := u.TotalTokens
	if total == 0 {
		total = u.PromptTokens + u.CompletionTokens
	}
	return map[string]any{
		"input_tokens":          u.PromptTokens,
		"input_tokens_details":  map[string]any{"cached_tokens": u.PromptTokensDetails.CachedTokens},
		"output_tokens":         u.CompletionTokens,
		"output_tokens_details": map[string]any{"reasoning_tokens": u.CompletionTokensDetails.ReasoningTokens},
		"total_tokens":          total,
	}
}

func outputItems(state outputState) []any {
	items := []any{}
	if state.Reasoning != "" {
		items = append(items, reasoningItem("rs_"+newID(), state.Reasoning))
	}
	if state.Text != "" || state.Refusal != "" || len(state.Tools) == 0 {
		items = append(items, messageItem("msg_"+newID(), state.Text, state.Refusal, state.Annotations))
	}
	for _, call := range state.Tools {
		items = append(items, functionItem("fc_"+newID(), call))
	}
	return items
}

func reasoningItem(id, text string) map[string]any {
	return map[string]any{
		"id":      id,
		"type":    "reasoning",
		"summary": []any{map[string]any{"type": "summary_text", "text": text}},
	}
}

func messageItem(id, text, refusal string, annotations []any) map[string]any {
	if annotations == nil {
		annotations = []any{}
	}
	parts := []any{}
	if text != "" || refusal == "" {
		parts = append(parts, map[string]any{"type": "output_text", "text": text, "annotations": annotations})
	}
	if refusal != "" {
		parts = append(parts, map[string]any{"type": "refusal", "refusal": refusal})
	}
	return map[string]any{
		"id":      id,
		"type":    "message",
		"status":  "completed",
		"role":    "assistant",
		"content": parts,
	}
}

func functionItem(id string, call toolCall) map[string]any {
	return map[string]any{
		"id":        id,
		"type":      "function_call",
		"status":    "completed",
		"call_id":   call.ID,
		"name":      call.Name,
		"arguments": call.Arguments,
	}
}

// assistantMessage renders the reply as the chat assistant message a later
// previous_response_id turn replays upstream.
func assistantMessage(state outputState) map[string]any {
	message := map[string]any{"role": "assistant"}
	if len(state.Tools) == 0 {
		message["content"] = state.Text
		return message
	}
	if state.Text == "" {
		message["content"] = nil
	} else {
		message["content"] = state.Text
	}
	calls := make([]any, 0, len(state.Tools))
	for _, call := range state.Tools {
		entry := map[string]any{
			"id":       call.ID,
			"type":     "function",
			"function": map[string]any{"name": call.Name, "arguments": call.Arguments},
		}
		if call.Signature != "" {
			entry["thought_signature"] = call.Signature
		}
		calls = append(calls, entry)
	}
	message["tool_calls"] = calls
	return message
}

// annotationObject widens a chat url_citation annotation to the Responses shape.
func annotationObject(annotation map[string]any) map[string]any {
	citation, ok := annotation["url_citation"].(map[string]any)
	if !ok {
		return annotation
	}
	out := map[string]any{"type": "url_citation"}
	for k, v := range citation {
		out[k] = v
	}
	return out
}

// valueOr returns v when it is present, otherwise the default.
func valueOr(v, def any) any {
	if v == nil {
		return def
	}
	return v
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
