package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/arkan/llm-pico/internal/providers"
)

func keysEnv(providers ...string) string {
	lines := []string{"PROXY_KEYS=sk-house-1,sk-house-2"}
	for _, p := range providers {
		lines = append(lines, strings.ToUpper(p)+"_1_KEY=key-"+p)
	}
	return strings.Join(lines, "\n") + "\n"
}

func providerYAML() string {
	return `
providers:
  openai-1:
    adapter: openai
    keys: OPENAI_1_KEY
  anthropic-1:
    adapter: anthropic
    keys: ANTHROPIC_1_KEY
  google-1:
    adapter: gemini
    keys: GOOGLE_1_KEY
  relay-1:
    adapter: openai-compat
    base_url: https://relay.example.net/v1
    keys: RELAY_1_KEY
  gpu-1:
    adapter: openai-compat
    base_url: http://127.0.0.1:8080/v1
    keys: GPU_1_KEY
    ctx: 8192
`
}

func modelsYAML() string {
	return `
gemini-flash:
  kind: chat
  model: google/gemini-flash
  providers: google-1, relay-1
  ctx: 1000000
  rpm: 60
  rpd: 1500
  tpm: 200000
  tpd: 2000000

gpt-mini:
  kind: chat
  providers: openai-1
  model: gpt-4o-mini
  ctx: 128000
  rpm: 300

embedding-small:
  kind: embeddings
  providers: openai-1, google-1
  dims: 1536
  tpm: 1000000

tts-1:
  kind: tts
  providers: openai-1
  rpm: 30
  cpm: 12000
  daily-audio-sec: 7200

whisper-1:
  kind: stt
  providers: openai-1, gpu-1
  rpm: 20
  audio-min: 60
`
}

func writeDir(t *testing.T, keys, providers, models, aliases string) string {
	t.Helper()
	dir := t.TempDir()
	write := func(name, content string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("keys.env", keys)
	write("provider.yaml", providers)
	write("models.yaml", models)
	if aliases != "" {
		write("aliases.yaml", aliases)
	}
	return dir
}

func fullDir(t *testing.T) string {
	t.Helper()
	return writeDir(t,
		keysEnv("openai", "anthropic", "google", "relay", "gpu"),
		providerYAML(), modelsYAML(), "")
}

func TestLoadEndToEnd(t *testing.T) {
	cfg, err := Load(fullDir(t))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.ProxyKeys) != 2 || cfg.ProxyKeys[0] != "sk-house-1" {
		t.Errorf("ProxyKeys = %v", cfg.ProxyKeys)
	}

	if got := len(cfg.ModelList); got != 8 {
		// gemini-flash x2, gpt-mini, embedding-small x2, tts-1, whisper-1 x2
		t.Fatalf("model entries = %d, want 8", got)
	}

	slots := cfg.Slots("gemini-flash")
	if len(slots) != 2 || slots[0].Provider != "google-1" || slots[1].Provider != "relay-1" {
		t.Fatalf("gemini-flash slots = %+v", slots)
	}
	if ctx := slots[0].EffectiveCtx(); ctx == nil || *ctx != 1000000 {
		t.Errorf("EffectiveCtx = %v", ctx)
	}
	if !slots[0].Images {
		t.Error("gemini chat slot should support images")
	}
	if !slots[1].Images {
		t.Error("openai-compat slot should claim images for chat")
	}

	whisper := cfg.Slots("whisper-1")
	if whisper[1].CtxOverride == nil || *whisper[1].CtxOverride != 8192 {
		t.Errorf("gpu slot ctx override = %v", whisper[1].CtxOverride)
	}
	if whisper[1].ModelParams.APIBase != "http://127.0.0.1:8080/v1" {
		t.Errorf("gpu slot base = %q", whisper[1].ModelParams.APIBase)
	}
	if !whisper[1].STT {
		t.Error("whisper gpu slot should be STT")
	}

	upstreamEntry, ok := cfg.Model("gpt-mini")
	if !ok || upstreamEntry.ModelParams.Model != "gpt-4o-mini" {
		t.Errorf("upstream override lookup failed: %v %v", upstreamEntry, ok)
	}

	if got := cfg.ModelList[0].ModelParams.Model; got != "google/gemini-flash" {
		t.Errorf("gemini-flash upstream model = %q", got)
	}

	key, ok := cfg.Model("tts-1")
	if !ok || key.ModelParams.Model != "tts-1" {
		t.Errorf("model field must default to the entry key: %v %v", key, ok)
	}

	tts := cfg.Slots("tts-1")[0]
	if tts.CPM == nil || *tts.CPM != 12000 || tts.TPM != nil {
		t.Errorf("tts limits: %+v", tts)
	}
}

// Chat models default to every media kind their adapter can translate; an
// explicit 'media:' list narrows that, and one kind never implies another.
func TestMediaCapabilitiesPerAdapterAndAllowList(t *testing.T) {
	models := `
gemini-default:
  kind: chat
  providers: google-1

anthropic-default:
  kind: chat
  providers: anthropic-1

video-only:
  kind: chat
  providers: google-1
  media: video

vision-only:
  kind: chat
  providers: google-1
  media: image

muted:
  kind: chat
  providers: google-1
  media: ""
`
	cfg, err := Load(writeDir(t, keysEnv("openai", "anthropic", "google", "relay", "gpu"),
		providerYAML(), models, ""))
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		model               string
		image, audio, video bool
	}{
		{"gemini-default", true, true, true},
		// Anthropic has no audio or video blocks, so the default must not
		// promise them even though the model did not narrow anything.
		{"anthropic-default", true, false, false},
		{"video-only", false, false, true},
		{"vision-only", true, false, false},
		{"muted", false, false, false},
	}
	for _, tc := range cases {
		slots := cfg.Slots(tc.model)
		if len(slots) != 1 {
			t.Fatalf("%s slots = %d, want 1", tc.model, len(slots))
		}
		got := slots[0]
		if got.Images != tc.image || got.Audio != tc.audio || got.Video != tc.video {
			t.Errorf("%s media flags = %v/%v/%v, want %v/%v/%v", tc.model,
				got.Images, got.Audio, got.Video, tc.image, tc.audio, tc.video)
		}
	}
}

// thinking: is an opt-in declaration that a chat model accepts the proxy's
// reasoning controls; it is what /v1/models reports.
func TestThinkingFlagPerModel(t *testing.T) {
	models := `
thinking-model:
  kind: chat
  providers: google-1
  thinking: true

plain-model:
  kind: chat
  providers: google-1
`
	cfg, err := Load(writeDir(t, keysEnv("openai", "anthropic", "google", "relay", "gpu"),
		providerYAML(), models, ""))
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Slots("thinking-model")[0].Thinking {
		t.Error("thinking: true was not carried into the model entry")
	}
	if cfg.Slots("plain-model")[0].Thinking {
		t.Error("thinking must default to false, not be inferred")
	}

	bad := `
embed:
  kind: embeddings
  providers: openai-1
  thinking: true
`
	_, err = Load(writeDir(t, keysEnv("openai", "anthropic", "google", "relay", "gpu"),
		providerYAML(), bad, ""))
	if err == nil || !strings.Contains(err.Error(), "thinking does not apply") {
		t.Fatalf("err = %v, want a thinking/kind mismatch", err)
	}
}

// media: describes chat content parts; on any other kind it must be rejected
// rather than silently ignored.
func TestMediaOnNonChatKindIsRejected(t *testing.T) {
	models := `
embed:
  kind: embeddings
  providers: openai-1
  media: image
`
	_, err := Load(writeDir(t, keysEnv("openai", "anthropic", "google", "relay", "gpu"),
		providerYAML(), models, ""))
	if err == nil || !strings.Contains(err.Error(), "media does not apply") {
		t.Fatalf("err = %v, want a media/kind mismatch", err)
	}
}

func TestRegistryBuiltFromProviders(t *testing.T) {
	cfg, err := Load(fullDir(t))
	if err != nil {
		t.Fatal(err)
	}
	reg, err := cfg.Registry()
	if err != nil {
		t.Fatal(err)
	}
	for _, slug := range []string{"openai-1", "anthropic-1", "google-1", "relay-1", "gpu-1"} {
		spec, err := reg.Lookup(slug)
		if err != nil {
			t.Fatalf("lookup %s: %v", slug, err)
		}
		_ = spec
	}
	spec, _ := reg.Lookup("relay-1")
	if spec.Protocol != providers.ProtocolOpenAI || spec.BaseURL != "https://relay.example.net/v1" {
		t.Errorf("relay spec = %+v", spec)
	}
	anthropic, _ := reg.Lookup("anthropic-1")
	if anthropic.Protocol != providers.ProtocolAnthropic {
		t.Errorf("anthropic protocol = %s", anthropic.Protocol)
	}
}

func TestLoadValidationErrors(t *testing.T) {
	cases := []struct {
		name    string
		keys    string
		prov    string
		models  string
		aliases string
		want    string
	}{
		{"unknown adapter", keysEnv("openai"),
			"providers:\n  bad:\n    adapter: wat\n    keys: OPENAI_1_KEY\n", "a:\n  kind: chat\n  providers: bad\n", "",
			"unknown adapter"},
		{"missing key ref", keysEnv("openai"),
			"providers:\n  openai-1:\n    adapter: openai\n    keys: NOPE_1_KEY\n", "a:\n  kind: chat\n  providers: openai-1\n", "",
			"not found in keys.env"},
		{"unknown provider ref", keysEnv("openai"),
			"providers:\n  openai-1:\n    adapter: openai\n    keys: OPENAI_1_KEY\n", "a:\n  kind: chat\n  providers: ghost\n", "",
			"unknown provider"},
		{"kind not supported", keysEnv("openai", "anthropic"),
			"providers:\n  anthropic-1:\n    adapter: anthropic\n    keys: ANTHROPIC_1_KEY\n",
			"v:\n  kind: stt\n  providers: anthropic-1\n", "",
			"does not support kind"},
		{"non-positive limit", keysEnv("openai"),
			"providers:\n  openai-1:\n    adapter: openai\n    keys: OPENAI_1_KEY\n",
			"a:\n  kind: chat\n  providers: openai-1\n  rpm: 0\n", "",
			"must be positive"},
		{"limit not for kind", keysEnv("openai"),
			"providers:\n  openai-1:\n    adapter: openai\n    keys: OPENAI_1_KEY\n",
			"a:\n  kind: chat\n  providers: openai-1\n  cpm: 100\n", "",
			"does not apply to kind"},
		{"unknown field", keysEnv("openai"),
			"providers:\n  openai-1:\n    adapter: openai\n    keys: OPENAI_1_KEY\n",
			"a:\n  kind: chat\n  providers: openai-1\n  typo: 1\n", "",
			"unknown field"},
		{"renamed upstream field", keysEnv("openai"),
			"providers:\n  openai-1:\n    adapter: openai\n    keys: OPENAI_1_KEY\n",
			"a:\n  kind: chat\n  providers: openai-1\n  upstream: b\n", "",
			"renamed to 'model'"},
		{"empty model field", keysEnv("openai"),
			"providers:\n  openai-1:\n    adapter: openai\n    keys: OPENAI_1_KEY\n",
			"a:\n  kind: chat\n  providers: openai-1\n  model: \"\"\n", "",
			"must not be empty"},
		{"legacy aliases file", keysEnv("openai"),
			"providers:\n  openai-1:\n    adapter: openai\n    keys: OPENAI_1_KEY\n",
			"a:\n  kind: chat\n  providers: openai-1\n", "cheap: a\n",
			"aliases.yaml is no longer supported"},
		{"missing keys", keysEnv(),
			"providers:\n  openai-1:\n    adapter: openai\n    keys: OPENAI_1_KEY\n",
			"a:\n  kind: chat\n  providers: openai-1\n", "",
			"not found in keys.env"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Load(writeDir(t, tc.keys, tc.prov, tc.models, tc.aliases))
			if err == nil {
				t.Fatalf("expected an error containing %q", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not contain %q", err.Error(), tc.want)
			}
		})
	}
}

func TestLoadErrorsCarryPathAndLine(t *testing.T) {
	_, err := Load(writeDir(t, keysEnv("openai"),
		"providers:\n  openai-1:\n    adapter: openai\n    keys: OPENAI_1_KEY\n",
		"a:\n  kind: wob\n", ""))
	if err == nil || !strings.Contains(err.Error(), "models.yaml") {
		t.Fatalf("error = %v", err)
	}
	if err == nil || !strings.Contains(err.Error(), "models.yaml:2") {
		t.Fatalf("error should carry a line number, got %v", err)
	}
}

func TestLoadWithoutAliasesFile(t *testing.T) {
	cfg, err := Load(writeDir(t, keysEnv("openai"),
		"providers:\n  openai-1:\n    adapter: openai\n    keys: OPENAI_1_KEY\n",
		"a:\n  kind: chat\n  providers: openai-1\n", ""))
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.ModelList[0].ModelParams.Model; got != "a" {
		t.Errorf("upstream model = %q, want the entry key", got)
	}
}

func testKeys() string {
	return keysEnv("openai", "anthropic", "google", "relay", "gpu")
}

// Both the hyphenated and underscored spellings of the multi-word knobs are
// accepted, and retries: 0 is a valid "one attempt per slot" setting.
func TestModelKnobsParsingAndAliases(t *testing.T) {
	models := `
dashed:
  kind: chat
  providers: google-1
  retries: 3
  attempt-budget: 5
  max-output: 256

underscored:
  kind: chat
  providers: google-1
  retries: 0
  attempt_budget: 2
  max_output: 128
`
	cfg, err := Load(writeDir(t, testKeys(), providerYAML(), models, ""))
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name                    string
		retries, budget, maxOut int
	}{
		{"dashed", 3, 5, 256},
		{"underscored", 0, 2, 128},
	}
	for _, tc := range cases {
		slots := cfg.Slots(tc.name)
		if len(slots) != 1 {
			t.Fatalf("%s slots = %d, want 1", tc.name, len(slots))
		}
		got := slots[0]
		if got.Retries == nil || *got.Retries != tc.retries {
			t.Errorf("%s retries = %v, want %d", tc.name, got.Retries, tc.retries)
		}
		if got.AttemptBudget == nil || *got.AttemptBudget != tc.budget {
			t.Errorf("%s attempt budget = %v, want %d", tc.name, got.AttemptBudget, tc.budget)
		}
		if got.MaxOutput == nil || *got.MaxOutput != tc.maxOut {
			t.Errorf("%s max output = %v, want %d", tc.name, got.MaxOutput, tc.maxOut)
		}
	}
}

// An omitted knob stays nil so callers can distinguish "unset" from zero.
func TestModelKnobsAbsentDefaults(t *testing.T) {
	models := `
plain:
  kind: chat
  providers: google-1
`
	cfg, err := Load(writeDir(t, testKeys(), providerYAML(), models, ""))
	if err != nil {
		t.Fatal(err)
	}
	got := cfg.Slots("plain")[0]
	if got.Retries != nil || got.AttemptBudget != nil || got.MaxOutput != nil {
		t.Errorf("unset knobs should stay nil: retries=%v budget=%v maxOut=%v",
			got.Retries, got.AttemptBudget, got.MaxOutput)
	}
	if got.NoCache {
		t.Error("cache defaults to on; NoCache should be false")
	}
}

func TestCacheFalseSetsNoCache(t *testing.T) {
	models := `
uncached:
  kind: chat
  providers: google-1
  cache: false

cached:
  kind: chat
  providers: google-1
  cache: true
`
	cfg, err := Load(writeDir(t, testKeys(), providerYAML(), models, ""))
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Slots("uncached")[0].NoCache {
		t.Error("cache: false should set NoCache")
	}
	if cfg.Slots("cached")[0].NoCache {
		t.Error("cache: true should leave NoCache false")
	}
}

func TestNegativeRetriesRejected(t *testing.T) {
	models := `
a:
  kind: chat
  providers: openai-1
  retries: -1
`
	_, err := Load(writeDir(t, testKeys(), providerYAML(), models, ""))
	if err == nil || !strings.Contains(err.Error(), "must not be negative") {
		t.Fatalf("err = %v, want a negative-retries rejection", err)
	}
}

func TestAttemptBudgetAndMaxOutputValidation(t *testing.T) {
	cases := []struct {
		name, field, want string
	}{
		{"zero attempt-budget", "attempt-budget: 0", "must be positive"},
		{"zero max-output", "max-output: 0", "must be positive"},
		{"negative attempt_budget", "attempt_budget: -1", "must be positive"},
		{"negative max_output", "max_output: -2", "must be positive"},
		{"non-integer max-output", "max-output: lots", "must be an integer"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			models := "a:\n  kind: chat\n  providers: openai-1\n  " + tc.field + "\n"
			_, err := Load(writeDir(t, testKeys(), providerYAML(), models, ""))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

// A provider-level ctx overrides the model declaration in either direction,
// while slots on providers without an override keep the model's value.
func TestPerSlotCtxOverridePrecedence(t *testing.T) {
	models := `
with-model-ctx:
  kind: chat
  providers: google-1, gpu-1
  ctx: 20000

without-model-ctx:
  kind: chat
  providers: google-1, gpu-1
`
	cfg, err := Load(writeDir(t, testKeys(), providerYAML(), models, ""))
	if err != nil {
		t.Fatal(err)
	}

	first := cfg.Slots("with-model-ctx")
	if len(first) != 2 {
		t.Fatalf("slots = %d, want 2", len(first))
	}
	if first[0].CtxOverride != nil {
		t.Errorf("google-1 should have no override, got %v", *first[0].CtxOverride)
	}
	if ctx := first[0].EffectiveCtx(); ctx == nil || *ctx != 20000 {
		t.Errorf("google-1 effective ctx = %v, want the model's 20000", ctx)
	}
	if first[1].CtxOverride == nil || *first[1].CtxOverride != 8192 {
		t.Fatalf("gpu-1 override = %v, want 8192", first[1].CtxOverride)
	}
	if ctx := first[1].EffectiveCtx(); ctx == nil || *ctx != 8192 {
		t.Errorf("gpu-1 effective ctx = %v, want the provider's 8192", ctx)
	}

	second := cfg.Slots("without-model-ctx")
	if second[0].EffectiveCtx() != nil {
		t.Errorf("google-1 effective ctx = %v, want nil", *second[0].EffectiveCtx())
	}
	if ctx := second[1].EffectiveCtx(); ctx == nil || *ctx != 8192 {
		t.Errorf("gpu-1 effective ctx = %v, want 8192 even without a model ctx", ctx)
	}
}

func TestThinkingRejectedOnEveryNonChatKind(t *testing.T) {
	for _, kind := range []Kind{KindEmbeddings, KindTTS, KindSTT} {
		t.Run(string(kind), func(t *testing.T) {
			models := "a:\n  kind: " + string(kind) + "\n  providers: openai-1\n  thinking: true\n"
			_, err := Load(writeDir(t, testKeys(), providerYAML(), models, ""))
			if err == nil || !strings.Contains(err.Error(), "thinking does not apply") {
				t.Fatalf("err = %v, want a thinking/kind mismatch", err)
			}
		})
	}
}
