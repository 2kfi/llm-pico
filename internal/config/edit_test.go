package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEditableRoundTrip(t *testing.T) {
	dir := t.TempDir()
	// Start from a valid config.
	write := func(name, content string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("keys.env", "PROXY_KEYS=sk-test\nOPENAI_1_KEY=sk-upstream\n")
	write("provider.yaml", "providers:\n  openai-1:\n    adapter: openai\n    keys: OPENAI_1_KEY\n")
	write("models.yaml", "gpt-4o-mini:\n  kind: chat\n  model: gpt-4o-mini\n  providers: openai-1\n  ctx: 128000\n  rpm: 300\n  tpm: 500000\n")

	ed, err := LoadEditable(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(ed.Providers) != 1 || ed.Providers[0].Name != "openai-1" {
		t.Fatalf("providers = %+v", ed.Providers)
	}
	if len(ed.Models) != 1 || ed.Models[0].Name != "gpt-4o-mini" {
		t.Fatalf("models = %+v", ed.Models)
	}

	// Add a provider + model like the TUI would.
	ed.UpsertProvider(ProviderDef{Name: "relay-1", Adapter: "openai-compat", BaseURL: "http://127.0.0.1:8080/v1", Keys: []string{"RELAY_1_KEY"}})
	ed.SetKey("RELAY_1_KEY", "rk-test")
	ctx := 8192
	rpm := 60
	tpm := 100000
	ed.UpsertModel(ModelDef{Name: "llama3", Kind: KindChat, Model: "llama3", Providers: []string{"relay-1"}, Ctx: &ctx, RPM: &rpm, TPM: &tpm})

	if err := ed.Validate(); err != nil {
		t.Fatalf("validate: %v", err)
	}
	if err := ed.Save(); err != nil {
		t.Fatalf("save: %v", err)
	}

	// Saved config must load.
	cfg, err := Load(dir)
	if err != nil {
		t.Fatalf("load after save: %v", err)
	}
	if _, ok := cfg.Model("llama3"); !ok {
		t.Fatalf("llama3 not found after save")
	}
	p, ok := cfg.Model("gpt-4o-mini")
	if !ok || p.Ctx == nil || *p.Ctx != 128000 {
		t.Fatalf("gpt-4o-mini lost: %+v", p)
	}

	// Round-trip through LoadEditable again.
	ed2, err := LoadEditable(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(ed2.Providers) != 2 {
		t.Fatalf("providers after reload = %d", len(ed2.Providers))
	}
	if ed2.Keys["RELAY_1_KEY"] != "rk-test" {
		t.Fatalf("relay key = %q", ed2.Keys["RELAY_1_KEY"])
	}
}

func TestEditableSavePreservesUnrelatedKeyLines(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "keys.env"), []byte("# comment\nPROXY_KEYS=sk-test\nOPENAI_1_KEY=old\nSOMETHING_ELSE=keep\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "provider.yaml"), []byte("providers: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "models.yaml"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ed, err := LoadEditable(dir)
	if err != nil {
		t.Fatal(err)
	}
	ed.SetKey("OPENAI_1_KEY", "new")
	ed.SetKey("NEW_KEY", "added")
	if err := ed.SaveKeys(); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "keys.env"))
	s := string(b)
	for _, want := range []string{"# comment", "PROXY_KEYS=sk-test", "OPENAI_1_KEY=new", "SOMETHING_ELSE=keep", "NEW_KEY=added"} {
		if !contains(s, want) {
			t.Fatalf("keys.env missing %q:\n%s", want, s)
		}
	}
}

func contains(s, sub string) bool { return strings.Contains(s, sub) }
