package messages

import (
	"encoding/json"
	"strings"
	"testing"
)

func prepare(t *testing.T, body string) (*Prepared, map[string]any) {
	t.Helper()
	var fields map[string]any
	if err := json.Unmarshal([]byte(body), &fields); err != nil {
		t.Fatalf("decode request: %v", err)
	}
	p, apiErr := Prepare(fields)
	if apiErr != nil {
		t.Fatalf("Prepare: %v", apiErr)
	}
	var chat map[string]any
	if err := json.Unmarshal(p.Chat, &chat); err != nil {
		t.Fatalf("decode translated chat body: %v", err)
	}
	return p, chat
}

func TestPrepareMapsMessagesOntoChat(t *testing.T) {
	p, chat := prepare(t, `{
		"model":"claude-x",
		"max_tokens":128,
		"stream":true,
		"system":[{"type":"text","text":"be brief"}],
		"messages":[
			{"role":"user","content":[
				{"type":"text","text":"look"},
				{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AA"}}
			]},
			{"role":"assistant","content":[
				{"type":"text","text":"calling"},
				{"type":"tool_use","id":"toolu_1","name":"f","input":{"a":1}}
			]},
			{"role":"user","content":[
				{"type":"tool_result","tool_use_id":"toolu_1","content":[{"type":"text","text":"done"}]}
			]}
		],
		"tools":[{"name":"f","description":"d","input_schema":{"type":"object"}}],
		"tool_choice":{"type":"tool","name":"f"},
		"stop_sequences":["END"],
		"thinking":{"type":"enabled","budget_tokens":2048},
		"metadata":{"user_id":"u1"}
	}`)

	if p.Model != "claude-x" || p.MaxTokens != 128 || !p.Stream {
		t.Fatalf("prepared = %+v", p)
	}
	if chat["stream"] != true || chat["max_tokens"] != float64(128) {
		t.Errorf("stream/max_tokens = %v/%v", chat["stream"], chat["max_tokens"])
	}
	if chat["thinking_budget"] != float64(2048) || chat["reasoning_effort"] != "medium" {
		t.Errorf("thinking = %v / %v", chat["thinking_budget"], chat["reasoning_effort"])
	}
	if chat["user"] != "u1" {
		t.Errorf("user = %v, want metadata.user_id", chat["user"])
	}

	messages, _ := chat["messages"].([]any)
	if len(messages) != 4 {
		t.Fatalf("messages = %v, want system, user, assistant, tool", messages)
	}
	system := messages[0].(map[string]any)
	if system["role"] != "system" || system["content"] != "be brief" {
		t.Errorf("system = %v", system)
	}

	userParts, _ := messages[1].(map[string]any)["content"].([]any)
	if userParts[0].(map[string]any)["type"] != "text" {
		t.Errorf("user parts = %v", userParts)
	}
	image := userParts[1].(map[string]any)["image_url"].(map[string]any)
	if image["url"] != "data:image/png;base64,AA" {
		t.Errorf("image url = %v", image["url"])
	}

	assistant := messages[2].(map[string]any)
	calls, _ := assistant["tool_calls"].([]any)
	if len(calls) != 1 || calls[0].(map[string]any)["id"] != "toolu_1" {
		t.Errorf("assistant tool calls = %v", calls)
	}
	if calls[0].(map[string]any)["function"].(map[string]any)["arguments"] != `{"a":1}` {
		t.Errorf("tool arguments = %v", calls[0])
	}

	tool := messages[3].(map[string]any)
	if tool["role"] != "tool" || tool["tool_call_id"] != "toolu_1" || tool["content"] != "done" {
		t.Errorf("tool result = %v", tool)
	}

	tools, _ := chat["tools"].([]any)
	fn := tools[0].(map[string]any)["function"].(map[string]any)
	if fn["name"] != "f" || fn["description"] != "d" {
		t.Errorf("tool = %v", tools[0])
	}
	choice := chat["tool_choice"].(map[string]any)
	if choice["type"] != "function" || choice["function"].(map[string]any)["name"] != "f" {
		t.Errorf("tool_choice = %v", choice)
	}
	stops, _ := chat["stop"].([]any)
	if len(stops) != 1 || stops[0] != "END" {
		t.Errorf("stop = %v", chat["stop"])
	}
}

func TestPrepareRejectsHostedTools(t *testing.T) {
	fields := map[string]any{
		"model":    "m",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
		"tools":    []any{map[string]any{"type": "web_search_20250305", "name": "web_search"}},
	}
	if _, apiErr := Prepare(fields); apiErr == nil || !strings.Contains(apiErr.Message, "hosted tool") {
		t.Fatalf("Prepare = %v, want a hosted-tool rejection", apiErr)
	}
}

func TestFromChatBuildsMessage(t *testing.T) {
	p, _ := prepare(t, `{"model":"m","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`)
	translated, err := FromChat([]byte(`{
		"choices":[{"message":{
			"content":"the answer",
			"reasoning_content":"thought",
			"tool_calls":[{"id":"call_1","type":"function","function":{"name":"f","arguments":"{\"a\":1}"}}]
		},"finish_reason":"tool_calls"}],
		"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5,
			"prompt_tokens_details":{"cached_tokens":1}}
	}`), p)
	if err != nil {
		t.Fatalf("FromChat: %v", err)
	}

	var message map[string]any
	if err := json.Unmarshal(translated, &message); err != nil {
		t.Fatal(err)
	}
	if message["type"] != "message" || message["role"] != "assistant" || message["stop_reason"] != "tool_use" {
		t.Errorf("message = %v", message)
	}
	content, _ := message["content"].([]any)
	if len(content) != 3 {
		t.Fatalf("content = %v, want thinking, text, tool_use", content)
	}
	if content[0].(map[string]any)["type"] != "thinking" {
		t.Errorf("first block = %v", content[0])
	}
	if content[1].(map[string]any)["text"] != "the answer" {
		t.Errorf("text block = %v", content[1])
	}
	tool := content[2].(map[string]any)
	if tool["type"] != "tool_use" || tool["id"] != "call_1" || tool["name"] != "f" {
		t.Errorf("tool block = %v", tool)
	}
	if tool["input"].(map[string]any)["a"] != float64(1) {
		t.Errorf("tool input = %v", tool["input"])
	}
	usage := message["usage"].(map[string]any)
	if usage["input_tokens"] != float64(3) || usage["output_tokens"] != float64(2) ||
		usage["cache_read_input_tokens"] != float64(1) {
		t.Errorf("usage = %v", usage)
	}
}

func TestStreamTranslatesTextAndTools(t *testing.T) {
	p, _ := prepare(t, `{"model":"m","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	tr := NewStream(p)

	var frames [][]byte
	frames = append(frames, tr.Start()...)
	frames = append(frames, tr.Feed([]byte(`{"choices":[{"delta":{"content":"hel"}}]}`))...)
	frames = append(frames, tr.Feed([]byte(`{"choices":[{"delta":{"content":"lo"}}]}`))...)
	frames = append(frames, tr.Feed([]byte(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","function":{"name":"f","arguments":"{\"a\":"}}]}}]}`))...)
	frames = append(frames, tr.Feed([]byte(`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"1}"}}]},"finish_reason":"tool_calls"}]}`))...)
	frames = append(frames, tr.Feed([]byte(`{"choices":[],"usage":{"prompt_tokens":2,"completion_tokens":3,"total_tokens":5}}`))...)
	frames = append(frames, tr.Finish()...)

	joined := string(join(frames))
	for _, want := range []string{
		"event: message_start",
		"event: content_block_start",
		"event: content_block_delta",
		"event: content_block_stop",
		"event: message_delta",
		"event: message_stop",
		`"text_delta"`,
		`"input_json_delta"`,
		`"stop_reason":"tool_use"`,
		`"output_tokens":3`,
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("stream is missing %q:\n%s", want, joined)
		}
	}
	if strings.Contains(joined, "[DONE]") {
		t.Error("Messages streams end at message_stop, not [DONE]")
	}
	if !strings.Contains(joined, `"index":0`) || !strings.Contains(joined, `"index":1`) {
		t.Errorf("stream should open text then tool blocks:\n%s", joined)
	}
}

func TestStreamEmitsEmptyBlockForEmptyReply(t *testing.T) {
	p, _ := prepare(t, `{"model":"m","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	tr := NewStream(p)
	tr.Start()
	frames := tr.Finish()
	joined := string(join(frames))
	if !strings.Contains(joined, `"content_block_start"`) || !strings.Contains(joined, `"stop_reason":"end_turn"`) {
		t.Errorf("empty reply should still produce a usable message:\n%s", joined)
	}
}

func join(frames [][]byte) []byte {
	var out []byte
	for _, frame := range frames {
		out = append(out, frame...)
	}
	return out
}
