package responses

import (
	"encoding/json"
	"strings"
	"time"
)

// StreamTranslator turns a chat-completions SSE stream into Responses API
// events. It accumulates the reply so the terminal response.completed event
// carries the same object a buffered request would have returned.
type StreamTranslator struct {
	p       *Prepared
	ID      string
	Created int64
	seq     int

	items     []*streamItem
	nextIndex int
	msg       *streamItem
	reason    *streamItem
	tools     map[int]*streamItem

	text      strings.Builder
	refusal   strings.Builder
	reasoning strings.Builder

	usage  chatUsage
	finish string
}

type streamItem struct {
	index     int
	kind      string
	id        string
	callID    string
	signature string
	name      string
	args      strings.Builder
}

// NewStream starts a translator for one streaming request.
func NewStream(p *Prepared) *StreamTranslator {
	return &StreamTranslator{
		p:       p,
		ID:      "resp_" + newID(),
		Created: time.Now().Unix(),
		tools:   map[int]*streamItem{},
	}
}

// Start emits the opening events, before any upstream chunk has arrived.
func (s *StreamTranslator) Start() [][]byte {
	response := buildResponse(s.p, s.ID, s.Created, "in_progress", outputState{}, chatUsage{}, "")
	return [][]byte{
		s.frame("response.created", map[string]any{"response": response}),
		s.frame("response.in_progress", map[string]any{"response": response}),
	}
}

// Feed consumes one chat.completion.chunk payload and returns the events it
// produced. It is a no-op for chunks it cannot decode.
func (s *StreamTranslator) Feed(data []byte) [][]byte {
	var chunk struct {
		Choices []struct {
			Delta struct {
				Content          string `json:"content"`
				Refusal          string `json:"refusal"`
				ReasoningContent string `json:"reasoning_content"`
				ToolCalls        []struct {
					Index            int    `json:"index"`
					ID               string `json:"id"`
					ThoughtSignature string `json:"thought_signature"`
					Function         struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"delta"`
			FinishReason *string `json:"finish_reason"`
		} `json:"choices"`
		Usage *chatUsage `json:"usage"`
	}
	if err := json.Unmarshal(data, &chunk); err != nil {
		return nil
	}
	if chunk.Usage != nil {
		s.usage = *chunk.Usage
	}

	var frames [][]byte
	for _, choice := range chunk.Choices {
		delta := choice.Delta
		if delta.ReasoningContent != "" {
			frames = append(frames, s.reasoningDelta(delta.ReasoningContent)...)
		}
		if delta.Content != "" {
			frames = append(frames, s.textDelta(delta.Content)...)
		}
		if delta.Refusal != "" {
			frames = append(frames, s.refusalDelta(delta.Refusal)...)
		}
		for _, call := range delta.ToolCalls {
			frames = append(frames, s.toolDelta(call.Index, call.ID, call.ThoughtSignature, call.Function.Name, call.Function.Arguments)...)
		}
		if choice.FinishReason != nil && *choice.FinishReason != "" {
			s.finish = *choice.FinishReason
		}
	}
	return frames
}

func (s *StreamTranslator) reasoningDelta(delta string) [][]byte {
	var frames [][]byte
	if s.reason == nil {
		item := &streamItem{index: s.nextIndex, kind: "reasoning", id: "rs_" + newID()}
		s.nextIndex++
		s.items = append(s.items, item)
		s.reason = item
		frames = append(frames,
			s.frame("response.output_item.added", map[string]any{
				"output_index": item.index,
				"item":         map[string]any{"id": item.id, "type": "reasoning", "summary": []any{}},
			}),
			s.frame("response.reasoning_summary_part.added", map[string]any{
				"item_id": item.id, "output_index": item.index, "summary_index": 0,
				"part": map[string]any{"type": "summary_text", "text": ""},
			}),
		)
	}
	s.reasoning.WriteString(delta)
	frames = append(frames, s.frame("response.reasoning_summary_text.delta", map[string]any{
		"item_id": s.reason.id, "output_index": s.reason.index, "summary_index": 0, "delta": delta,
	}))
	return frames
}

func (s *StreamTranslator) textDelta(delta string) [][]byte {
	frames := s.ensureMessage()
	s.text.WriteString(delta)
	frames = append(frames, s.frame("response.output_text.delta", map[string]any{
		"item_id": s.msg.id, "output_index": s.msg.index, "content_index": 0,
		"delta": delta, "logprobs": []any{},
	}))
	return frames
}

func (s *StreamTranslator) refusalDelta(delta string) [][]byte {
	frames := s.ensureMessage()
	s.refusal.WriteString(delta)
	frames = append(frames, s.frame("response.refusal.delta", map[string]any{
		"item_id": s.msg.id, "output_index": s.msg.index, "content_index": 0, "delta": delta,
	}))
	return frames
}

func (s *StreamTranslator) ensureMessage() [][]byte {
	if s.msg != nil {
		return nil
	}
	item := &streamItem{index: s.nextIndex, kind: "message", id: "msg_" + newID()}
	s.nextIndex++
	s.items = append(s.items, item)
	s.msg = item
	part := map[string]any{"type": "output_text", "text": "", "annotations": []any{}}
	return [][]byte{
		s.frame("response.output_item.added", map[string]any{
			"output_index": item.index,
			"item": map[string]any{
				"id": item.id, "type": "message", "status": "in_progress",
				"role": "assistant", "content": []any{},
			},
		}),
		s.frame("response.content_part.added", map[string]any{
			"item_id": item.id, "output_index": item.index, "content_index": 0, "part": part,
		}),
	}
}

func (s *StreamTranslator) toolDelta(index int, callID, signature, name, arguments string) [][]byte {
	item := s.tools[index]
	var frames [][]byte
	if item == nil {
		if callID == "" {
			callID = "call_" + newID()
		}
		item = &streamItem{index: s.nextIndex, kind: "function_call", id: "fc_" + newID(), callID: callID, signature: signature, name: name}
		s.nextIndex++
		s.items = append(s.items, item)
		s.tools[index] = item
		frames = append(frames, s.frame("response.output_item.added", map[string]any{
			"output_index": item.index,
			"item": map[string]any{
				"id": item.id, "type": "function_call", "status": "in_progress",
				"call_id": callID, "name": name, "arguments": "",
			},
		}))
	}
	if name != "" && item.name == "" {
		item.name = name
	}
	if arguments != "" {
		item.args.WriteString(arguments)
		frames = append(frames, s.frame("response.function_call_arguments.delta", map[string]any{
			"item_id": item.id, "output_index": item.index, "delta": arguments,
		}))
	}
	return frames
}

// Finish closes every open item and emits response.completed. The returned
// Result carries the final object for retrieval and the assistant message for
// the stored conversation.
func (s *StreamTranslator) Finish() ([][]byte, *Result) {
	// A reply with neither text nor tool calls still owes the caller one item.
	if len(s.items) == 0 {
		_ = s.ensureMessage()
	}

	var frames [][]byte
	state := outputState{Reasoning: s.reasoning.String(), Text: s.text.String(), Refusal: s.refusal.String()}
	for _, item := range s.items {
		switch item.kind {
		case "reasoning":
			text := s.reasoning.String()
			frames = append(frames,
				s.frame("response.reasoning_summary_text.done", map[string]any{
					"item_id": item.id, "output_index": item.index, "summary_index": 0, "text": text,
				}),
				s.frame("response.reasoning_summary_part.done", map[string]any{
					"item_id": item.id, "output_index": item.index, "summary_index": 0,
					"part": map[string]any{"type": "summary_text", "text": text},
				}),
				s.frame("response.output_item.done", map[string]any{
					"output_index": item.index, "item": reasoningItem(item.id, text),
				}),
			)
		case "message":
			final := messageItem(item.id, state.Text, state.Refusal, state.Annotations)
			if state.Text != "" {
				frames = append(frames, s.frame("response.output_text.done", map[string]any{
					"item_id": item.id, "output_index": item.index, "content_index": 0,
					"text": state.Text, "logprobs": []any{},
				}))
			}
			if state.Refusal != "" {
				frames = append(frames, s.frame("response.refusal.done", map[string]any{
					"item_id": item.id, "output_index": item.index, "content_index": 0, "refusal": state.Refusal,
				}))
			}
			parts, _ := final["content"].([]any)
			frames = append(frames,
				s.frame("response.content_part.done", map[string]any{
					"item_id": item.id, "output_index": item.index, "content_index": 0, "part": parts[0],
				}),
				s.frame("response.output_item.done", map[string]any{
					"output_index": item.index, "item": final,
				}),
			)
		case "function_call":
			call := toolCall{ID: item.callID, Name: item.name, Arguments: item.args.String(), Signature: item.signature}
			state.Tools = append(state.Tools, call)
			frames = append(frames,
				s.frame("response.function_call_arguments.done", map[string]any{
					"item_id": item.id, "output_index": item.index, "arguments": call.Arguments,
				}),
				s.frame("response.output_item.done", map[string]any{
					"output_index": item.index, "item": functionItem(item.id, call),
				}),
			)
		}
	}

	response := buildResponse(s.p, s.ID, s.Created, "completed", state, s.usage, s.finish)
	frames = append(frames, s.frame("response.completed", map[string]any{"response": response}))
	body, _ := json.Marshal(response)
	return frames, &Result{Body: body, ID: s.ID, Assistant: assistantMessage(state)}
}

// frame renders one SSE event, carrying the type both in the event line and in
// the JSON payload as OpenAI clients expect.
func (s *StreamTranslator) frame(event string, payload map[string]any) []byte {
	s.seq++
	payload["type"] = event
	payload["sequence_number"] = s.seq
	data, _ := json.Marshal(payload)
	out := make([]byte, 0, len(event)+len(data)+16)
	out = append(out, "event: "...)
	out = append(out, event...)
	out = append(out, '\n')
	out = append(out, "data: "...)
	out = append(out, data...)
	out = append(out, '\n', '\n')
	return out
}
