package modelcatalog

import (
	"strings"
	"unicode"

	"github.com/arkan/llm-pico/internal/config"
)

// Classification contains editable local suggestions derived from a model ID.
// A model name cannot prove that a feature is actually supported.
type Classification struct {
	Kind       config.Kind
	Vision     bool
	AudioInput bool
	Video      bool
	Reasoning  bool
	Thinking   bool
}

func (c Classification) Summary() string {
	parts := []string{string(c.Kind)}
	if c.Vision {
		parts = append(parts, "vision")
	}
	if c.AudioInput {
		parts = append(parts, "audio-in")
	}
	if c.Video {
		parts = append(parts, "video")
	}
	if c.Reasoning {
		parts = append(parts, "reasoning")
	}
	return strings.Join(parts, ",")
}

// Classify recognizes common family and modality hints. Matching is
// case-insensitive and punctuation-insensitive (Gemma-4, gemma4, GEMMA4).
func Classify(modelID string) Classification {
	n := normalize(modelID)
	c := Classification{Kind: config.KindChat}
	if hasAny(n, "embedding", "embed", "textembedding", "bge", "e5", "gte") {
		c.Kind = config.KindEmbeddings
		return c
	}
	if hasAny(n, "texttospeech", "tts", "speechgeneration", "audiogeneration") {
		c.Kind = config.KindTTS
		return c
	}
	if hasAny(n, "speechrecognition", "stt", "asr", "whisper") {
		c.Kind = config.KindSTT
		return c
	}
	c.Vision = hasAny(n, "vision", "llava", "pixtral", "moondream", "internvl",
		"qwen2vl", "qwen3vl", "qwen2.5vl", "minicpmv", "paligemma", "molmo") || hasVLMarker(modelID)
	c.AudioInput = hasAny(n, "audio", "omni", "asr", "whisper", "gemma4",
		"speech", "ultravox", "graniteaudio")
	c.Video = hasAny(n, "video", "videollama", "longvideobench")
	c.Reasoning = hasAny(n, "reasoning", "deepseekr1", "qwq", "o1", "o3", "o4", "r1")
	c.Thinking = hasAny(n, "thinking", "reasoning", "deepseekr1", "qwq", "o1", "o3", "o4", "r1")
	return c
}

func hasVLMarker(modelID string) bool {
	for _, token := range strings.FieldsFunc(strings.ToLower(modelID), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}) {
		if token == "vl" {
			return true
		}
	}
	// Some model families join the marker directly to the family name.
	return strings.HasSuffix(normalize(modelID), "vl")
}

func normalize(value string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(value) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func hasAny(value string, terms ...string) bool {
	for _, term := range terms {
		t := normalize(term)
		if t != "" && strings.Contains(value, t) {
			return true
		}
	}
	return false
}
