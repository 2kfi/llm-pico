package main

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/arkan/llm-pico/internal/config"
	"github.com/arkan/llm-pico/internal/providers"
	"github.com/arkan/llm-pico/internal/proxy"
)

func TestProbeTargets(t *testing.T) {
	ps := []config.ProviderSlot{
		{Name: "a", Adapter: "openai", BaseURL: "https://a.example/v1"},
		{Name: "b", Adapter: "gemini", BaseURL: "https://b.example/v1"},
	}
	models := []config.ModelEntry{
		{ModelName: "m1", Provider: "a", ModelParams: config.ModelParams{Model: "one", APIKey: "k1"}},
		{ModelName: "m2", Provider: "b", ModelParams: config.ModelParams{Model: "two", APIKeys: []string{"k2", "k3"}}},
		{ModelName: "m3", Provider: "a", ModelParams: config.ModelParams{Model: "three", APIBase: "https://override.example/v1"}},
		{ModelName: "m4", Provider: "missing", ModelParams: config.ModelParams{Model: "four"}},
	}

	got := probeTargets(ps, models)
	want := []probeTarget{
		{modelName: "m1", provider: "a", adapter: "openai", adapterBase: "https://a.example/v1", requestBase: "https://a.example/v1", key: "k1", model: "one"},
		{modelName: "m2", provider: "b", adapter: "gemini", adapterBase: "https://b.example/v1", requestBase: "https://b.example/v1", key: "k2", model: "two"},
		{modelName: "m3", provider: "a", adapter: "openai", adapterBase: "https://a.example/v1", requestBase: "https://override.example/v1", key: "", model: "three"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("probeTargets() = %+v, want %+v", got, want)
	}
}

func TestProbePassUsesTargetAdapter(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}],"usage":{"total_tokens":1}}`))
	}))
	defer upstream.Close()

	svc := proxy.NewService(&config.Config{}, providers.NewRegistry(nil), slog.New(slog.DiscardHandler))
	targets := []probeTarget{
		{modelName: "ok", provider: "a", adapter: "openai", adapterBase: upstream.URL, requestBase: upstream.URL, key: "k", model: "m"},
		{modelName: "bad", provider: "a", adapter: "openai", adapterBase: "://bad", requestBase: "://bad", key: "k", model: "m"},
	}

	if failed := probePass(svc, slog.New(slog.DiscardHandler), targets); failed != 1 {
		t.Fatalf("probePass failures = %d, want 1", failed)
	}
	if caps, ok := svc.Capability("ok"); !ok || !caps.SupportsTools {
		t.Fatalf("capability for reachable target = %+v, ok=%v", caps, ok)
	}
	if _, ok := svc.Capability("bad"); ok {
		t.Fatal("unreachable target recorded a capability")
	}
}
