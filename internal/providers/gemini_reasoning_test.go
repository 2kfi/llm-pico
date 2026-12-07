package providers

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

// Gemini thinking parts stay out of the answer but surface on reasoning_content,
// so clients can display them and the Responses translator can emit reasoning
// items.
func TestGeminiCompleteSurfacesThinking(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"candidates":[{"content":{"role":"model","parts":[
			{"thought":true,"text":"weighing options"},
			{"text":"the answer"}
		]},"finishReason":"STOP"}]}`)
	}))
	defer srv.Close()

	a := NewGeminiAdapter(srv.URL, nil, newTestClient())
	resp, err := a.Complete(context.Background(), Request{
		Body: []byte(`{"messages":[{"role":"user","content":"hi"}]}`), Model: "gemini/g", APIKey: "k",
	})
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	var out struct {
		Choices []struct {
			Message struct {
				Content          string `json:"content"`
				ReasoningContent string `json:"reasoning_content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(resp.Body, &out); err != nil {
		t.Fatal(err)
	}
	message := out.Choices[0].Message
	if message.Content != "the answer" {
		t.Errorf("content = %q, want only the answer", message.Content)
	}
	if message.ReasoningContent != "weighing options" {
		t.Errorf("reasoning_content = %q, want the thought text", message.ReasoningContent)
	}
}

func TestGeminiStreamSurfacesThinking(t *testing.T) {
	events := `data: {"candidates":[{"content":{"parts":[{"thought":true,"text":"weighing"}]}}]}` + "\n\n" +
		`data: {"candidates":[{"content":{"parts":[{"text":"answer"}]},"finishReason":"STOP"}]}` + "\n\n"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, events)
	}))
	defer srv.Close()

	a := NewGeminiAdapter(srv.URL, nil, newTestClient())
	stream, err := a.Stream(context.Background(), Request{
		Body: []byte(`{"messages":[{"role":"user","content":"hi"}]}`), Model: "gemini/g", APIKey: "k",
	})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	defer stream.Close()

	var reasoning, content string
	for {
		chunk, err := stream.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if len(chunk.Data) == 0 {
			continue
		}
		var out struct {
			Choices []struct {
				Delta struct {
					Content          string `json:"content"`
					ReasoningContent string `json:"reasoning_content"`
				} `json:"delta"`
			} `json:"choices"`
		}
		if err := json.Unmarshal(chunk.Data, &out); err != nil {
			t.Fatal(err)
		}
		for _, choice := range out.Choices {
			reasoning += choice.Delta.ReasoningContent
			content += choice.Delta.Content
		}
	}
	if reasoning != "weighing" {
		t.Errorf("reasoning_content = %q, want the thought delta", reasoning)
	}
	if content != "answer" {
		t.Errorf("content = %q, want only the answer", content)
	}
}
