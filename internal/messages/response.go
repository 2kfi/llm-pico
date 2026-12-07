package messages

import (
	"encoding/json"
	"fmt"
)

// chatUsage is the subset of a chat completion's usage block the Messages
// shape exposes.
type chatUsage struct {
	PromptTokens        int `json:"prompt_tokens"`
	CompletionTokens    int `json:"completion_tokens"`
	TotalTokens         int `json:"total_tokens"`
	PromptTokensDetails struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
}

// chatReply is the decoded upstream chat completion.
type chatReply struct {
	Choices []struct {
		Message struct {
			Content          string `json:"content"`
			ReasoningContent string `json:"reasoning_content"`
			ToolCalls        []struct {
				ID       string `json:"id"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage chatUsage `json:"usage"`
}

// FromChat translates a buffered chat completion into a Messages object.
func FromChat(body []byte, p *Prepared) ([]byte, error) {
	var reply chatReply
	if err := json.Unmarshal(body, &reply); err != nil {
		return nil, fmt.Errorf("decode upstream response: %w", err)
	}
	if len(reply.Choices) == 0 {
		return nil, fmt.Errorf("upstream returned no choices")
	}
	choice := reply.Choices[0]

	content := []any{}
	if choice.Message.ReasoningContent != "" {
		content = append(content, map[string]any{
			"type": "thinking", "thinking": choice.Message.ReasoningContent, "signature": "",
		})
	}
	if choice.Message.Content != "" {
		content = append(content, map[string]any{"type": "text", "text": choice.Message.Content})
	}
	hasTools := false
	for _, call := range choice.Message.ToolCalls {
		hasTools = true
		id := call.ID
		if id == "" {
			id = "toolu_" + newID()
		}
		content = append(content, map[string]any{
			"type": "tool_use", "id": id, "name": call.Function.Name,
			"input": inputObject(call.Function.Arguments),
		})
	}

	message := map[string]any{
		"id":            "msg_" + newID(),
		"type":          "message",
		"role":          "assistant",
		"model":         p.Model,
		"content":       content,
		"stop_reason":   stopReason(choice.FinishReason, hasTools),
		"stop_sequence": nil,
		"usage":         usageObject(reply.Usage),
	}
	return json.Marshal(message)
}

func usageObject(u chatUsage) map[string]any {
	return map[string]any{
		"input_tokens":                u.PromptTokens,
		"output_tokens":               u.CompletionTokens,
		"cache_read_input_tokens":     u.PromptTokensDetails.CachedTokens,
		"cache_creation_input_tokens": 0,
	}
}

// inputObject parses a chat tool call's arguments into the object Anthropic's
// tool_use block requires.
func inputObject(arguments string) any {
	if arguments == "" {
		return map[string]any{}
	}
	var input any
	if err := json.Unmarshal([]byte(arguments), &input); err != nil {
		return map[string]any{}
	}
	if _, ok := input.(map[string]any); !ok {
		return map[string]any{}
	}
	return input
}

// stopReason maps a chat finish reason onto the Messages vocabulary.
func stopReason(finish string, hasTools bool) string {
	switch finish {
	case "length":
		return "max_tokens"
	case "tool_calls", "function_call":
		return "tool_use"
	}
	if hasTools {
		return "tool_use"
	}
	return "end_turn"
}
