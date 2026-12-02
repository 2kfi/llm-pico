package server

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/arkan/llm-pico/internal/config"
	"github.com/arkan/llm-pico/internal/providers"
	"github.com/arkan/llm-pico/internal/proxy"
	"github.com/arkan/llm-pico/internal/ratelimit"
)

// testConfig builds a single-model configuration pointing at an
// OpenAI-shaped test upstream, with the given proxy and HMAC settings.
func testConfig(upstream *httptest.Server, hmacEnabled bool) *config.Config {
	return &config.Config{
		ProxyKeys: []string{"sk-test"},
		GeneralSettings: config.GeneralSettings{
			HMACEnabled: hmacEnabled,
			HMACSecret:  "s3cret",
		},
		ModelList: []config.ModelEntry{{
			ModelName: "m",
			Kind:      config.KindChat,
			Provider:  "alpha",
			ModelParams: config.ModelParams{
				Model: "alpha/m", APIKey: "key-alpha", APIBase: upstream.URL,
			},
		}},
	}
}

// newTestServer wires a Server against an OpenAI-shaped test upstream.
func newTestServer(t *testing.T, hmacEnabled bool) *Server {
	t.Helper()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}],"usage":{"total_tokens":5}}`))
	}))
	t.Cleanup(upstream.Close)

	svc := proxy.NewService(testConfig(upstream, hmacEnabled), providers.NewRegistry(nil), slog.New(slog.DiscardHandler))
	return New(serverOptions(t, svc))
}

func serverOptions(t *testing.T, svc *proxy.Service) Options {
	return Options{
		Proxy:        svc,
		Logger:       slog.New(slog.DiscardHandler),
		MaxBodyBytes: 4096,
	}
}

func signedRequest(body []byte) *http.Request {
	mac := hmac.New(sha256.New, []byte("s3cret"))
	mac.Write(body)
	r := httptest.NewRequest("POST", "/v1/chat/completions", bytes.NewReader(body))
	r.Header.Set("Authorization", "Bearer sk-test")
	r.Header.Set("X-Signature", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	return r
}

func plainRequest(body []byte) *http.Request {
	return requestTo("POST", "/v1/chat/completions", body)
}

func requestTo(method, path string, body []byte) *http.Request {
	r := httptest.NewRequest(method, path, bytes.NewReader(body))
	r.Header.Set("Authorization", "Bearer sk-test")
	return r
}

// A body over the JSON route limit must be rejected before dispatch with 413,
// so an agent reads it as "retry with less context" rather than a schema error.
func TestRequestedMaxTokens(t *testing.T) {
	cases := []struct {
		name string
		body string
		want int
	}{
		{"max_tokens only", `{"max_tokens":64}`, 64},
		{"max_completion_tokens only", `{"max_completion_tokens":32}`, 32},
		{"both, newer wins", `{"max_tokens":64,"max_completion_tokens":32}`, 32},
		{"neither", `{}`, 0},
	}
	for _, tc := range cases {
		fields, ok := decodeMap([]byte(tc.body))
		if !ok {
			t.Fatalf("%s: body did not decode", tc.name)
		}
		if got := requestedMaxTokens(fields); got != tc.want {
			t.Errorf("%s: requestedMaxTokens = %d, want %d", tc.name, got, tc.want)
		}
	}
}

func TestOversizedBodyRejected(t *testing.T) {
	w := httptest.NewRecorder()
	newTestServer(t, false).ServeHTTP(w, plainRequest(bytes.Repeat([]byte("x"), 8<<20)))
	if w.Code != http.StatusRequestEntityTooLarge || !bytes.Contains(w.Body.Bytes(), []byte("request body too large")) {
		t.Fatalf("status = %d, body = %s, want a 413 size rejection", w.Code, w.Body.String())
	}
}

// An oversized body signed for the HMAC path hits the same bound: auth sees
// the already-bounded bytes, so it cannot drain an unbounded stream first.
func TestOversizedBodyRejectedWithHMAC(t *testing.T) {
	w := httptest.NewRecorder()
	newTestServer(t, true).ServeHTTP(w, signedRequest(bytes.Repeat([]byte("x"), 8<<20)))
	if w.Code != http.StatusRequestEntityTooLarge || !bytes.Contains(w.Body.Bytes(), []byte("request body too large")) {
		t.Fatalf("status = %d, body = %s, want a 413 size rejection", w.Code, w.Body.String())
	}
}

// An unauthenticated caller must be rejected without the body being read:
// an oversized body with an invalid key gets 401, not the size rejection,
// so auth cannot be made to buffer untrusted input.
func TestUnauthenticatedBodyNotBuffered(t *testing.T) {
	r := requestTo("POST", "/v1/chat/completions", bytes.Repeat([]byte("x"), 8<<20))
	r.Header.Set("Authorization", "Bearer sk-wrong")
	w := httptest.NewRecorder()
	newTestServer(t, false).ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, body = %s, want 401 before any body read", w.Code, w.Body.String())
	}
}

// A valid HMAC signature over a body exactly at the limit is accepted: the
// reader must allow len == limit and fail only when it is exceeded.
func TestHMACBodyAtLimitAccepted(t *testing.T) {
	// The JSON body is exactly at the 4 KiB limit and carries the model
	// field near its start so the upstream dispatch succeeds; a 200 proves
	// the body survived both the bound and the signature check.
	body := make([]byte, 0, 4096)
	body = append(body, `{"model":"m","pad":"x`...)
	for len(body) < 4096-3 {
		body = append(body, 'x')
	}
	body = append(body, []byte(`"}`)...)
	body = append(body, '\n')
	if len(body) != 4096 {
		t.Fatalf("test body length = %d, want 4096", len(body))
	}

	w := httptest.NewRecorder()
	newTestServer(t, true).ServeHTTP(w, signedRequest(body))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s, want 200", w.Code, w.Body.String())
	}
}

// A slot without dims must not prevent a later slot's dims from being
// enforced: a request for the wrong size is refused.
// The proxy rewrites adapter bodies, so upstream framing headers must not
// describe the bytes sent to the caller.
func TestCopyResponseHeadersDropsFraming(t *testing.T) {
	src := http.Header{
		"Content-Length":        {"245"},
		"Transfer-Encoding":     {"chunked"},
		"Connection":            {"keep-alive"},
		"Content-Type":          {"application/json"},
		"X-RateLimit-Remaining": {"7"},
	}
	dst := http.Header{}
	copyResponseHeaders(dst, src)
	for _, key := range []string{"Content-Length", "Transfer-Encoding", "Connection"} {
		if got := dst.Get(key); got != "" {
			t.Errorf("%s = %q, want it dropped", key, got)
		}
	}
	if dst.Get("Content-Type") != "application/json" || dst.Get("X-RateLimit-Remaining") != "7" {
		t.Errorf("end-to-end headers lost: %v", dst)
	}
}

// /v1/models advertises the capabilities the media gate and reasoning controls
// honour, unioned across a model's slots.
func TestModelListingExposesCapabilities(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}]}`))
	}))
	defer upstream.Close()

	cfg := testConfig(upstream, false)
	cfg.ModelList[0].Audio = true
	cfg.ModelList[0].Thinking = true
	// A second slot contributes image support, so the union advertises it.
	cfg.ModelList = append(cfg.ModelList, config.ModelEntry{
		ModelName:   "m",
		Kind:        config.KindChat,
		Provider:    "beta",
		ModelParams: config.ModelParams{Model: "beta/m", APIKey: "key-beta", APIBase: upstream.URL},
		Images:      true,
	})

	svc := proxy.NewService(cfg, providers.NewRegistry(nil), slog.New(slog.DiscardHandler))
	srv := New(serverOptions(t, svc))

	list := httptest.NewRecorder()
	srv.ServeHTTP(list, requestTo("GET", "/v1/models", nil))
	if list.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", list.Code, list.Body.String())
	}
	var listing struct {
		Data []struct {
			ID               string `json:"id"`
			SupportsImages   bool   `json:"supports_images"`
			SupportsAudio    bool   `json:"supports_audio"`
			SupportsVideo    bool   `json:"supports_video"`
			SupportsThinking bool   `json:"supports_thinking"`
		} `json:"data"`
	}
	if err := json.Unmarshal(list.Body.Bytes(), &listing); err != nil {
		t.Fatal(err)
	}
	if len(listing.Data) != 1 || listing.Data[0].ID != "m" {
		t.Fatalf("listing = %+v, want one model named m", listing.Data)
	}
	got := listing.Data[0]
	if !got.SupportsImages || !got.SupportsAudio || got.SupportsVideo || !got.SupportsThinking {
		t.Errorf("capabilities = images:%v audio:%v video:%v thinking:%v, want true/true/false/true",
			got.SupportsImages, got.SupportsAudio, got.SupportsVideo, got.SupportsThinking)
	}

	single := httptest.NewRecorder()
	srv.ServeHTTP(single, requestTo("GET", "/v1/models/m", nil))
	if single.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", single.Code, single.Body.String())
	}
	var one struct {
		ID               string `json:"id"`
		SupportsThinking bool   `json:"supports_thinking"`
	}
	if err := json.Unmarshal(single.Body.Bytes(), &one); err != nil {
		t.Fatal(err)
	}
	if one.ID != "m" || !one.SupportsThinking {
		t.Errorf("single model = %+v, want m with thinking support", one)
	}
}

func TestStatusEndpoint(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}]}`))
	}))
	defer upstream.Close()

	cfg := testConfig(upstream, false)
	svc := proxy.NewService(cfg, providers.NewRegistry(nil), slog.New(slog.DiscardHandler))
	srv := New(serverOptions(t, svc))

	// Record a failure so the status shows something interesting.
	target, _ := svc.Router().Resolve("m")
	svc.Router().RecordFailure(target, 429)

	w := httptest.NewRecorder()
	srv.ServeHTTP(w, requestTo("GET", "/v1/status", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}

	var status map[string][]struct {
		Provider string  `json:"provider"`
		Health   float64 `json:"health"`
		Keys     []struct {
			Prefix string `json:"prefix"`
			Status string `json:"status"`
		} `json:"keys"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	if len(status["m"]) == 0 {
		t.Fatal("status for model 'm' missing")
	}
	group := status["m"][0]
	if group.Health >= 1.0 {
		t.Errorf("health = %f, want < 1.0 after failure", group.Health)
	}
	if len(group.Keys) == 0 || group.Keys[0].Status != "COOLING_DOWN" {
		t.Errorf("key status = %v, want COOLING_DOWN", group.Keys)
	}
}

func TestHealthEndpoint(t *testing.T) {
	srv := newTestServer(t, false)
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, httptest.NewRequest("GET", "/health", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	var resp map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp["status"] != "ok" {
		t.Errorf("status = %q, want ok", resp["status"])
	}
}

func TestCheckDimsHonoursLaterSlot(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[]}`))
	}))
	t.Cleanup(upstream.Close)

	cfg := &config.Config{
		ProxyKeys: []string{"sk-test"},
		ModelList: []config.ModelEntry{
			{ModelName: "m", Kind: config.KindEmbeddings, Provider: "alpha",
				ModelParams: config.ModelParams{Model: "e", APIKey: "k", APIBase: upstream.URL}},
			{ModelName: "m", Kind: config.KindEmbeddings, Provider: "alpha", Dims: intPtr(1536),
				ModelParams: config.ModelParams{Model: "e", APIKey: "k", APIBase: upstream.URL}},
		},
	}
	svc := proxy.NewService(cfg, providers.NewRegistry(nil), slog.New(slog.DiscardHandler))
	srv := New(serverOptions(t, svc))

	requestDims := func(n int) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, requestTo("POST", "/v1/embeddings", []byte(`{"model":"m","input":"x","dimensions":`+itos(n)+`}`)))
		return w
	}

	if got := requestDims(512); got.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, body = %s, want 400 for mismatched dimensions", got.Code, got.Body.String())
	}
	if got := requestDims(1536); got.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s, want 200 for matching dimensions", got.Code, got.Body.String())
	}
}

func intPtr(n int) *int { return &n }

func itos(n int) string { return strconv.Itoa(n) }

// serverForConfig builds a Server around an arbitrary config against an
// OpenAI-shaped test upstream; each test supplies its own upstream handler.
func serverForConfig(t *testing.T, cfg *config.Config) *Server {
	t.Helper()
	svc := proxy.NewService(cfg, providers.NewRegistry(nil), slog.New(slog.DiscardHandler))
	return New(serverOptions(t, svc))
}

// singleKindConfig builds a one-model config serving one operation kind.
func singleKindConfig(kind config.Kind, name, slug, upstream string) *config.Config {
	return &config.Config{
		ProxyKeys: []string{"sk-test"},
		ModelList: []config.ModelEntry{{
			ModelName: name,
			Kind:      kind,
			Provider:  slug,
			ModelParams: config.ModelParams{
				Model: name, APIKey: "key-" + slug, APIBase: upstream,
			},
		}},
	}
}

func TestChatBufferedRoundTrip(t *testing.T) {
	srv := newTestServer(t, false)
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, requestTo("POST", "/v1/chat/completions",
		[]byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`)))

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"content":"ok"`) {
		t.Errorf("body = %s, want the upstream completion", w.Body.String())
	}
	if got := w.Header().Get("Content-Type"); got != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", got)
	}
	if got := w.Header().Get("X-Pico-Provider"); got != "alpha" {
		t.Errorf("X-Pico-Provider = %q, want alpha", got)
	}
}

func TestChatSSERoundTrip(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, `data: {"choices":[{"delta":{"content":"hi"}}]}`+"\n\n")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(upstream.Close)

	srv := serverForConfig(t, testConfig(upstream, false))
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, requestTo("POST", "/v1/chat/completions",
		[]byte(`{"model":"m","messages":[{"role":"user","content":"hi"}],"stream":true}`)))

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	if got := w.Header().Get("Content-Type"); got != "text/event-stream" {
		t.Errorf("Content-Type = %q, want text/event-stream", got)
	}
	if !strings.Contains(w.Body.String(), `"content":"hi"`) || !strings.Contains(w.Body.String(), "data: [DONE]") {
		t.Errorf("body = %s, want the delta and the [DONE] sentinel", w.Body.String())
	}
}

func TestEmbeddingsRoundTrip(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[{"object":"embedding","index":0,"embedding":[0.1,0.2]}]}`))
	}))
	t.Cleanup(upstream.Close)

	srv := serverForConfig(t, singleKindConfig(config.KindEmbeddings, "e", "emb", upstream.URL))
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, requestTo("POST", "/v1/embeddings", []byte(`{"model":"e","input":"hi"}`)))

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"embedding"`) {
		t.Errorf("body = %s, want an embedding payload", w.Body.String())
	}
}

func TestTTSRoundTrip(t *testing.T) {
	audio := []byte("ID3-audio-bytes")
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write(audio)
	}))
	t.Cleanup(upstream.Close)

	srv := serverForConfig(t, singleKindConfig(config.KindTTS, "tts", "ttsprovider", upstream.URL))
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, requestTo("POST", "/v1/audio/speech", []byte(`{"model":"tts","input":"hello"}`)))

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	if !bytes.Equal(w.Body.Bytes(), audio) {
		t.Errorf("body = %q, want the upstream audio bytes", w.Body.Bytes())
	}
}

func TestSTTRoundTrip(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"text":"hello"}`))
	}))
	t.Cleanup(upstream.Close)

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	if err := mw.WriteField("model", "whisper"); err != nil {
		t.Fatal(err)
	}
	part, err := mw.CreateFormFile("file", "sample.wav")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write([]byte("RIFF-sample-audio")); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}

	r := httptest.NewRequest("POST", "/v1/audio/transcriptions", bytes.NewReader(buf.Bytes()))
	r.Header.Set("Authorization", "Bearer sk-test")
	r.Header.Set("Content-Type", mw.FormDataContentType())
	srv := serverForConfig(t, singleKindConfig(config.KindSTT, "whisper", "sttprovider", upstream.URL))
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, r)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"text":"hello"`) {
		t.Errorf("body = %s, want the transcription", w.Body.String())
	}
}

func TestModelsListingRoundTrip(t *testing.T) {
	srv := newTestServer(t, false)

	list := httptest.NewRecorder()
	srv.ServeHTTP(list, requestTo("GET", "/v1/models", nil))
	if list.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", list.Code, list.Body.String())
	}
	var listing struct {
		Object string `json:"object"`
		Data   []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(list.Body.Bytes(), &listing); err != nil {
		t.Fatal(err)
	}
	if listing.Object != "list" || len(listing.Data) != 1 || listing.Data[0].ID != "m" {
		t.Fatalf("listing = %+v, want one model named m", listing)
	}

	one := httptest.NewRecorder()
	srv.ServeHTTP(one, requestTo("GET", "/v1/models/m", nil))
	if one.Code != http.StatusOK || !strings.Contains(one.Body.String(), `"id":"m"`) {
		t.Errorf("single model = %d %s, want 200 with id m", one.Code, one.Body.String())
	}
}

// A 429 from the first upstream is not terminal: the walk moves to the next
// healthy slot and reports the hop in its headers.
func TestFailoverOnUpstream429(t *testing.T) {
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":"slow down"}`))
	}))
	t.Cleanup(bad.Close)
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"from good"}}]}`))
	}))
	t.Cleanup(good.Close)

	cfg := &config.Config{
		ProxyKeys: []string{"sk-test"},
		ModelList: []config.ModelEntry{
			{ModelName: "m", Kind: config.KindChat, Provider: "alpha",
				ModelParams: config.ModelParams{Model: "alpha/m", APIKey: "k1", APIBase: bad.URL}},
			{ModelName: "m", Kind: config.KindChat, Provider: "beta",
				ModelParams: config.ModelParams{Model: "beta/m", APIKey: "k2", APIBase: good.URL}},
		},
	}
	srv := serverForConfig(t, cfg)
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, requestTo("POST", "/v1/chat/completions", []byte(`{"model":"m","messages":[]}`)))

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "from good") {
		t.Errorf("body = %s, want the healthy upstream's reply", w.Body.String())
	}
	if got := w.Header().Get("X-Pico-Provider"); got != "beta" {
		t.Errorf("X-Pico-Provider = %q, want beta", got)
	}
	if got := w.Header().Get("X-Chain-Hops"); got != "1" {
		t.Errorf("X-Chain-Hops = %q, want 1", got)
	}
	if got := w.Header().Get("X-Chain-Tried"); got != "alpha,beta" {
		t.Errorf("X-Chain-Tried = %q, want alpha,beta", got)
	}
	if got := w.Header().Get("X-Pico-Attempts"); got != "2" {
		t.Errorf("X-Pico-Attempts = %q, want 2", got)
	}
}

// The proxy's own limiter returns 429 with the X-RateLimit-* numbers that
// caused the rejection and a Retry-After hint.
func TestQuota429Headers(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}]}`))
	}))
	t.Cleanup(upstream.Close)

	cfg := testConfig(upstream, false)
	cfg.ModelList[0].RPM = intPtr(1)
	svc := proxy.NewService(cfg, providers.NewRegistry(nil), slog.New(slog.DiscardHandler))
	svc.SetLimiter(ratelimit.New())
	srv := New(serverOptions(t, svc))

	body := []byte(`{"model":"m","messages":[]}`)
	first := httptest.NewRecorder()
	srv.ServeHTTP(first, requestTo("POST", "/v1/chat/completions", body))
	if first.Code != http.StatusOK {
		t.Fatalf("first status = %d, body = %s", first.Code, first.Body.String())
	}
	if got := first.Header().Get("X-RateLimit-RPM-Limit"); got != "1" {
		t.Errorf("X-RateLimit-RPM-Limit = %q, want 1", got)
	}
	if got := first.Header().Get("X-RateLimit-RPM-Remaining"); got != "0" {
		t.Errorf("X-RateLimit-RPM-Remaining = %q, want 0", got)
	}

	second := httptest.NewRecorder()
	srv.ServeHTTP(second, requestTo("POST", "/v1/chat/completions", body))
	if second.Code != http.StatusTooManyRequests {
		t.Fatalf("second status = %d, body = %s", second.Code, second.Body.String())
	}
	if !strings.Contains(second.Body.String(), "rate_limit_exceeded") {
		t.Errorf("body = %s, want a rate_limit_exceeded envelope", second.Body.String())
	}
	if got := second.Header().Get("Retry-After"); got == "" {
		t.Error("quota 429 should carry a Retry-After header")
	}
	if got := second.Header().Get("X-RateLimit-RPM-Limit"); got != "1" {
		t.Errorf("X-RateLimit-RPM-Limit = %q, want 1", got)
	}
}

func TestRequestRejections(t *testing.T) {
	srv := newTestServer(t, false)
	cases := []struct {
		name, wantBody string
		req            func() *http.Request
		want           int
	}{
		{"auth failure", "invalid API key", func() *http.Request {
			r := requestTo("POST", "/v1/chat/completions", []byte(`{"model":"m"}`))
			r.Header.Set("Authorization", "Bearer sk-wrong")
			return r
		}, http.StatusUnauthorized},
		{"oversized body", "request body too large", func() *http.Request {
			return requestTo("POST", "/v1/chat/completions", bytes.Repeat([]byte("x"), 8<<20))
		}, http.StatusRequestEntityTooLarge},
		{"unknown model", "not available", func() *http.Request {
			return requestTo("POST", "/v1/chat/completions", []byte(`{"model":"ghost"}`))
		}, http.StatusNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			srv.ServeHTTP(w, tc.req())
			if w.Code != tc.want {
				t.Errorf("status = %d, want %d (body %s)", w.Code, tc.want, w.Body.String())
			}
			if !strings.Contains(w.Body.String(), tc.wantBody) {
				t.Errorf("body = %s, want %q", w.Body.String(), tc.wantBody)
			}
		})
	}
}

func TestHMACRoundTrip(t *testing.T) {
	srv := newTestServer(t, true)
	body := []byte(`{"model":"m","messages":[]}`)

	ok := httptest.NewRecorder()
	srv.ServeHTTP(ok, signedRequest(body))
	if ok.Code != http.StatusOK {
		t.Fatalf("signed status = %d, body = %s", ok.Code, ok.Body.String())
	}

	bad := signedRequest(body)
	bad.Header.Set("X-Signature", "sha256=deadbeef")
	rejected := httptest.NewRecorder()
	srv.ServeHTTP(rejected, bad)
	if rejected.Code != http.StatusUnauthorized || !strings.Contains(rejected.Body.String(), "invalid HMAC signature") {
		t.Errorf("bad signature = %d %s, want 401 invalid HMAC signature", rejected.Code, rejected.Body.String())
	}
}
