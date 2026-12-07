package responses

import (
	"encoding/json"
	"strings"
	"testing"
)

func prepare(t *testing.T, body string, previous []any) (*Prepared, map[string]any) {
	t.Helper()
	var fields map[string]any
	if err := json.Unmarshal([]byte(body), &fields); err != nil {
		t.Fatalf("decode request: %v", err)
	}
	p, apiErr := Prepare(fields, previous)
	if apiErr != nil {
		t.Fatalf("Prepare: %v", apiErr)
	}
	var chat map[string]any
	if err := json.Unmarshal(p.Chat, &chat); err != nil {
		t.Fatalf("decode translated chat body: %v", err)
	}
	return p, chat
}

func TestPrepareMapsRequestOntoChat(t *testing.T) {
	p, chat := prepare(t, `{
		"model":"m",
		"instructions":"be terse",
		"input":"hello",
		"max_output_tokens":128,
		"temperature":0.2,
		"reasoning":{"effort":"high"},
		"text":{"format":{"type":"json_schema","name":"out","schema":{"type":"object"},"strict":true}},
		"tools":[{"type":"function","name":"f","description":"d","parameters":{"type":"object"},"strict":true}],
		"tool_choice":{"type":"function","name":"f"},
		"parallel_tool_calls":false
	}`, nil)

	if p.Model != "m" || p.MaxTokens != 128 || p.Stream {
		t.Fatalf("prepared = %+v, want model m, 128 max tokens, buffered", p)
	}
	if got := number(chat["max_tokens"]); got != 128 {
		t.Errorf("max_tokens = %v, want 128", chat["max_tokens"])
	}
	if chat["reasoning_effort"] != "high" {
		t.Errorf("reasoning_effort = %v, want high", chat["reasoning_effort"])
	}
	format, _ := chat["response_format"].(map[string]any)
	if format["type"] != "json_schema" {
		t.Fatalf("response_format = %v, want json_schema", chat["response_format"])
	}
	tools, _ := chat["tools"].([]any)
	if len(tools) != 1 {
		t.Fatalf("tools = %v, want one", chat["tools"])
	}
	fn, _ := tools[0].(map[string]any)["function"].(map[string]any)
	if fn["name"] != "f" || fn["strict"] != true {
		t.Errorf("function tool = %v, want flat shape nested under function", tools[0])
	}
	choice, _ := chat["tool_choice"].(map[string]any)
	if choice["type"] != "function" {
		t.Errorf("tool_choice = %v, want a function choice", chat["tool_choice"])
	}

	messages, _ := chat["messages"].([]any)
	if len(messages) != 2 {
		t.Fatalf("messages = %v, want system + user", messages)
	}
	system, _ := messages[0].(map[string]any)
	if system["role"] != "system" || system["content"] != "be terse" {
		t.Errorf("system message = %v", messages[0])
	}
}

func TestPrepareReplaysPreviousMessages(t *testing.T) {
	previous := []any{
		map[string]any{"role": "user", "content": "first"},
		map[string]any{"role": "assistant", "content": "answer"},
	}
	_, chat := prepare(t, `{"model":"m","input":"second"}`, previous)
	messages, _ := chat["messages"].([]any)
	if len(messages) != 3 {
		t.Fatalf("messages = %v, want previous history + new turn", messages)
	}
	if messages[2].(map[string]any)["content"] != "second" {
		t.Errorf("last message = %v", messages[2])
	}
}

func TestPrepareMapsInputItems(t *testing.T) {
	_, chat := prepare(t, `{
		"model":"m",
		"input":[
			{"type":"message","role":"user","content":[
				{"type":"input_text","text":"look"},
				{"type":"input_image","image_url":"data:image/png;base64,AA","detail":"high"}
			]},
			{"type":"function_call","call_id":"call_1","name":"f","arguments":"{\"a\":1}"},
			{"type":"function_call_output","call_id":"call_1","output":"done"},
			{"type":"reasoning","summary":[]}
		]
	}`, nil)

	messages, _ := chat["messages"].([]any)
	if len(messages) != 3 {
		t.Fatalf("messages = %v, want user, assistant call, tool result", messages)
	}
	parts, _ := messages[0].(map[string]any)["content"].([]any)
	if parts[0].(map[string]any)["type"] != "text" || parts[1].(map[string]any)["type"] != "image_url" {
		t.Errorf("content parts = %v, want text + image_url", parts)
	}
	call := messages[1].(map[string]any)
	calls, _ := call["tool_calls"].([]any)
	if calls[0].(map[string]any)["id"] != "call_1" {
		t.Errorf("tool call = %v, want call_1", calls[0])
	}
	result := messages[2].(map[string]any)
	if result["role"] != "tool" || result["tool_call_id"] != "call_1" || result["content"] != "done" {
		t.Errorf("tool result = %v", result)
	}
}

func TestPrepareRejectsHostedTools(t *testing.T) {
	fields := map[string]any{"model": "m", "input": "hi", "tools": []any{map[string]any{"type": "web_search"}}}
	if _, apiErr := Prepare(fields, nil); apiErr == nil || !strings.Contains(apiErr.Message, "hosted tool") {
		t.Fatalf("Prepare = %v, want a hosted-tool rejection", apiErr)
	}
}

func TestFromChatBuildsResponse(t *testing.T) {
	p, _ := prepare(t, `{"model":"m","input":"hi"}`, nil)
	result, err := FromChat([]byte(`{
		"choices":[{"message":{
			"role":"assistant",
			"content":"the answer",
			"reasoning_content":"thought",
			"annotations":[{"type":"url_citation","url_citation":{"url":"https://x","title":"x","start_index":0,"end_index":1}}],
			"tool_calls":[{"id":"call_1","type":"function","function":{"name":"f","arguments":"{}"}}]
		},"finish_reason":"tool_calls"}],
		"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5,
			"prompt_tokens_details":{"cached_tokens":1},
			"completion_tokens_details":{"reasoning_tokens":1}}
	}`), p)
	if err != nil {
		t.Fatalf("FromChat: %v", err)
	}

	var response map[string]any
	if err := json.Unmarshal(result.Body, &response); err != nil {
		t.Fatal(err)
	}
	if response["object"] != "response" || response["status"] != "completed" {
		t.Errorf("response = %v, want a completed response object", response)
	}
	usage, _ := response["usage"].(map[string]any)
	if usage["input_tokens"] != float64(3) || usage["output_tokens"] != float64(2) || usage["total_tokens"] != float64(5) {
		t.Errorf("usage = %v", usage)
	}
	output, _ := response["output"].([]any)
	if len(output) != 3 {
		t.Fatalf("output items = %v, want reasoning, message, function_call", output)
	}
	if output[0].(map[string]any)["type"] != "reasoning" {
		t.Errorf("first item = %v, want reasoning", output[0])
	}
	message := output[1].(map[string]any)
	parts, _ := message["content"].([]any)
	part := parts[0].(map[string]any)
	annotations, _ := part["annotations"].([]any)
	if part["text"] != "the answer" || len(annotations) != 1 {
		t.Errorf("message content = %v", parts)
	}
	call := output[2].(map[string]any)
	if call["type"] != "function_call" || call["call_id"] != "call_1" {
		t.Errorf("function call = %v", call)
	}

	if result.ID != response["id"] {
		t.Errorf("result id = %q, response id = %v", result.ID, response["id"])
	}
	if result.Assistant["content"] != "the answer" {
		t.Errorf("assistant message = %v", result.Assistant)
	}
}

func TestFromChatMarksLengthIncomplete(t *testing.T) {
	p, _ := prepare(t, `{"model":"m","input":"hi"}`, nil)
	result, err := FromChat([]byte(`{"choices":[{"message":{"content":"cut"},"finish_reason":"length"}]}`), p)
	if err != nil {
		t.Fatal(err)
	}
	var response map[string]any
	_ = json.Unmarshal(result.Body, &response)
	if response["status"] != "incomplete" {
		t.Errorf("status = %v, want incomplete", response["status"])
	}
	details, _ := response["incomplete_details"].(map[string]any)
	if details["reason"] != "max_output_tokens" {
		t.Errorf("incomplete_details = %v", details)
	}
}

func TestStreamTranslatesTextAndReasoning(t *testing.T) {
	p, _ := prepare(t, `{"model":"m","input":"hi","stream":true}`, nil)
	tr := NewStream(p)

	var frames []string
	collect := func(batch [][]byte) {
		for _, frame := range batch {
			frames = append(frames, string(frame))
		}
	}
	collect(tr.Start())
	collect(tr.Feed([]byte(`{"choices":[{"delta":{"reasoning_content":"think"}}]}`)))
	collect(tr.Feed([]byte(`{"choices":[{"delta":{"content":"hel"}}]}`)))
	collect(tr.Feed([]byte(`{"choices":[{"delta":{"content":"lo"},"finish_reason":"stop"}]}`)))
	collect(tr.Feed([]byte(`{"choices":[],"usage":{"prompt_tokens":2,"completion_tokens":1,"total_tokens":3}}`)))
	end, result := tr.Finish()
	collect(end)

	joined := strings.Join(frames, "")
	for _, want := range []string{
		"event: response.created",
		"event: response.reasoning_summary_text.delta",
		"event: response.output_text.delta",
		"event: response.completed",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("stream is missing %q", want)
		}
	}
	if strings.Contains(joined, "[DONE]") {
		t.Error("Responses streams end at response.completed, not [DONE]")
	}

	var response map[string]any
	if err := json.Unmarshal(result.Body, &response); err != nil {
		t.Fatal(err)
	}
	output, _ := response["output"].([]any)
	message := output[1].(map[string]any)
	parts, _ := message["content"].([]any)
	if parts[0].(map[string]any)["text"] != "hello" {
		t.Errorf("streamed text = %v, want hello", parts[0])
	}
	usage, _ := response["usage"].(map[string]any)
	if usage["total_tokens"] != float64(3) {
		t.Errorf("usage = %v, want the terminal chunk's usage", usage)
	}
}

func TestStreamAccumulatesToolCalls(t *testing.T) {
	p, _ := prepare(t, `{"model":"m","input":"hi","stream":true}`, nil)
	tr := NewStream(p)
	frames := tr.Start()
	frames = append(frames, tr.Feed([]byte(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","function":{"name":"f","arguments":"{\"a\":"}}]}}]}`))...)
	frames = append(frames, tr.Feed([]byte(`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"1}"}}]},"finish_reason":"tool_calls"}]}`))...)
	end, result := tr.Finish()
	frames = append(frames, end...)

	joined := string(join(frames))
	if !strings.Contains(joined, "response.function_call_arguments.delta") {
		t.Fatalf("stream has no argument deltas: %s", joined)
	}
	var response map[string]any
	if err := json.Unmarshal(result.Body, &response); err != nil {
		t.Fatal(err)
	}
	output := response["output"].([]any)
	call := output[0].(map[string]any)
	if call["arguments"] != `{"a":1}` || call["call_id"] != "call_1" {
		t.Errorf("function call = %v, want stitched arguments", call)
	}
	if result.Assistant["tool_calls"] == nil {
		t.Errorf("assistant message = %v, want tool calls for history", result.Assistant)
	}
}

func join(frames [][]byte) []byte {
	var out []byte
	for _, frame := range frames {
		out = append(out, frame...)
	}
	return out
}
