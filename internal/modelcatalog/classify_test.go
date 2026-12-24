package modelcatalog

import (
	"testing"

	"github.com/arkan/llm-pico/internal/config"
)

func TestClassifySuggestions(t *testing.T) {
	tests := []struct {
		name                            string
		kind                            config.Kind
		vision, audio, video, reasoning bool
	}{
		{"Qwen3-VL-8B", config.KindChat, true, false, false, false},
		{"qwen-vl-max", config.KindChat, true, false, false, false},
		{"Gemma-4-it", config.KindChat, false, true, false, false},
		{"GEMMA4", config.KindChat, false, true, false, false},
		{"text-embedding-3-large", config.KindEmbeddings, false, false, false, false},
		{"whisper-large-v3", config.KindSTT, false, false, false, false},
		{"openai-tts-1", config.KindTTS, false, false, false, false},
		{"DeepSeek-R1", config.KindChat, false, false, false, true},
	}
	for _, tt := range tests {
		got := Classify(tt.name)
		if got.Kind != tt.kind || got.Vision != tt.vision || got.AudioInput != tt.audio ||
			got.Video != tt.video || got.Reasoning != tt.reasoning {
			t.Errorf("Classify(%q) = %+v", tt.name, got)
		}
	}
}
