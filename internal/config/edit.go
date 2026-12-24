package config

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/arkan/llm-pico/internal/keysenv"
	"gopkg.in/yaml.v3"
)

// ProviderDef is the editable form of one provider.yaml entry.
type ProviderDef struct {
	Name    string
	Adapter string
	BaseURL string
	Keys    []string // key names as referenced in keys.env
	Ctx     *int
}

// ModelDef is the editable form of one models.yaml entry.
type ModelDef struct {
	Name      string
	Kind      Kind
	Model     string   // upstream model name; empty means same as Name
	Providers []string // provider slot names, priority order
	Ctx       *int
	Dims      *int
	RPM       *int
	RPD       *int
	TPM       *int
	TPD       *int
	CPM       *int
	CPD       *int
	AudioSec  *int
	AudioMin  *int
	MaxOutput *int
	Retries   *int
	Budget    *int
	Thinking  *bool
	Tools     *bool
	Reasoning *bool
	Cache     *bool // nil = default (true); false = disabled
	Media     []string
	MediaSet  bool
}

// Editable is a mutable config snapshot for the TUI/editor.
type Editable struct {
	Dir         string
	ProxyKeys   []string
	Keys        map[string]string // name -> value
	DeletedKeys map[string]bool
	Providers   []ProviderDef
	Models      []ModelDef
}

// LoadEditable reads config files from dir into an editable form.
// Missing files are treated as empty so the TUI can build a config from scratch.
func LoadEditable(dir string) (*Editable, error) {
	e := &Editable{Dir: dir, Keys: map[string]string{}, DeletedKeys: map[string]bool{}}
	keyPath := filepath.Join(dir, "keys.env")
	if _, err := os.Stat(keyPath); err == nil {
		env, err := keysenv.Load(keyPath)
		if err != nil {
			// Keep going so the TUI can repair a broken file.
			// But surface totally unreadable cases? keysenv.Load already
			// gives good errors; only ignore "no keys" style empties.
			if !strings.Contains(err.Error(), "no PROXY_KEYS") {
				return nil, err
			}
		} else {
			e.ProxyKeys = env.ProxyKeys
			if env.Keys != nil {
				e.Keys = env.Keys
			}
		}
	} else if !os.IsNotExist(err) {
		return nil, fmt.Errorf("keys.env: %w", err)
	}
	providersPath := filepath.Join(dir, "provider.yaml")
	if b, err := os.ReadFile(providersPath); err == nil {
		e.Providers, err = parseProviderDefs(b)
		if err != nil {
			return nil, err
		}
	} else if !os.IsNotExist(err) {
		return nil, fmt.Errorf("provider.yaml: %w", err)
	}
	modelsPath := filepath.Join(dir, "models.yaml")
	if b, err := os.ReadFile(modelsPath); err == nil {
		e.Models, err = parseModelDefs(b)
		if err != nil {
			return nil, err
		}
	} else if !os.IsNotExist(err) {
		return nil, fmt.Errorf("models.yaml: %w", err)
	}
	return e, nil
}

func parseProviderDefs(data []byte) ([]ProviderDef, error) {
	var root yaml.Node
	if err := yaml.Unmarshal(data, &root); err != nil {
		return nil, fmt.Errorf("provider.yaml: %w", err)
	}
	top := docValue(&root, "providers")
	if top == nil {
		return nil, fmt.Errorf("provider.yaml:%d: expected a top-level 'providers' mapping", lineOf(&root))
	}
	for _, provider := range entries(top) {
		if ctxNode := node(provider.value, "ctx"); ctxNode != nil {
			var value int
			if err := ctxNode.Decode(&value); err != nil || value <= 0 {
				return nil, fmt.Errorf("provider.yaml:%d: %s: ctx must be a positive integer", ctxNode.Line, provider.key)
			}
		}
	}
	var out []ProviderDef
	for _, entry := range entries(top) {
		keyNames, err := keysField(node(entry.value, "keys"))
		if err != nil {
			return nil, fmt.Errorf("provider.yaml:%d: %s: keys: %v", entry.keyLine, entry.key, err)
		}
		out = append(out, ProviderDef{
			Name:    entry.key,
			Adapter: str(entry.value, "adapter"),
			BaseURL: str(entry.value, "base_url"),
			Keys:    keyNames,
			Ctx:     intField(entry.value, "ctx"),
		})
	}
	return out, nil
}

func parseModelDefs(data []byte) ([]ModelDef, error) {
	var root yaml.Node
	if err := yaml.Unmarshal(data, &root); err != nil {
		return nil, fmt.Errorf("models.yaml: %w", err)
	}
	body := &root
	if root.Kind == yaml.DocumentNode {
		if len(root.Content) == 0 {
			return nil, nil
		}
		body = root.Content[0]
	}
	if body.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("models.yaml:%d: expected a mapping of model names", body.Line)
	}
	for _, model := range entries(body) {
		if model.value.Kind != yaml.MappingNode {
			return nil, fmt.Errorf("models.yaml:%d: %s: expected a mapping", model.value.Line, model.key)
		}
		for _, field := range entries(model.value) {
			switch field.key {
			case "ctx", "dims", "rpm", "rpd", "tpm", "tpd", "cpm", "cpd",
				"daily-audio-sec", "audio-min", "max-output", "max_output",
				"retries", "attempt-budget", "attempt_budget":
				var value int
				if err := field.value.Decode(&value); err != nil {
					return nil, fmt.Errorf("models.yaml:%d: %s: %s must be an integer", field.value.Line, model.key, field.key)
				}
			}
		}
	}
	var out []ModelDef
	for _, entry := range entries(body) {
		m := ModelDef{Name: entry.key}
		for _, f := range entries(entry.value) {
			switch f.key {
			case "kind":
				m.Kind = Kind(f.value.Value)
			case "model":
				m.Model = strings.TrimSpace(f.value.Value)
			case "providers":
				names, err := nameList(f.value)
				if err != nil {
					return nil, fmt.Errorf("models.yaml:%d: %s: providers: %v", f.keyLine, m.Name, err)
				}
				m.Providers = names
			case "ctx":
				m.Ctx = intField(entry.value, "ctx")
			case "dims":
				m.Dims = intField(entry.value, "dims")
			case "rpm":
				m.RPM = intField(entry.value, "rpm")
			case "rpd":
				m.RPD = intField(entry.value, "rpd")
			case "tpm":
				m.TPM = intField(entry.value, "tpm")
			case "tpd":
				m.TPD = intField(entry.value, "tpd")
			case "cpm":
				m.CPM = intField(entry.value, "cpm")
			case "cpd":
				m.CPD = intField(entry.value, "cpd")
			case "daily-audio-sec":
				m.AudioSec = intField(entry.value, "daily-audio-sec")
			case "audio-min":
				m.AudioMin = intField(entry.value, "audio-min")
			case "max-output", "max_output":
				m.MaxOutput = intField(entry.value, f.key)
			case "retries":
				m.Retries = intField(entry.value, "retries")
			case "attempt-budget", "attempt_budget":
				m.Budget = intField(entry.value, f.key)
			case "thinking":
				v, err := boolValue(f.value, m.Name, "thinking")
				if err != nil {
					return nil, err
				}
				m.Thinking = &v
			case "tools":
				v, err := boolValue(f.value, m.Name, "tools")
				if err != nil {
					return nil, err
				}
				m.Tools = &v
			case "reasoning":
				v, err := boolValue(f.value, m.Name, "reasoning")
				if err != nil {
					return nil, err
				}
				m.Reasoning = &v
			case "cache":
				v, err := boolValue(f.value, m.Name, "cache")
				if err != nil {
					return nil, err
				}
				m.Cache = &v
			case "media":
				m.MediaSet = true
				names, err := nameList(f.value)
				if err != nil {
					return nil, fmt.Errorf("models.yaml:%d: %s: media: %v", f.keyLine, m.Name, err)
				}
				m.Media = names
			default:
				return nil, fmt.Errorf("models.yaml:%d: %s: unsupported field %q cannot be preserved by the editor", f.keyLine, m.Name, f.key)
			}
		}
		out = append(out, m)
	}
	return out, nil
}

// Save writes provider.yaml, models.yaml and keys.env back to e.Dir.
func (e *Editable) Save() error {
	if err := os.MkdirAll(e.Dir, 0o755); err != nil {
		return fmt.Errorf("create config dir: %w", err)
	}
	if err := e.SaveKeys(); err != nil {
		return err
	}
	if err := e.SaveProviders(); err != nil {
		return err
	}
	return e.SaveModels()
}

func (e *Editable) SaveKeys() error {
	path := filepath.Join(e.Dir, "keys.env")
	// Merge: preserve existing file lines for unrelated keys/comments,
	// update known keys, append missing ones.
	existing := ""
	if b, err := os.ReadFile(path); err == nil {
		existing = string(b)
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("keys.env: %w", err)
	}
	content := renderKeysEnv(existing, e.ProxyKeys, e.Keys, e.DeletedKeys)
	if err := writeAtomic(path, []byte(content), 0o600); err != nil {
		return fmt.Errorf("write keys.env: %w", err)
	}
	return nil
}

func (e *Editable) SaveProviders() error {
	b, err := marshalProviders(e.Providers)
	if err != nil {
		return err
	}
	if err := writeAtomic(filepath.Join(e.Dir, "provider.yaml"), b, 0o644); err != nil {
		return fmt.Errorf("write provider.yaml: %w", err)
	}
	return nil
}

func (e *Editable) SaveModels() error {
	b, err := marshalModels(e.Models)
	if err != nil {
		return err
	}
	if err := writeAtomic(filepath.Join(e.Dir, "models.yaml"), b, 0o644); err != nil {
		return fmt.Errorf("write models.yaml: %w", err)
	}
	return nil
}

// SetKey sets or adds an upstream key value.
func (e *Editable) SetKey(name, value string) {
	if e.Keys == nil {
		e.Keys = map[string]string{}
	}
	e.Keys[name] = value
	if e.DeletedKeys != nil {
		delete(e.DeletedKeys, name)
	}
}

// RemoveKeyIfUnreferenced removes a secret only after no provider refers to it.
func (e *Editable) RemoveKeyIfUnreferenced(name string) {
	for _, provider := range e.Providers {
		for _, key := range provider.Keys {
			if key == name {
				return
			}
		}
	}
	delete(e.Keys, name)
	if e.DeletedKeys == nil {
		e.DeletedKeys = map[string]bool{}
	}
	e.DeletedKeys[name] = true
}

// DeleteProviderAndUnlink removes a provider and unlinks its models. Models
// without any remaining provider slots are removed instead of being saved invalid.
func (e *Editable) DeleteProviderAndUnlink(name string) {
	provider, _ := e.Provider(name)
	ownedKeys := append([]string(nil), provider.Keys...)
	e.DeleteProvider(name)
	out := e.Models[:0]
	for _, model := range e.Models {
		kept := model.Providers[:0]
		for _, provider := range model.Providers {
			if provider != name {
				kept = append(kept, provider)
			}
		}
		model.Providers = kept
		if len(model.Providers) > 0 {
			out = append(out, model)
		}
	}
	e.Models = out
	for _, key := range ownedKeys {
		e.RemoveKeyIfUnreferenced(key)
	}
}

// ModelDef returns a model definition by caller-facing name.
func (e *Editable) ModelDef(name string) (ModelDef, bool) {
	for _, model := range e.Models {
		if model.Name == name {
			return model, true
		}
	}
	return ModelDef{}, false
}

// UpsertProvider adds or replaces a provider by name.
func (e *Editable) UpsertProvider(p ProviderDef) {
	for i := range e.Providers {
		if e.Providers[i].Name == p.Name {
			e.Providers[i] = p
			return
		}
	}
	e.Providers = append(e.Providers, p)
}

// DeleteProvider removes a provider by name.
func (e *Editable) DeleteProvider(name string) {
	out := e.Providers[:0]
	for _, p := range e.Providers {
		if p.Name != name {
			out = append(out, p)
		}
	}
	e.Providers = out
}

// Provider returns a provider by name.
func (e *Editable) Provider(name string) (ProviderDef, bool) {
	for _, p := range e.Providers {
		if p.Name == name {
			return p, true
		}
	}
	return ProviderDef{}, false
}

// UpsertModel adds or replaces a model by name.
func (e *Editable) UpsertModel(m ModelDef) {
	for i := range e.Models {
		if e.Models[i].Name == m.Name {
			e.Models[i] = m
			return
		}
	}
	e.Models = append(e.Models, m)
}

// DeleteModel removes a model by name.
func (e *Editable) DeleteModel(name string) {
	out := e.Models[:0]
	for _, m := range e.Models {
		if m.Name != name {
			out = append(out, m)
		}
	}
	e.Models = out
}

// ModelsForProvider returns models that reference the given provider slot.
func (e *Editable) ModelsForProvider(provider string) []ModelDef {
	var out []ModelDef
	for _, m := range e.Models {
		for _, p := range m.Providers {
			if p == provider {
				out = append(out, m)
				break
			}
		}
	}
	return out
}

func renderKeysEnv(existing string, proxyKeys []string, keys map[string]string, deleted map[string]bool) string {
	seenProxy := false
	seen := map[string]bool{}
	var out []string
	lines := strings.Split(existing, "\n")
	// Drop trailing empty line from Split to avoid double newline churn.
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			out = append(out, line)
			continue
		}
		name, _, ok := strings.Cut(trimmed, "=")
		if !ok {
			out = append(out, line)
			continue
		}
		name = strings.TrimSpace(name)
		if deleted[name] {
			continue
		}
		if name == "PROXY_KEYS" {
			out = append(out, "PROXY_KEYS="+strings.Join(proxyKeys, ","))
			seenProxy = true
			continue
		}
		if v, exists := keys[name]; exists {
			out = append(out, name+"="+v)
			seen[name] = true
			continue
		}
		out = append(out, line)
	}
	if !seenProxy {
		out = append([]string{"PROXY_KEYS=" + strings.Join(proxyKeys, ",")}, out...)
	}
	// Append new keys in stable order.
	var missing []string
	for name := range keys {
		if !seen[name] {
			missing = append(missing, name)
		}
	}
	sort.Strings(missing)
	for _, name := range missing {
		out = append(out, name+"="+keys[name])
	}
	return strings.Join(out, "\n") + "\n"
}

func marshalProviders(providers []ProviderDef) ([]byte, error) {
	root := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	for _, p := range providers {
		val := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		addScalar(val, "adapter", p.Adapter)
		if p.BaseURL != "" {
			addScalar(val, "base_url", p.BaseURL)
		}
		if len(p.Keys) > 0 {
			addScalar(val, "keys", strings.Join(p.Keys, ", "))
		}
		if p.Ctx != nil {
			addInt(val, "ctx", *p.Ctx)
		}
		root.Content = append(root.Content,
			&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: p.Name},
			val,
		)
	}
	doc := &yaml.Node{
		Kind: yaml.DocumentNode,
		Content: []*yaml.Node{
			{Kind: yaml.MappingNode, Tag: "!!map", Content: []*yaml.Node{
				{Kind: yaml.ScalarNode, Tag: "!!str", Value: "providers"},
				root,
			}},
		},
	}
	return yaml.Marshal(doc)
}

func marshalModels(models []ModelDef) ([]byte, error) {
	root := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	for _, m := range models {
		val := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		addScalar(val, "kind", string(m.Kind))
		if m.Model != "" && m.Model != m.Name {
			addScalar(val, "model", m.Model)
		}
		if len(m.Providers) > 0 {
			addScalar(val, "providers", strings.Join(m.Providers, ", "))
		}
		addIntPtr(val, "ctx", m.Ctx)
		addIntPtr(val, "dims", m.Dims)
		addIntPtr(val, "rpm", m.RPM)
		addIntPtr(val, "rpd", m.RPD)
		addIntPtr(val, "tpm", m.TPM)
		addIntPtr(val, "tpd", m.TPD)
		addIntPtr(val, "cpm", m.CPM)
		addIntPtr(val, "cpd", m.CPD)
		addIntPtr(val, "daily-audio-sec", m.AudioSec)
		addIntPtr(val, "audio-min", m.AudioMin)
		addIntPtr(val, "max-output", m.MaxOutput)
		if m.Retries != nil {
			addInt(val, "retries", *m.Retries)
		}
		addIntPtr(val, "attempt-budget", m.Budget)
		if m.Thinking != nil {
			addBool(val, "thinking", *m.Thinking)
		}
		if m.Tools != nil {
			addBool(val, "tools", *m.Tools)
		}
		if m.Reasoning != nil {
			addBool(val, "reasoning", *m.Reasoning)
		}
		if m.Cache != nil {
			addBool(val, "cache", *m.Cache)
		}
		if m.MediaSet {
			if len(m.Media) == 0 {
				addScalar(val, "media", "")
			} else {
				addScalar(val, "media", strings.Join(m.Media, ", "))
			}
		}
		root.Content = append(root.Content,
			&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: m.Name},
			val,
		)
	}
	doc := &yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{root}}
	return yaml.Marshal(doc)
}

// writeAtomic stages each file beside its destination and replaces it only
// after the complete contents have been written and synced.
func writeAtomic(path string, content []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(content); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpPath, path)
}

func addScalar(m *yaml.Node, key, value string) {
	m.Content = append(m.Content,
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key},
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: value},
	)
}

func addInt(m *yaml.Node, key string, value int) {
	m.Content = append(m.Content,
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key},
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!int", Value: fmt.Sprintf("%d", value)},
	)
}

func addIntPtr(m *yaml.Node, key string, value *int) {
	if value != nil {
		addInt(m, key, *value)
	}
}

func addBool(m *yaml.Node, key string, value bool) {
	v := "false"
	if value {
		v = "true"
	}
	m.Content = append(m.Content,
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key},
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: v},
	)
}

// Validate checks that the editable config would be accepted by Load().
func (e *Editable) Validate() error {
	dir, err := os.MkdirTemp("", "llm-pico-config-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	clone := *e
	clone.Dir = dir
	if err := clone.Save(); err != nil {
		return err
	}
	_, err = Load(dir)
	return err
}
