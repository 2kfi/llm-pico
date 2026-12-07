package server

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/arkan/llm-pico/internal/providers"
	"github.com/arkan/llm-pico/internal/proxy"
)

// newResponsesHarness wires a Server whose upstream records every chat request
// and answers with bufered (or streamed) chat completions.
func newResponsesHarness(t *testing.T, handler http.HandlerFunc) (*Server, *[]map[string]any) {
	t.Helper()
	var mu sync.Mutex
	var requests []map[string]any
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		requests = append(requests, body)
		mu.Unlock()
		handler(w, r)
	}))
	t.Cleanup(upstream.Close)
	svc := proxy.NewService(testConfig(upstream, false), providers.NewRegistry(nil), slog.New(slog.DiscardHandler))
	return New(serverOptions(t, svc)), &requests
}

func TestResponsesBufferedRoundTrip(t *testing.T) {
	srv, requests := newResponsesHarness(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"chatcmpl-1","object":"chat.completion",
			"choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}],
			"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`)
	})

	w := httptest.NewRecorder()
	srv.ServeHTTP(w, requestTo("POST", "/v1/responses", []byte(`{"model":"m","input":"hi"}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}

	var response map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response["object"] != "response" || response["status"] != "completed" {
		t.Fatalf("response = %v", response)
	}
	output, _ := response["output"].([]any)
	parts, _ := output[0].(map[string]any)["content"].([]any)
	if parts[0].(map[string]any)["text"] != "hello" {
		t.Errorf("output = %v, want hello", output)
	}
	usage, _ := response["usage"].(map[string]any)
	if usage["input_tokens"] != float64(3) || usage["total_tokens"] != float64(5) {
		t.Errorf("usage = %v", usage)
	}

	// The routed request must be chat-shaped: upstream sees messages, not input.
	first := (*requests)[0]
	if _, ok := first["messages"]; !ok {
		t.Fatalf("upstream request = %v, want chat messages", first)
	}

	// A stored response is retrievable and then deletable.
	id, _ := response["id"].(string)
	get := httptest.NewRecorder()
	srv.ServeHTTP(get, requestTo("GET", "/v1/responses/"+id, nil))
	if get.Code != http.StatusOK || !strings.Contains(get.Body.String(), `"hello"`) {
		t.Fatalf("retrieve = %d %s", get.Code, get.Body.String())
	}

	del := httptest.NewRecorder()
	srv.ServeHTTP(del, requestTo("DELETE", "/v1/responses/"+id, nil))
	if del.Code != http.StatusOK || !strings.Contains(del.Body.String(), `"response.deleted"`) {
		t.Fatalf("delete = %d %s", del.Code, del.Body.String())
	}
	gone := httptest.NewRecorder()
	srv.ServeHTTP(gone, requestTo("GET", "/v1/responses/"+id, nil))
	if gone.Code != http.StatusNotFound {
		t.Fatalf("retrieve after delete = %d, want 404", gone.Code)
	}
}

func TestResponsesPreviousResponseIDReplaysHistory(t *testing.T) {
	srv, requests := newResponsesHarness(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"answer"},"finish_reason":"stop"}]}`)
	})

	first := httptest.NewRecorder()
	srv.ServeHTTP(first, requestTo("POST", "/v1/responses", []byte(`{"model":"m","input":"first"}`)))
	var response map[string]any
	_ = json.Unmarshal(first.Body.Bytes(), &response)
	id, _ := response["id"].(string)

	second := httptest.NewRecorder()
	body := fmt.Sprintf(`{"model":"m","input":"second","previous_response_id":%q}`, id)
	srv.ServeHTTP(second, requestTo("POST", "/v1/responses", []byte(body)))
	if second.Code != http.StatusOK {
		t.Fatalf("follow-up status = %d, body = %s", second.Code, second.Body.String())
	}

	replayed, _ := (*requests)[1]["messages"].([]any)
	if len(replayed) != 3 {
		t.Fatalf("replayed messages = %v, want user, assistant, user", replayed)
	}
	if replayed[1].(map[string]any)["content"] != "answer" {
		t.Errorf("replayed history = %v, want the first answer", replayed)
	}
}

func TestResponsesUnknownPreviousResponseID(t *testing.T) {
	srv, _ := newResponsesHarness(t, func(w http.ResponseWriter, _ *http.Request) {})
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, requestTo("POST", "/v1/responses", []byte(`{"model":"m","input":"hi","previous_response_id":"resp_missing"}`)))
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "not found") {
		t.Fatalf("status = %d, body = %s, want a 400 naming the missing response", w.Code, w.Body.String())
	}
}

func TestResponsesStreaming(t *testing.T) {
	srv, _ := newResponsesHarness(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hel\"}}]}\n\n")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"lo\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":2,\"total_tokens\":3}}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	})

	w := httptest.NewRecorder()
	srv.ServeHTTP(w, requestTo("POST", "/v1/responses", []byte(`{"model":"m","input":"hi","stream":true}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	stream := w.Body.String()
	for _, want := range []string{
		"event: response.created",
		"event: response.output_text.delta",
		"event: response.completed",
	} {
		if !strings.Contains(stream, want) {
			t.Errorf("stream is missing %q:\n%s", want, stream)
		}
	}
	if !strings.Contains(stream, `"text":"hello"`) {
		t.Errorf("stream completed response does not carry the full text:\n%s", stream)
	}
}

func TestResponsesInputItems(t *testing.T) {
	srv, _ := newResponsesHarness(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
	})

	first := httptest.NewRecorder()
	body := `{"model":"m","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]},{"type":"message","role":"user","content":[{"type":"input_text","text":"again"}]}]}`
	srv.ServeHTTP(first, requestTo("POST", "/v1/responses", []byte(body)))
	if first.Code != http.StatusOK {
		t.Fatalf("create = %d %s", first.Code, first.Body.String())
	}
	var response map[string]any
	_ = json.Unmarshal(first.Body.Bytes(), &response)
	id, _ := response["id"].(string)

	list := httptest.NewRecorder()
	srv.ServeHTTP(list, requestTo("GET", "/v1/responses/"+id+"/input_items", nil))
	if list.Code != http.StatusOK {
		t.Fatalf("input_items = %d %s", list.Code, list.Body.String())
	}
	var page struct {
		Object  string           `json:"object"`
		Data    []map[string]any `json:"data"`
		FirstID string           `json:"first_id"`
		HasMore bool             `json:"has_more"`
	}
	if err := json.Unmarshal(list.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if page.Object != "list" || len(page.Data) != 2 || page.HasMore {
		t.Fatalf("page = %+v, want both input items on one page", page)
	}
	if page.FirstID == "" || page.Data[0]["id"] == "" {
		t.Errorf("items should carry ids: %+v", page)
	}
	parts, _ := page.Data[1]["content"].([]any)
	if parts[0].(map[string]any)["text"] != "again" {
		t.Errorf("second item = %v", page.Data[1])
	}

	limited := httptest.NewRecorder()
	srv.ServeHTTP(limited, requestTo("GET", "/v1/responses/"+id+"/input_items?order=desc&limit=1", nil))
	var firstPage struct {
		Data    []map[string]any `json:"data"`
		HasMore bool             `json:"has_more"`
	}
	_ = json.Unmarshal(limited.Body.Bytes(), &firstPage)
	if len(firstPage.Data) != 1 || !firstPage.HasMore {
		t.Errorf("limited page = %+v, want one item and has_more", firstPage)
	}
	if parts, _ := firstPage.Data[0]["content"].([]any); parts[0].(map[string]any)["text"] != "again" {
		t.Errorf("desc order = %v, want the newest item first", firstPage.Data[0])
	}
}

func TestResponsesInputTokens(t *testing.T) {
	srv, _ := newResponsesHarness(t, func(w http.ResponseWriter, _ *http.Request) {})

	w := httptest.NewRecorder()
	srv.ServeHTTP(w, requestTo("POST", "/v1/responses/input_tokens", []byte(`{"model":"m","input":"hello there"}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	var out struct {
		Object      string `json:"object"`
		InputTokens int64  `json:"input_tokens"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Object != "response.input_tokens" || out.InputTokens <= 0 {
		t.Errorf("output = %+v, want a positive token estimate", out)
	}
}

func TestResponsesInputTokensRejectsUnknownPrevious(t *testing.T) {
	srv, _ := newResponsesHarness(t, func(w http.ResponseWriter, _ *http.Request) {})
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, requestTo("POST", "/v1/responses/input_tokens",
		[]byte(`{"model":"m","input":"hi","previous_response_id":"resp_missing"}`)))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, body = %s, want 400", w.Code, w.Body.String())
	}
}
