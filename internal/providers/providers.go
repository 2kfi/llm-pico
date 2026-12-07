// Package providers adapts upstream LLM services to the OpenAI wire format.
//
// Adapters are resolved at compile time from a registry keyed by provider slug.
// Adding a provider that speaks the OpenAI protocol needs no code change: its
// base URL and key go in provider.yaml and the OpenAI-compatible adapter
// serves it. Only a genuinely different wire protocol requires a new adapter
// and a rebuild.
package providers

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// Capability describes what a provider supports, so the proxy can reject an
// unsupported request before spending a round trip.
type Capability struct {
	Images     bool
	Audio      bool // accepts input_audio parts
	Video      bool // accepts video data URIs on image_url parts
	Embeddings bool
	STT        bool
	TTS        bool
	Tools      bool // tool calls round-trip in both directions
	Reasoning  bool // reasoning effort / thinking budgets are translated
	Cache      bool // prompt caching is available
}

// Request carries everything an adapter needs to make one upstream call.
type Request struct {
	// Body is the raw JSON request body, already carrying the caller's fields.
	Body []byte
	// Model is the provider-qualified model string, e.g. "openai/gpt-4".
	Model string
	// APIKey is the credential to present upstream.
	APIKey string
	// BaseURL overrides the adapter's default endpoint.
	BaseURL string
	// Stream requests a streamed response.
	Stream bool
	// MaxOutput is the per-model completion cap an adapter applies when the
	// caller sets none.
	MaxOutput int
	// NoCache disables an adapter's default prompt-cache injection.
	NoCache bool
	// AudioPath selects the STT sub-path, "audio/transcriptions" (the
	// default) or "audio/translations".
	AudioPath string
}

// Response is a non-streaming upstream reply.
type Response struct {
	StatusCode  int
	Header      http.Header
	Body        []byte
	ContentType string
}

// Chunk is one server-sent event payload from a streaming response, already
// normalised to OpenAI's chat.completion.chunk shape.
type Chunk struct {
	// Data is the JSON payload, without the "data: " prefix.
	Data []byte
	// Usage is set on the final chunk when the provider reports token counts.
	Usage *Usage
	// Done marks the terminating [DONE] sentinel.
	Done bool
}

// Stream is an in-flight streaming response.
type Stream interface {
	// Next returns the next chunk, or io.EOF when the provider is finished.
	Next() (*Chunk, error)
	// Close releases the underlying connection. It is safe to call after an
	// error or a client disconnect.
	Close() error
}

// Usage is a token accounting summary.
type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
	// CachedTokens is the part of PromptTokens the provider served from its
	// prompt cache (OpenAI cached_tokens, Anthropic cache_read_input_tokens,
	// Gemini cachedContentTokenCount). Those tokens bill at a fraction of the
	// input rate, so accounting charges them separately.
	CachedTokens int `json:"cached_tokens,omitempty"`
}

// Adapter is one upstream protocol implementation.
//
// Implementations must be safe for concurrent use and must not mutate the
// Request they are given.
type Adapter interface {
	// Name is the provider slug this adapter serves.
	Name() string

	// Capabilities reports what the adapter supports in general. Per-model
	// support is tracked separately in the models table.
	Capabilities() Capability

	// Complete performs a buffered chat completion or completion request.
	Complete(ctx context.Context, req Request) (*Response, error)

	// Stream performs a streaming completion. The returned Stream owns the
	// response body and must be closed by the caller.
	Stream(ctx context.Context, req Request) (Stream, error)

	// Embeddings performs an embedding request.
	Embeddings(ctx context.Context, req Request) (*Response, error)

	// Transcribe performs speech-to-text over raw audio bytes.
	Transcribe(ctx context.Context, req Request, audio AudioFile) (*Response, error)

	// Speak performs text-to-speech.
	Speak(ctx context.Context, req Request) (*Response, error)

	// Probe detects what a specific model supports. It is best-effort and
	// must never fail the caller; return the zero value on error.
	Probe(ctx context.Context, req Request) (ModelCapability, error)
}

// AudioFile is an uploaded audio payload for transcription.
type AudioFile struct {
	Filename    string
	ContentType string
	Data        []byte
}

// ModelCapability is the result of probing one model.
type ModelCapability struct {
	SupportsTools  bool `json:"supports_tools"`
	SupportsVision bool `json:"supports_vision"`
	SupportsJSON   bool `json:"supports_json"`
	SupportsStream bool `json:"supports_stream"`
	MaxContext     int  `json:"max_context,omitempty"`
	MaxOutput      int  `json:"max_output,omitempty"`
	// ProbedAt records when detection last ran, so a stale result is visible
	// rather than being indistinguishable from a fresh one.
	ProbedAt string `json:"probed_at,omitempty"`
}

// EndpointError reports a non-success upstream response.
type EndpointError struct {
	StatusCode int
	Body       []byte
	Provider   string
	// Header is the upstream response header, kept so the proxy can forward
	// rate-limit pacing information to the caller.
	Header http.Header
	// RetryAfter is the upstream's requested delay, parsed from Retry-After.
	RetryAfter time.Duration
}

// endpointError builds an EndpointError carrying the response metadata the
// dispatch loop needs to pace retries and attribute the failure.
func endpointError(resp *http.Response, body []byte, provider string) *EndpointError {
	return &EndpointError{
		StatusCode: resp.StatusCode,
		Body:       body,
		Provider:   provider,
		Header:     resp.Header.Clone(),
		RetryAfter: retryAfterFrom(resp.Header),
	}
}

// retryAfterFrom parses the forms providers use for pacing hints.
func retryAfterFrom(h http.Header) time.Duration {
	if h == nil {
		return 0
	}
	value := strings.TrimSpace(h.Get("Retry-After"))
	if value == "" {
		value = strings.TrimSpace(h.Get("retry-after-ms"))
		if value != "" {
			if ms, err := strconv.Atoi(value); err == nil && ms > 0 {
				return time.Duration(ms) * time.Millisecond
			}
			return 0
		}
		return 0
	}
	if seconds, err := strconv.Atoi(value); err == nil && seconds >= 0 {
		return time.Duration(seconds) * time.Second
	}
	if when, err := http.ParseTime(value); err == nil {
		if d := time.Until(when); d > 0 {
			return d
		}
	}
	return 0
}

func (e *EndpointError) Error() string {
	body := string(e.Body)
	if len(body) > 200 {
		body = body[:200]
	}
	return fmt.Sprintf("providers: %s returned %d: %s", e.Provider, e.StatusCode, body)
}

// Errors distinguishing the failure modes the retry loop distinguishes.
var (
	// ErrUnsupported means the adapter cannot serve this request type at all.
	ErrUnsupported = errors.New("providers: capability not supported by this adapter")
	// ErrInvalidRequest means the request body is not usable.
	ErrInvalidRequest = errors.New("providers: invalid request")
)

// Client is the shared HTTP client for all upstream calls; one connection
// pool serves every provider.
type Client struct {
	http *http.Client
}

// NewClient builds an upstream client with connection pooling tuned for
// long-lived streaming responses.
func NewClient() *Client {
	transport := &http.Transport{
		MaxIdleConns:        100,
		MaxIdleConnsPerHost: 10,
		IdleConnTimeout:     90 * secondDuration,
		// Streaming responses can legitimately hold a connection open for
		// minutes, so ResponseHeaderTimeout is the bound that matters.
		ResponseHeaderTimeout: 60 * secondDuration,
	}
	return &Client{http: &http.Client{Transport: transport}}
}

// Do executes an upstream request.
func (c *Client) Do(req *http.Request) (*http.Response, error) { return c.http.Do(req) }

// BuildRequest assembles an upstream request without sending it.
func (c *Client) BuildRequest(ctx context.Context, method, rawURL string, body io.Reader, headers map[string]string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, rawURL, body)
	if err != nil {
		return nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	return req, nil
}

// joinURL appends a path to a base URL, tolerating a missing or duplicated
// slash.
func joinURL(base, path string) string {
	return strings.TrimRight(base, "/") + "/" + strings.TrimLeft(path, "/")
}

// stripProviderPrefix removes a leading "provider/" from a model string.
func stripProviderPrefix(model string) string {
	if i := strings.Index(model, "/"); i >= 0 {
		return model[i+1:]
	}
	return model
}

// peekFields decodes only the fields the proxy needs from a request body,
// without imposing a schema on the rest of it.
func peekFields(body []byte) (map[string]json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidRequest, err)
	}
	return fields, nil
}

// StringField reads a string field, reporting whether it was present.
func StringField(fields map[string]json.RawMessage, name string) (string, bool) {
	raw, ok := fields[name]
	if !ok {
		return "", false
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", false
	}
	return s, true
}

// BoolField reads a boolean field, reporting whether it was present and was
// actually a boolean. Some clients send numbers or strings for these flags, so
// those forms are accepted too.
func BoolField(fields map[string]json.RawMessage, name string) (bool, bool) {
	raw, ok := fields[name]
	if !ok {
		return false, false
	}
	var b bool
	if err := json.Unmarshal(raw, &b); err == nil {
		return b, true
	}
	var n float64
	if err := json.Unmarshal(raw, &n); err == nil {
		return n != 0, true
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s == "true", true
	}
	return false, false
}

// rewriteModel replaces the "model" field in a JSON body, preserving every
// other field verbatim. The proxy must not re-encode the body, because doing
// so would silently drop provider-specific extensions it does not model.
func rewriteModel(body []byte, model string) ([]byte, error) {
	fields, err := peekFields(body)
	if err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(model)
	if err != nil {
		return nil, err
	}
	fields["model"] = encoded
	return json.Marshal(fields)
}

// HasMediaInput reports which media kinds a chat request carries. Images use
// the OpenAI image_url part; audio uses input_audio; video has no OpenAI part
// type, so clients send it as a base64 data URI on an image_url part. A video
// data URI is reported as video only, so an allow-list can state video support
// without also implying image support.
func HasMediaInput(body []byte) (image, audio, video bool) {
	fields, err := peekFields(body)
	if err != nil {
		return false, false, false
	}
	raw, ok := fields["messages"]
	if !ok {
		return false, false, false
	}
	var messages []json.RawMessage
	if err := json.Unmarshal(raw, &messages); err != nil {
		return false, false, false
	}
	for _, m := range messages {
		var msg struct {
			Content json.RawMessage `json:"content"`
		}
		if err := json.Unmarshal(m, &msg); err != nil {
			continue
		}
		// Multi-part content is the only shape that can carry media. image_url
		// is read as raw JSON because the chat API wraps it in an object while
		// the responses-style input_image part carries a bare URL string.
		var parts []struct {
			Type       string `json:"type"`
			InputAudio *struct {
				Data string `json:"data"`
			} `json:"input_audio"`
			ImageURL json.RawMessage `json:"image_url"`
		}
		if err := json.Unmarshal(msg.Content, &parts); err != nil {
			continue
		}
		for _, p := range parts {
			switch p.Type {
			case "image_url", "input_image":
				// A video data URI rides on this part type; it is video
				// input, not image input.
				if mt, _, ok := splitDataURI(mediaURL(p.ImageURL)); ok && strings.HasPrefix(strings.ToLower(mt), "video/") {
					video = true
					continue
				}
				image = true
			case "input_audio":
				// An empty payload is dropped by the adapters, so it must
				// not be gated as if media were present.
				if p.InputAudio != nil && p.InputAudio.Data != "" {
					audio = true
				}
			}
		}
	}
	return image, audio, video
}

// mediaURL extracts a URL from the two shapes an image_url field takes: the
// chat API's {"url": ...} object and the responses API's bare string.
func mediaURL(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	var obj struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal(raw, &obj); err == nil {
		return obj.URL
	}
	return ""
}

// sseStream reads an OpenAI-shaped server-sent event stream.
//
// It is shared by every adapter that already speaks SSE, so the Anthropic and
// Gemini translators only have to produce OpenAI-shaped chunks and can reuse
// this reader.
type sseStream struct {
	scanner *bufio.Scanner
	body    io.ReadCloser
	done    bool
}

// DefaultMaxSSELineBytes bounds one SSE line. Tool calls and long completion
// deltas routinely exceed bufio's 64 KiB default; a single oversized tool
// result used to kill the stream at 4 MiB.
const DefaultMaxSSELineBytes = 16 << 20

var maxSSELineBytes = func() *atomic.Int64 {
	v := &atomic.Int64{}
	v.Store(DefaultMaxSSELineBytes)
	return v
}()

// SetMaxSSELineBytes overrides the per-line cap for every stream created
// afterwards. It exists so an operator or an embedder can widen the bound for
// unusually large tool payloads.
func SetMaxSSELineBytes(n int) {
	if n > 0 {
		maxSSELineBytes.Store(int64(n))
	}
}

func newSSEStream(body io.ReadCloser) *sseStream {
	sc := bufio.NewScanner(body)
	// SSE frames can exceed bufio's default 64KiB cap when a tool call or a
	// long completion delta arrives.
	sc.Buffer(make([]byte, 0, 64*1024), int(maxSSELineBytes.Load()))
	return &sseStream{scanner: sc, body: body}
}

func (s *sseStream) Next() (*Chunk, error) {
	for {
		if s.done {
			return nil, io.EOF
		}
		line, err := s.readLine()
		if err != nil {
			if err == io.EOF {
				s.done = true
				return nil, io.EOF
			}
			return nil, err
		}
		payload, ok := parseSSELine(line)
		if !ok {
			continue
		}
		if string(payload) == "[DONE]" {
			s.done = true
			return &Chunk{Done: true}, nil
		}
		chunk := &Chunk{Data: payload}
		if u := extractUsage(payload); u != nil {
			chunk.Usage = u
		}
		return chunk, nil
	}
}

// readLine returns the next line, transparently joining the blank-line
// separator that terminates each SSE frame.
func (s *sseStream) readLine() ([]byte, error) {
	if !s.scanner.Scan() {
		if err := s.scanner.Err(); err != nil {
			return nil, err
		}
		return nil, io.EOF
	}
	return s.scanner.Bytes(), nil
}

func (s *sseStream) Close() error { return s.body.Close() }

// parseSSELine extracts the payload of a "data:" line.
func parseSSELine(line []byte) ([]byte, bool) {
	// Frame separators and keepalive comments carry no payload.
	trimmed := strings.TrimSpace(string(line))
	if trimmed == "" || strings.HasPrefix(trimmed, ":") {
		return nil, false
	}
	if !strings.HasPrefix(trimmed, "data:") {
		return nil, false
	}
	return []byte(strings.TrimSpace(strings.TrimPrefix(trimmed, "data:"))), true
}

// extractUsage pulls a usage object out of a chunk payload, if present.
func extractUsage(payload []byte) *Usage {
	if !containsSubstring(payload, "usage") {
		return nil
	}
	// OpenAI reports cache hits both at the top level of usage and inside
	// prompt_tokens_details, depending on the model family, so both are read.
	var envelope struct {
		Usage *struct {
			PromptTokens        int `json:"prompt_tokens"`
			CompletionTokens    int `json:"completion_tokens"`
			TotalTokens         int `json:"total_tokens"`
			CachedTokens        int `json:"cached_tokens"`
			PromptTokensDetails *struct {
				CachedTokens int `json:"cached_tokens"`
			} `json:"prompt_tokens_details"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(payload, &envelope); err != nil || envelope.Usage == nil {
		return nil
	}
	u := Usage{
		PromptTokens:     envelope.Usage.PromptTokens,
		CompletionTokens: envelope.Usage.CompletionTokens,
		TotalTokens:      envelope.Usage.TotalTokens,
		CachedTokens:     envelope.Usage.CachedTokens,
	}
	if envelope.Usage.PromptTokensDetails != nil && envelope.Usage.PromptTokensDetails.CachedTokens > u.CachedTokens {
		u.CachedTokens = envelope.Usage.PromptTokensDetails.CachedTokens
	}
	if u.TotalTokens == 0 {
		u.TotalTokens = u.PromptTokens + u.CompletionTokens
	}
	return &u
}

func containsSubstring(haystack []byte, needle string) bool {
	return len(haystack) > 0 && strings.Contains(string(haystack), needle)
}

// validateBaseURL rejects endpoints that are not http(s), so a malformed
// admin-entered base URL cannot redirect traffic to an unexpected scheme.
func validateBaseURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("providers: invalid base URL %q: %w", raw, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("providers: base URL %q must be http or https", raw)
	}
	if u.Host == "" {
		return fmt.Errorf("providers: base URL %q has no host", raw)
	}
	return nil
}

// readAllLimited reads a bounded amount from r. Upstream error pages can be
// large or unbounded; a proxy must not buffer them without limit.
func readAllLimited(r io.Reader) ([]byte, error) {
	const maxBody = 32 << 20 // 32 MiB
	return io.ReadAll(io.LimitReader(r, maxBody))
}

// decodeJSON unmarshals into v, wrapping the error with the provider context.
func decodeJSON(body []byte, v any) error {
	if err := json.Unmarshal(body, v); err != nil {
		return fmt.Errorf("providers: decode response: %w", err)
	}
	return nil
}
