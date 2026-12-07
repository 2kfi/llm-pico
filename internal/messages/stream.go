package messages

import (
	"encoding/json"
	"strings"
)

// StreamTranslator turns a chat-completions SSE stream into the typed event
// sequence the Messages API streams. It opens content blocks as deltas arrive
// and closes them before message_delta.
type StreamTranslator struct {
	p     *Prepared
	ID    string
	model string

	blocks   []*streamBlock
	text     *streamBlock
	thinking *streamBlock
	tools    map[int]*streamBlock

	usage  chatUsage
	finish string
}

type streamBlock struct {
	index int
	kind  string
	id    string
	name  string
	args  strings.Builder
}

// NewStream starts a translator for one streaming request.
func NewStream(p *Prepared) *StreamTranslator {
	return &StreamTranslator{
		p:     p,
		ID:    "msg_" + newID(),
		model: p.Model,
		tools: map[int]*streamBlock{},
	}
}

// Start emits message_start before any upstream chunk has arrived.
func (s *StreamTranslator) Start() [][]byte {
	return [][]byte{s.frame("message_start", map[string]any{
		"type": "message_start",
		"message": map[string]any{
			"id":            s.ID,
			"type":          "message",
			"role":          "assistant",
			"model":         s.model,
			"content":       []any{},
			"stop_reason":   nil,
			"stop_sequence": nil,
			"usage":         map[string]any{"input_tokens": 0, "output_tokens": 0},
		},
	})}
}

// Feed consumes one chat.completion.chunk payload and returns the events it
// produced. It is a no-op for chunks it cannot decode.
func (s *StreamTranslator) Feed(data []byte) [][]byte {
	var chunk struct {
		Choices []struct {
			Delta struct {
				Content          string `json:"content"`
				ReasoningContent string `json:"reasoning_content"`
				ToolCalls        []struct {
					Index    int    `json:"index"`
					ID       string `json:"id"`
					Function struct {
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
		if delta := choice.Delta.ReasoningContent; delta != "" {
			frames = append(frames, s.thinkingDelta(delta)...)
		}
		if delta := choice.Delta.Content; delta != "" {
			frames = append(frames, s.textDelta(delta)...)
		}
		for _, call := range choice.Delta.ToolCalls {
			frames = append(frames, s.toolDelta(call.Index, call.ID, call.Function.Name, call.Function.Arguments)...)
		}
		if choice.FinishReason != nil && *choice.FinishReason != "" {
			s.finish = *choice.FinishReason
		}
	}
	return frames
}

func (s *StreamTranslator) thinkingDelta(delta string) [][]byte {
	if s.thinking == nil {
		block, start := s.open("thinking")
		s.thinking = block
		return append([][]byte{start}, s.frame("content_block_delta", map[string]any{
			"type": "content_block_delta", "index": block.index,
			"delta": map[string]any{"type": "thinking_delta", "thinking": delta},
		}))
	}
	return [][]byte{s.frame("content_block_delta", map[string]any{
		"type": "content_block_delta", "index": s.thinking.index,
		"delta": map[string]any{"type": "thinking_delta", "thinking": delta},
	})}
}

func (s *StreamTranslator) textDelta(delta string) [][]byte {
	if s.text == nil {
		block, start := s.open("text")
		s.text = block
		return append([][]byte{start}, s.frame("content_block_delta", map[string]any{
			"type": "content_block_delta", "index": block.index,
			"delta": map[string]any{"type": "text_delta", "text": delta},
		}))
	}
	return [][]byte{s.frame("content_block_delta", map[string]any{
		"type": "content_block_delta", "index": s.text.index,
		"delta": map[string]any{"type": "text_delta", "text": delta},
	})}
}

func (s *StreamTranslator) toolDelta(index int, callID, name, arguments string) [][]byte {
	block := s.tools[index]
	var frames [][]byte
	if block == nil {
		block = &streamBlock{kind: "tool_use", id: callID, name: name}
		if block.id == "" {
			block.id = "toolu_" + newID()
		}
		var start []byte
		block, start = s.openTool(block)
		s.tools[index] = block
		frames = append(frames, start)
	}
	if arguments != "" {
		block.args.WriteString(arguments)
		frames = append(frames, s.frame("content_block_delta", map[string]any{
			"type": "content_block_delta", "index": block.index,
			"delta": map[string]any{"type": "input_json_delta", "partial_json": arguments},
		}))
	}
	return frames
}

// open opens a new content block at the next index and renders its
// content_block_start event.
func (s *StreamTranslator) open(kind string) (*streamBlock, []byte) {
	block := &streamBlock{index: len(s.blocks), kind: kind}
	s.blocks = append(s.blocks, block)
	content := map[string]any{"type": kind}
	switch kind {
	case "text":
		content["text"] = ""
	case "thinking":
		content["thinking"] = ""
	}
	return block, s.frame("content_block_start", map[string]any{
		"type": "content_block_start", "index": block.index, "content_block": content,
	})
}

func (s *StreamTranslator) openTool(block *streamBlock) (*streamBlock, []byte) {
	block.index = len(s.blocks)
	s.blocks = append(s.blocks, block)
	return block, s.frame("content_block_start", map[string]any{
		"type": "content_block_start", "index": block.index,
		"content_block": map[string]any{
			"type": "tool_use", "id": block.id, "name": block.name, "input": map[string]any{},
		},
	})
}

// Finish closes every open block and emits message_delta and message_stop.
func (s *StreamTranslator) Finish() [][]byte {
	var frames [][]byte
	if len(s.blocks) == 0 {
		// An empty reply still needs one block for a usable message object.
		_, start := s.open("text")
		frames = append(frames, start)
	}
	for _, block := range s.blocks {
		if block.kind == "thinking" {
			// The Messages protocol expects a signature delta before the
			// block closes; the proxy discards thinking blocks on replay, so
			// an empty signature is safe here.
			frames = append(frames, s.frame("content_block_delta", map[string]any{
				"type": "content_block_delta", "index": block.index,
				"delta": map[string]any{"type": "signature_delta", "signature": ""},
			}))
		}
		frames = append(frames, s.frame("content_block_stop", map[string]any{
			"type": "content_block_stop", "index": block.index,
		}))
	}

	frames = append(frames,
		s.frame("message_delta", map[string]any{
			"type": "message_delta",
			"delta": map[string]any{
				"stop_reason":   stopReason(s.finish, len(s.tools) > 0),
				"stop_sequence": nil,
			},
			"usage": map[string]any{"output_tokens": s.usage.CompletionTokens},
		}),
		s.frame("message_stop", map[string]any{"type": "message_stop"}),
	)
	return frames
}

// frame renders one SSE event, carrying the type in the event line and the
// JSON payload as Anthropic clients expect.
func (s *StreamTranslator) frame(event string, payload map[string]any) []byte {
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
