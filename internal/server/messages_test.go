package server

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/arkan/llm-pico/internal/config"
	"github.com/arkan/llm-pico/internal/providers"
	"github.com/arkan/llm-pico/internal/proxy"
)

// anthropicRequest builds a /anthropic/v1/messages request authenticated the
// way the Anthropic SDK does it.
func anthropicRequest(path string, body []byte) *http.Request {
	r := httptest.NewRequest("POST", path, strings.NewReader(string(body)))
	r.Header.Set("x-api-key", "sk-test")
	r.Header.Set("anthropic-version", "2023-06-01")
	return r
}

// audioUploadRequest builds the multipart body an OpenAI audio endpoint takes.
func audioUploadRequest(t *testing.T, path, model, audio string) *http.Request {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	if err := mw.WriteField("model", model); err != nil {
		t.Fatal(err)
	}
	part, err := mw.CreateFormFile("file", "sample.wav")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write([]byte(audio)); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", path, bytes.NewReader(buf.Bytes()))
	r.Header.Set("Authorization", "Bearer sk-test")
	r.Header.Set("Content-Type", mw.FormDataContentType())
	return r
}

func TestMessagesBufferedRoundTrip(t *testing.T) {
	srv, requests := newResponsesHarness(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"choices":[{"message":{
				"role":"assistant","content":"hello",
				"tool_calls":[{"id":"call_1","type":"function","function":{"name":"f","arguments":"{\"a\":1}"}}]
			},"finish_reason":"tool_calls"}],
			"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}
		}`)
	})

	w := httptest.NewRecorder()
	srv.ServeHTTP(w, anthropicRequest("/anthropic/v1/messages", []byte(`{
		"model":"m","max_tokens":64,"system":"be brief",
		"messages":[{"role":"user","content":"hi"}],
		"tools":[{"name":"f","input_schema":{"type":"object"}}]
	}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}

	var message map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &message); err != nil {
		t.Fatal(err)
	}
	if message["type"] != "message" || message["role"] != "assistant" || message["stop_reason"] != "tool_use" {
		t.Fatalf("message = %v", message)
	}
	content, _ := message["content"].([]any)
	if content[0].(map[string]any)["text"] != "hello" {
		t.Errorf("content = %v", content)
	}
	tool := content[1].(map[string]any)
	if tool["type"] != "tool_use" || tool["input"].(map[string]any)["a"] != float64(1) {
		t.Errorf("tool block = %v", tool)
	}
	usage := message["usage"].(map[string]any)
	if usage["input_tokens"] != float64(3) || usage["output_tokens"] != float64(2) {
		t.Errorf("usage = %v", usage)
	}

	// The upstream must see chat shape, including the hoisted system message
	// and the nested function tool.
	upstream := (*requests)[0]
	if upstream["stream"] != nil {
		t.Errorf("non-streaming request asked for a stream: %v", upstream)
	}
	messages, _ := upstream["messages"].([]any)
	if len(messages) != 2 || messages[0].(map[string]any)["role"] != "system" {
		t.Errorf("upstream messages = %v", messages)
	}
	tools, _ := upstream["tools"].([]any)
	if tools[0].(map[string]any)["type"] != "function" {
		t.Errorf("upstream tools = %v", tools)
	}
}

func TestMessagesStreaming(t *testing.T) {
	srv, _ := newResponsesHarness(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hel\"}}]}\n\n")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"lo\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":2,\"total_tokens\":3}}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	})

	w := httptest.NewRecorder()
	srv.ServeHTTP(w, anthropicRequest("/anthropic/v1/messages",
		[]byte(`{"model":"m","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"hi"}]}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	stream := w.Body.String()
	for _, want := range []string{
		"event: message_start",
		"event: content_block_start",
		"event: content_block_delta",
		`"text":"hel"`,
		"event: content_block_stop",
		"event: message_delta",
		`"output_tokens":2`,
		"event: message_stop",
	} {
		if !strings.Contains(stream, want) {
			t.Errorf("stream is missing %q:\n%s", want, stream)
		}
	}
	if strings.Contains(stream, "[DONE]") {
		t.Error("Messages streams end at message_stop, not [DONE]")
	}
}

func TestMessagesRejectsHostedTools(t *testing.T) {
	srv, _ := newResponsesHarness(t, func(w http.ResponseWriter, _ *http.Request) {})
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, anthropicRequest("/anthropic/v1/messages", []byte(`{
		"model":"m","max_tokens":16,
		"messages":[{"role":"user","content":"hi"}],
		"tools":[{"type":"web_search_20250305","name":"web_search"}]
	}`)))
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "hosted tool") {
		t.Fatalf("status = %d, body = %s, want a hosted-tool rejection", w.Code, w.Body.String())
	}
}

func TestAudioTranslationsRoundTrip(t *testing.T) {
	var gotPath, gotModel, gotBody string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Errorf("upstream parse: %v", err)
		}
		gotModel = r.FormValue("model")
		if file, _, err := r.FormFile("file"); err == nil {
			data, _ := io.ReadAll(file)
			_ = file.Close()
			gotBody = string(data)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"text":"hello"}`)
	}))
	t.Cleanup(upstream.Close)

	cfg := singleKindConfig(config.KindSTT, "whisper-1", "alpha", upstream.URL)
	svc := proxy.NewService(cfg, providers.NewRegistry(nil), slog.New(slog.DiscardHandler))
	srv := New(serverOptions(t, svc))

	r := audioUploadRequest(t, "/v1/audio/translations", "whisper-1", "RIFF-sample-audio")
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"text":"hello"`) {
		t.Errorf("body = %s, want the translation", w.Body.String())
	}
	if gotPath != "/audio/translations" {
		t.Errorf("upstream path = %q, want /audio/translations", gotPath)
	}
	if gotModel != "whisper-1" || gotBody != "RIFF-sample-audio" {
		t.Errorf("upstream model/file = %q/%q", gotModel, gotBody)
	}
}
