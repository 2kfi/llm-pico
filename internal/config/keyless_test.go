package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadAllowsKeylessProviderBeforeModelsAreConfigured(t *testing.T) {
	dir := t.TempDir()
	write := func(name, value string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("keys.env", "PROXY_KEYS=sk-client\n")
	write("provider.yaml", "providers:\n  future-provider:\n    adapter: openai-compat\n    base_url: https://example.test/v1\n")
	write("models.yaml", "{}\n")
	cfg, err := Load(dir)
	if err != nil {
		t.Fatalf("Load should accept an incomplete editor config: %v", err)
	}
	if len(cfg.Providers()) != 1 || len(cfg.ModelList) != 0 {
		t.Fatalf("unexpected config: providers=%d models=%d", len(cfg.Providers()), len(cfg.ModelList))
	}
}

func TestLoadRejectsModelLinkedToKeylessProvider(t *testing.T) {
	dir := t.TempDir()
	write := func(name, value string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("keys.env", "PROXY_KEYS=sk-client\n")
	write("provider.yaml", "providers:\n  future-provider:\n    adapter: openai-compat\n    base_url: https://example.test/v1\n")
	write("models.yaml", "demo:\n  kind: chat\n  providers: future-provider\n")
	if _, err := Load(dir); err == nil {
		t.Fatal("expected keyless model provider to fail")
	}
}
