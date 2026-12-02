package httpx

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/arkan/llm-pico/internal/ratelimit"
)

func TestErrorEnvelopeConstructors(t *testing.T) {
	tests := []struct {
		name string
		err  *Error
		want string
	}{
		{"BadRequest", BadRequest("bad input"), `{"error":{"message":"bad input","type":"bad_request","code":400}}`},
		{"Unauthorized", Unauthorized("no auth"), `{"error":{"message":"no auth","type":"unauthorized","code":401}}`},
		{"RateLimited", RateLimited("slow down", 30), `{"error":{"message":"slow down","type":"rate_limit_exceeded","code":429,"retry_after":30}}`},
		{"RateLimitedNoRetry", RateLimited("slow down", 0), `{"error":{"message":"slow down","type":"rate_limit_exceeded","code":429}}`},
		{"UpstreamClamped", Upstream(200, "oops"), `{"error":{"message":"oops","type":"upstream_error","code":502}}`},
		{"UpstreamPassthrough", Upstream(503, "down"), `{"error":{"message":"down","type":"upstream_error","code":503}}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := string(tt.err.Marshal()); got != tt.want {
				t.Errorf("Marshal() = %s, want %s", got, tt.want)
			}
		})
	}
}

func TestErrorWrite(t *testing.T) {
	e := BadRequest("bad input")
	rec := httptest.NewRecorder()
	e.Write(rec)

	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusBadRequest)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}
	if got, want := strings.TrimSpace(rec.Body.String()), string(e.Marshal()); got != want {
		t.Errorf("body = %s, want %s", got, want)
	}
}

func TestRetryAfterEmission(t *testing.T) {
	tests := []struct {
		name  string
		retry int
		want  string
	}{
		{"positive", 30, "30"},
		{"one", 1, "1"},
		{"zero", 0, ""},
		{"negative", -5, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			RateLimited("slow", tt.retry).Write(rec)
			if got := rec.Header().Get("Retry-After"); got != tt.want {
				t.Errorf("Retry-After = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestErrorHeadersPassthrough(t *testing.T) {
	e := RateLimited("quota", 60)
	e.Headers = http.Header{}
	e.Headers.Set("X-RateLimit-RPM-Limit", "10")
	e.Headers.Set("X-RateLimit-RPM-Remaining", "0")
	e.Headers.Set("X-RateLimit-RPM-Reset", "123")

	rec := httptest.NewRecorder()
	e.Write(rec)

	want := map[string]string{
		"X-RateLimit-RPM-Limit":     "10",
		"X-RateLimit-RPM-Remaining": "0",
		"X-RateLimit-RPM-Reset":     "123",
		"Retry-After":               "60",
	}
	for k, v := range want {
		if got := rec.Header().Get(k); got != v {
			t.Errorf("%s = %q, want %q", k, got, v)
		}
	}
}

// An upstream header copied into Headers must not duplicate the value the
// error already carries, or the client sees two Retry-After lines.
func TestRetryAfterNotDuplicated(t *testing.T) {
	e := RateLimited("quota", 60)
	e.Headers = http.Header{}
	e.Headers.Set("Retry-After", "60")

	rec := httptest.NewRecorder()
	e.Write(rec)

	if got := rec.Header().Values("Retry-After"); len(got) != 1 || got[0] != "60" {
		t.Errorf("Retry-After = %v, want exactly one '60'", got)
	}
}

func TestRateLimitHeaders(t *testing.T) {
	limiter := ratelimit.New()
	limits := ratelimit.Limits{ratelimit.RPM: ratelimit.Ptr(10)}
	const keyHash, model, slot = "kh", "model", "slot"
	level := ratelimit.LevelModel

	for i := 0; i < 3; i++ {
		if r := limiter.CheckAndReserve(keyHash, model, slot, level, limits, ratelimit.Costs{}); r != nil {
			t.Fatalf("reserve %d: %v", i, r)
		}
	}

	h := RateLimitHeaders(limiter, keyHash, model, slot, level, limits)
	want := map[string]string{
		"X-RateLimit-RPM-Limit":     "10",
		"X-RateLimit-RPM-Remaining": "7",
	}
	for k, v := range want {
		if got := h.Get(k); got != v {
			t.Errorf("%s = %q, want %q", k, got, v)
		}
	}
	if h.Get("X-RateLimit-RPM-Reset") == "" {
		t.Error("X-RateLimit-RPM-Reset missing")
	}
	if got := h.Get("X-RateLimit-TPM-Limit"); got != "" {
		t.Errorf("unconfigured window header = %q, want empty", got)
	}
}

func TestRateLimitHeadersEmpty(t *testing.T) {
	tests := []struct {
		name    string
		limiter *ratelimit.Limiter
		limits  ratelimit.Limits
	}{
		{"nil limiter", nil, ratelimit.Limits{ratelimit.RPM: ratelimit.Ptr(10)}},
		{"no limits", ratelimit.New(), ratelimit.Limits{}},
		{"nil entries", ratelimit.New(), ratelimit.Limits{ratelimit.RPM: nil}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if h := RateLimitHeaders(tt.limiter, "kh", "model", "slot", ratelimit.LevelModel, tt.limits); len(h) != 0 {
				t.Errorf("headers = %v, want empty", h)
			}
		})
	}
}

func TestWithExtra(t *testing.T) {
	e := BadRequest("oops")
	if got := e.WithExtra("field", "value"); got != e {
		t.Error("WithExtra must return the receiver")
	}
	e.WithExtra("count", 2)
	e.WithExtra("type", "overridden")

	var decoded map[string]any
	if err := json.Unmarshal(e.Marshal(), &decoded); err != nil {
		t.Fatal(err)
	}
	body, ok := decoded["error"].(map[string]any)
	if !ok {
		t.Fatalf("error envelope missing or wrong shape: %v", decoded)
	}
	want := map[string]any{
		"field": "value",
		"count": float64(2),
		"type":  "overridden",
		"code":  float64(400),
	}
	for k, v := range want {
		if body[k] != v {
			t.Errorf("error[%q] = %v, want %v", k, body[k], v)
		}
	}
}

func TestApplyHeader(t *testing.T) {
	dst := http.Header{}
	dst.Set("X-Old", "keep")
	dst.Set("X-Replace", "old")
	src := http.Header{}
	src.Set("X-Replace", "new")
	src.Set("X-New", "added")

	ApplyHeader(dst, src)

	if got := dst.Get("X-Old"); got != "keep" {
		t.Errorf("X-Old = %q, want keep", got)
	}
	if got := dst.Values("X-Replace"); len(got) != 1 || got[0] != "new" {
		t.Errorf("X-Replace = %v, want [new] (replaced, not appended)", got)
	}
	if got := dst.Get("X-New"); got != "added" {
		t.Errorf("X-New = %q, want added", got)
	}
}

func TestModelInfoJSONTags(t *testing.T) {
	resp := ModelListResponse([]ModelInfo{{ID: "m1", Images: true, Tools: true, Reasoning: true}})
	payload, err := json.Marshal(resp)
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		Object string           `json:"object"`
		Data   []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(payload, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.Object != "list" {
		t.Errorf("object = %q, want list", decoded.Object)
	}
	if len(decoded.Data) != 1 {
		t.Fatalf("data length = %d, want 1", len(decoded.Data))
	}
	m := decoded.Data[0]
	if m["id"] != "m1" || m["object"] != "model" || m["owned_by"] != "llm-pico" {
		t.Errorf("identity fields = %v", m)
	}
	if _, ok := m["created"]; !ok {
		t.Error("created field missing")
	}
	wantCaps := map[string]bool{
		"supports_images":    true,
		"supports_audio":     false,
		"supports_video":     false,
		"supports_thinking":  false,
		"supports_tools":     true,
		"supports_reasoning": true,
	}
	for k, want := range wantCaps {
		got, ok := m[k].(bool)
		if !ok || got != want {
			t.Errorf("%s = %v (present=%v), want %v", k, m[k], ok, want)
		}
	}
}
