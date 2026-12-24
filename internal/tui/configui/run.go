package configui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/arkan/llm-pico/internal/config"
	"github.com/arkan/llm-pico/internal/modelcatalog"
	"github.com/charmbracelet/bubbles/key"
	"github.com/charmbracelet/huh"
	charmterm "github.com/charmbracelet/x/term"
)

var (
	ErrCanceled    = errors.New("canceled")
	keyNameRE      = regexp.MustCompile("^[A-Z][A-Z0-9_]*_KEY$")
	providerNameRE = regexp.MustCompile("^[A-Za-z0-9][A-Za-z0-9._-]*$")
)

// Run opens the configuration manager. It intentionally never calls the
// proxy server startup path: this command only edits local configuration.
func Run(dir string) error {
	if dir == "" {
		dir = "."
	}
	dir = filepath.Clean(dir)
	ed, err := config.LoadEditable(dir)
	if err != nil {
		return err
	}
	clearTerminal()
	generatedClientKey := false
	if len(ed.ProxyKeys) == 0 {
		key, err := config.GenerateProxyKey()
		if err != nil {
			return err
		}
		ed.ProxyKeys = []string{key}
		generatedClientKey = true
		fmt.Fprintln(os.Stderr, "Generated initial client access key (copy it before exiting):")
		fmt.Fprintln(os.Stderr, key)
	}

	dirty := generatedClientKey
	for {
		action, err := mainMenu(ed, dirty)
		if err != nil {
			if errors.Is(err, ErrCanceled) {
				if dirty && confirm("Save unsaved configuration changes before exiting?") {
					if err := save(ed); err != nil {
						fmt.Fprintln(os.Stderr, "cannot save:", err)
						pressEnter()
					}
				}
				return nil
			}
			return err
		}

		switch action {
		case "providers":
			changed, err := providersSection(ed)
			dirty = dirty || changed
			if err != nil && !errors.Is(err, ErrCanceled) {
				fmt.Fprintln(os.Stderr, "error:", err)
				pressEnter()
			}
		case "models":
			changed, err := modelsSection(ed)
			dirty = dirty || changed
			if err != nil && !errors.Is(err, ErrCanceled) {
				fmt.Fprintln(os.Stderr, "error:", err)
				pressEnter()
			}
		case "access":
			changed, err := accessKeysSection(ed)
			dirty = dirty || changed
			if err != nil && !errors.Is(err, ErrCanceled) {
				fmt.Fprintln(os.Stderr, "error:", err)
				pressEnter()
			}
		case "save":
			if err := save(ed); err != nil {
				fmt.Fprintln(os.Stderr, "cannot save:", err)
				pressEnter()
			} else {
				dirty = false
				fmt.Fprintln(os.Stderr, "configuration saved.")
				pressEnter()
			}
		case "exit":
			if dirty {
				if confirm("Save unsaved configuration changes before exiting?") {
					if err := save(ed); err != nil {
						fmt.Fprintln(os.Stderr, "cannot save:", err)
						pressEnter()
						continue
					}
				} else if !confirm("Discard unsaved changes and exit?") {
					continue
				}
			}
			return nil
		}
	}
}

func mainMenu(ed *config.Editable, dirty bool) (string, error) {
	var choice string
	status := "All changes saved"
	if dirty {
		status = "Unsaved changes"
	}
	form := newForm(huh.NewGroup(
		huh.NewNote().
			Title("llm-pico").
			Description("Configuration Manager\nManage providers, models and access keys.\nConfiguration mode never starts the proxy server."),
		huh.NewSelect[string]().
			Title("Main Menu").
			Description(fmt.Sprintf("Config: %s  |  Providers: %d  |  Models: %d  |  %s",
				ed.Dir, len(ed.Providers), len(ed.Models), status)).
			Options(
				huh.NewOption("Providers (adapters) & API keys", "providers"),
				huh.NewOption("Models", "models"),
				huh.NewOption("Client access keys", "access"),
				huh.NewOption("Save configuration", "save"),
				huh.NewOption("Exit", "exit"),
			).
			Value(&choice),
	))
	if err := form.Run(); err != nil {
		return "", ErrCanceled
	}
	return choice, nil
}

func save(ed *config.Editable) error {
	if err := ed.Validate(); err != nil {
		return fmt.Errorf("configuration validation failed: %w", err)
	}
	return ed.Save()
}

// --- Providers and upstream API keys -----------------------------------------

func providersSection(ed *config.Editable) (bool, error) {
	changed := false
	for {
		var choice string
		options := make([]huh.Option[string], 0, len(ed.Providers)+2)
		for _, p := range ed.Providers {
			label := fmt.Sprintf("%s  [%s]  %d key(s)", p.Name, p.Adapter, len(p.Keys))
			if p.BaseURL != "" {
				label += "  " + p.BaseURL
			}
			options = append(options, huh.NewOption(label, "provider:"+p.Name))
		}
		options = append(options,
			huh.NewOption("+ Add provider", "__add__"),
			huh.NewOption("<- Back", "__back__"),
		)
		form := newForm(huh.NewGroup(
			huh.NewSelect[string]().
				Title("Providers & API Keys").
				Description("Type to search providers. Enter opens the selected adapter; keys are managed inside each provider.").
				Options(options...).
				Height(listViewportHeight()).
				Filtering(true).
				Value(&choice),
		))
		if err := form.Run(); err != nil {
			return changed, ErrCanceled
		}
		switch {
		case choice == "__back__":
			return changed, nil
		case choice == "__add__":
			didChange, err := addProvider(ed)
			changed = changed || didChange
			if err != nil && !errors.Is(err, ErrCanceled) {
				fmt.Fprintln(os.Stderr, "error:", err)
				pressEnter()
			}
		case strings.HasPrefix(choice, "provider:"):
			name := strings.TrimPrefix(choice, "provider:")
			didChange, err := providerDetail(ed, name)
			changed = changed || didChange
			if err != nil && !errors.Is(err, ErrCanceled) {
				fmt.Fprintln(os.Stderr, "error:", err)
				pressEnter()
			}
		}
	}
}

func addProvider(ed *config.Editable) (bool, error) {
	name, adapter, baseURL := "", "openai", ""
	form := newForm(huh.NewGroup(
		huh.NewInput().
			Title("Provider name").
			Description("Local slot name, e.g. openai-primary or my-gateway.").
			Value(&name).
			Validate(func(s string) error {
				s = strings.TrimSpace(s)
				if !providerNameRE.MatchString(s) {
					return fmt.Errorf("use letters, numbers, dots, underscores or hyphens")
				}
				if _, ok := ed.Provider(s); ok {
					return fmt.Errorf("provider %q already exists", s)
				}
				return nil
			}),
		huh.NewSelect[string]().
			Title("Adapter").
			Options(
				huh.NewOption("OpenAI", "openai"),
				huh.NewOption("Anthropic", "anthropic"),
				huh.NewOption("Gemini", "gemini"),
				huh.NewOption("OpenAI-compatible API", "openai-compat"),
			).
			Value(&adapter),
		huh.NewInput().
			Title("Base URL").
			Description("Optional for native adapters; required for OpenAI-compatible APIs.").
			Value(&baseURL),
	))
	if err := form.Run(); err != nil {
		return false, ErrCanceled
	}
	name, baseURL = strings.TrimSpace(name), strings.TrimSpace(baseURL)
	if adapter == "openai-compat" && baseURL == "" {
		return false, fmt.Errorf("OpenAI-compatible providers require a base URL")
	}
	// Provider creation is intentionally independent of credentials.
	ed.UpsertProvider(config.ProviderDef{Name: name, Adapter: adapter, BaseURL: baseURL})
	fmt.Fprintf(os.Stderr, "created provider %s; add its API keys from the provider screen\n", name)
	return true, nil
}

func providerDetail(ed *config.Editable, name string) (bool, error) {
	changed := false
	for {
		p, ok := ed.Provider(name)
		if !ok {
			return changed, nil
		}
		var choice string
		options := make([]huh.Option[string], 0, len(p.Keys)+5)
		for _, keyName := range p.Keys {
			options = append(options, huh.NewOption(
				fmt.Sprintf("%s  %s", keyName, maskSecret(ed.Keys[keyName])),
				"key:"+keyName,
			))
		}
		options = append(options,
			huh.NewOption("+ Add key", "__add_key__"),
			huh.NewOption("Edit provider details", "__edit__"),
			huh.NewOption("Delete provider", "__delete__"),
			huh.NewOption("<- Back", "__back__"),
		)
		form := newForm(huh.NewGroup(
			huh.NewNote().
				Title(p.Name).
				Description(fmt.Sprintf("Adapter: %s\nBase URL: %s\nLinked API keys: %d",
					p.Adapter, valueOr(p.BaseURL, "(adapter default)"), len(p.Keys))),
			huh.NewSelect[string]().
				Title("Provider API keys").
				Description("Type to search API keys. Enter opens a key to replace or unlink; add as many as you need.").
				Options(options...).
				Height(listViewportHeight()).
				Filtering(true).
				Value(&choice),
		))
		if err := form.Run(); err != nil {
			return changed, ErrCanceled
		}
		switch {
		case choice == "__back__":
			return changed, nil
		case choice == "__add_key__":
			didChange, err := addProviderKey(ed, name)
			changed = changed || didChange
			if err != nil && !errors.Is(err, ErrCanceled) {
				fmt.Fprintln(os.Stderr, "error:", err)
				pressEnter()
			}
		case choice == "__edit__":
			didChange, err := editProvider(ed, name)
			changed = changed || didChange
			if err != nil && !errors.Is(err, ErrCanceled) {
				fmt.Fprintln(os.Stderr, "error:", err)
				pressEnter()
			}
		case choice == "__delete__":
			if confirm(fmt.Sprintf("Delete provider %q and unlink its models?", name)) {
				ed.DeleteProviderAndUnlink(name)
				return true, nil
			}
		case strings.HasPrefix(choice, "key:"):
			didChange, err := providerKeyDetail(ed, name, strings.TrimPrefix(choice, "key:"))
			changed = changed || didChange
			if err != nil && !errors.Is(err, ErrCanceled) {
				fmt.Fprintln(os.Stderr, "error:", err)
				pressEnter()
			}
		}
	}
}

func addProviderKey(ed *config.Editable, provider string) (bool, error) {
	p, ok := ed.Provider(provider)
	if !ok {
		return false, fmt.Errorf("provider %q not found", provider)
	}
	keyName := defaultKeyName(provider, len(p.Keys)+1)
	keyValue := ""
	form := newForm(huh.NewGroup(
		huh.NewInput().
			Title("Key reference").
			Description("Environment variable name stored in keys.env.").
			Value(&keyName).
			Validate(func(s string) error {
				s = strings.TrimSpace(s)
				if !keyNameRE.MatchString(s) {
					return fmt.Errorf("key reference must be uppercase and end in _KEY")
				}
				if _, exists := ed.Keys[s]; exists {
					return fmt.Errorf("key reference %q already exists", s)
				}
				return nil
			}),
		huh.NewInput().
			Title("API key value").
			Description("Paste the upstream provider key; it is hidden while typing.").
			EchoMode(huh.EchoModePassword).
			Value(&keyValue).
			Validate(func(s string) error {
				if strings.TrimSpace(s) == "" {
					return fmt.Errorf("API key value is required")
				}
				return nil
			}),
	))
	if err := form.Run(); err != nil {
		return false, ErrCanceled
	}
	keyName = strings.TrimSpace(keyName)
	ed.SetKey(keyName, strings.TrimSpace(keyValue))
	p.Keys = append(p.Keys, keyName)
	ed.UpsertProvider(p)
	fmt.Fprintf(os.Stderr, "added %s to %s\n", keyName, provider)
	return true, nil
}

func providerKeyDetail(ed *config.Editable, provider, keyName string) (bool, error) {
	p, ok := ed.Provider(provider)
	if !ok {
		return false, fmt.Errorf("provider %q not found", provider)
	}
	value, ok := ed.Keys[keyName]
	if !ok {
		return false, fmt.Errorf("key %q not found", keyName)
	}
	var action string
	form := newForm(huh.NewGroup(
		huh.NewNote().Title(keyName).Description("Current value: "+maskSecret(value)),
		huh.NewSelect[string]().
			Title("Key actions").
			Options(
				huh.NewOption("Replace key value", "replace"),
				huh.NewOption("Unlink / remove key", "remove"),
				huh.NewOption("<- Back", "back"),
			).
			Value(&action),
	))
	if err := form.Run(); err != nil {
		return false, ErrCanceled
	}
	switch action {
	case "replace":
		newValue := ""
		input := newForm(huh.NewGroup(
			huh.NewInput().
				Title("New API key value").
				EchoMode(huh.EchoModePassword).
				Value(&newValue).
				Validate(func(s string) error {
					if strings.TrimSpace(s) == "" {
						return fmt.Errorf("API key value is required")
					}
					return nil
				}),
		))
		if err := input.Run(); err != nil {
			return false, ErrCanceled
		}
		ed.SetKey(keyName, strings.TrimSpace(newValue))
		return true, nil
	case "remove":
		if !confirm(fmt.Sprintf("Remove %s from %s?", keyName, provider)) {
			return false, nil
		}
		kept := make([]string, 0, len(p.Keys))
		for _, existing := range p.Keys {
			if existing != keyName {
				kept = append(kept, existing)
			}
		}
		p.Keys = kept
		ed.UpsertProvider(p)
		ed.RemoveKeyIfUnreferenced(keyName)
		return true, nil
	}
	return false, nil
}

func editProvider(ed *config.Editable, name string) (bool, error) {
	p, ok := ed.Provider(name)
	if !ok {
		return false, fmt.Errorf("provider %q not found", name)
	}
	newName, adapter, baseURL := p.Name, p.Adapter, p.BaseURL
	form := newForm(huh.NewGroup(
		huh.NewInput().
			Title("Provider name").
			Value(&newName).
			Validate(func(s string) error {
				s = strings.TrimSpace(s)
				if !providerNameRE.MatchString(s) {
					return fmt.Errorf("invalid provider name")
				}
				if s != name {
					if _, exists := ed.Provider(s); exists {
						return fmt.Errorf("provider %q already exists", s)
					}
				}
				return nil
			}),
		huh.NewSelect[string]().
			Title("Adapter").
			Options(
				huh.NewOption("OpenAI", "openai"),
				huh.NewOption("Anthropic", "anthropic"),
				huh.NewOption("Gemini", "gemini"),
				huh.NewOption("OpenAI-compatible API", "openai-compat"),
			).
			Value(&adapter),
		huh.NewInput().Title("Base URL").Value(&baseURL),
	))
	if err := form.Run(); err != nil {
		return false, ErrCanceled
	}
	newName, baseURL = strings.TrimSpace(newName), strings.TrimSpace(baseURL)
	if adapter == "openai-compat" && baseURL == "" {
		return false, fmt.Errorf("OpenAI-compatible providers require a base URL")
	}
	if newName == name && adapter == p.Adapter && baseURL == p.BaseURL {
		return false, nil
	}
	p.Name, p.Adapter, p.BaseURL = newName, adapter, baseURL
	if newName != name {
		ed.DeleteProvider(name)
		for i := range ed.Models {
			for j := range ed.Models[i].Providers {
				if ed.Models[i].Providers[j] == name {
					ed.Models[i].Providers[j] = newName
				}
			}
		}
	}
	ed.UpsertProvider(p)
	return true, nil
}

// --- Models and local capability suggestions --------------------------------

func modelsSection(ed *config.Editable) (bool, error) {
	changed := false
	for {
		var choice string
		options := make([]huh.Option[string], 0, len(ed.Providers)+2)
		for _, p := range ed.Providers {
			options = append(options, huh.NewOption(
				fmt.Sprintf("%s  [%s]  %d key(s)", p.Name, p.Adapter, len(p.Keys)),
				"discover:"+p.Name,
			))
		}
		options = append(options,
			huh.NewOption("Manage configured models", "__manage__"),
			huh.NewOption("<- Back", "__back__"),
		)
		form := newForm(huh.NewGroup(
			huh.NewNote().
				Title("Models").
				Description("Choose a provider to fetch its /models catalog. Capability labels are local suggestions."),
			huh.NewSelect[string]().Title("Provider").
				Description("Type to search providers; Enter opens the selected provider.").
				Options(options...).
				Height(listViewportHeight()).
				Filtering(true).Value(&choice),
		))
		if err := form.Run(); err != nil {
			return changed, ErrCanceled
		}
		switch {
		case choice == "__back__":
			return changed, nil
		case choice == "__manage__":
			didChange, err := manageModels(ed)
			changed = changed || didChange
			if err != nil && !errors.Is(err, ErrCanceled) {
				fmt.Fprintln(os.Stderr, "error:", err)
				pressEnter()
			}
		case strings.HasPrefix(choice, "discover:"):
			name := strings.TrimPrefix(choice, "discover:")
			p, ok := ed.Provider(name)
			if !ok {
				continue
			}
			didChange, err := discoverAndConfigure(ed, p)
			changed = changed || didChange
			if err != nil && !errors.Is(err, ErrCanceled) {
				fmt.Fprintln(os.Stderr, "error:", err)
				pressEnter()
			}
		}
	}
}

func discoverAndConfigure(ed *config.Editable, p config.ProviderDef) (bool, error) {
	if len(p.Keys) == 0 {
		fmt.Fprintf(os.Stderr, "%s has no API keys. Add one under Providers & API Keys first.\n", p.Name)
		pressEnter()
		return false, nil
	}
	var ids []string
	var lastErr error
	for _, ref := range p.Keys {
		key := ed.Keys[ref]
		if key == "" {
			continue
		}
		ids, lastErr = modelcatalog.List(context.Background(), p.Adapter, p.BaseURL, key)
		if lastErr == nil {
			break
		}
	}
	if len(ids) == 0 {
		if lastErr == nil {
			lastErr = fmt.Errorf("no models returned")
		}
		fmt.Fprintln(os.Stderr, "model discovery failed:", lastErr)
		if confirm("Enter a model ID manually instead?") {
			return addModelManually(ed, p)
		}
		pressEnter()
		return false, nil
	}
	var selected []string
	options := make([]huh.Option[string], 0, len(ids))
	for _, id := range ids {
		c := modelcatalog.Classify(id)
		label := id + "  [" + c.Summary() + "]"
		if modelConfiguredForProvider(ed, id, p.Name) {
			label += "  [configured — select to edit]"
		}
		options = append(options, huh.NewOption(label, id))
	}
	const customModelOption = "__llm_pico_add_unlisted_model__"
	options = append(options, huh.NewOption("+ Add unlisted model (custom ID)", customModelOption))
	form := newCatalogForm(huh.NewGroup(
		huh.NewMultiSelect[string]().
			Title("Models from " + p.Name).
			Description("Type to filter; Enter leaves search. Space toggles selection; Enter confirms. Esc goes back. Ctrl+U clears the filter. Models marked [configured] can be selected again to edit their settings.").
			Options(options...).
			Height(listViewportHeight()).
			Filtering(true).
			Limit(50).
			Value(&selected),
	))
	if err := form.Run(); err != nil {
		return false, ErrCanceled
	}
	changed := false
	for _, id := range selected {
		if id == customModelOption {
			didChange, err := addModelManually(ed, p)
			if err != nil {
				if errors.Is(err, ErrCanceled) {
					continue
				}
				return changed, err
			}
			changed = changed || didChange
			continue
		}
		if err := configureModel(ed, p, id); err != nil {
			if errors.Is(err, ErrCanceled) {
				continue
			}
			return changed, err
		}
		changed = true
	}
	return changed, nil
}

func addModelManually(ed *config.Editable, p config.ProviderDef) (bool, error) {
	id := ""
	form := newForm(huh.NewGroup(
		huh.NewInput().
			Title("Upstream model ID").
			Description("Enter the exact model identifier accepted by this provider.").
			Value(&id).
			Validate(func(s string) error {
				if strings.TrimSpace(s) == "" {
					return fmt.Errorf("model ID is required")
				}
				return nil
			}),
	))
	if err := form.Run(); err != nil {
		return false, ErrCanceled
	}
	if err := configureModel(ed, p, strings.TrimSpace(id)); err != nil {
		return false, err
	}
	return true, nil
}

func configureModel(ed *config.Editable, p config.ProviderDef, upstreamID string) error {
	classification := modelcatalog.Classify(upstreamID)
	name, kind := upstreamID, string(classification.Kind)
	if kind == "" {
		kind = string(config.KindChat)
	}
	m := config.ModelDef{Name: name, Kind: config.Kind(kind)}
	found := false
	oldName := ""
	for _, existing := range ed.Models {
		if existing.Name == upstreamID || (existing.Model != "" && existing.Model == upstreamID) {
			m = existing
			oldName = existing.Name
			name = existing.Name
			kind = string(existing.Kind)
			found = true
			break
		}
	}
	oldKind := m.Kind
	form := newForm(huh.NewGroup(
		huh.NewInput().
			Title("Model name (caller-facing)").
			Description("Upstream ID: "+upstreamID+"\nThe name your applications send to llm-pico.").
			Value(&name).
			Validate(func(s string) error {
				if strings.TrimSpace(s) == "" {
					return fmt.Errorf("caller-facing name is required")
				}
				return nil
			}),
		huh.NewSelect[string]().
			Title("Operation type").
			Description("Chat capabilities are configured separately below.").
			Options(
				huh.NewOption("Chat / completions", "chat"),
				huh.NewOption("Embeddings", "embeddings"),
				huh.NewOption("Text-to-speech (TTS)", "tts"),
				huh.NewOption("Speech-to-text (STT)", "stt"),
			).
			Value(&kind),
	))
	if err := form.Run(); err != nil {
		return ErrCanceled
	}
	name = strings.TrimSpace(name)
	m.Name = name
	m.Model = ""
	if name != upstreamID {
		m.Model = upstreamID
	}
	m.Kind = config.Kind(kind)
	if !contains(m.Providers, p.Name) {
		m.Providers = append(m.Providers, p.Name)
	}
	if found && oldKind != m.Kind {
		clearKindSpecificSettings(&m)
	}
	if m.Kind != config.KindChat {
		clearChatCapabilities(&m)
	} else {
		vision, audio, video := classification.Vision, classification.AudioInput, classification.Video
		tools, reasoning, thinking := false, classification.Reasoning, classification.Thinking
		if found {
			if m.MediaSet {
				vision = containsFold(m.Media, "image") || containsFold(m.Media, "images")
				audio = containsFold(m.Media, "audio")
				video = containsFold(m.Media, "video")
			} else {
				// An omitted media list means the old runtime default: allow
				// every media type the selected adapter can translate.
				vision, audio, video = true, true, true
			}
			if m.Tools != nil {
				tools = *m.Tools
			} else {
				tools = true
			}
			if m.Reasoning != nil {
				reasoning = *m.Reasoning
			} else {
				reasoning = true
			}
			if m.Thinking != nil {
				thinking = *m.Thinking
			} else {
				thinking = false
			}
		}
		selectedCapabilities := make([]string, 0, 6)
		capabilityOptions := []huh.Option[string]{
			huh.NewOption("Vision / image input", "image").Selected(vision),
			huh.NewOption("Audio input", "audio").Selected(audio),
			huh.NewOption("Video input", "video").Selected(video),
			huh.NewOption("Tool calling", "tools").Selected(tools),
			huh.NewOption("Reasoning", "reasoning").Selected(reasoning),
			huh.NewOption("Thinking controls", "thinking").Selected(thinking),
		}
		caps := newForm(huh.NewGroup(
			huh.NewNote().
				Title("Capabilities: "+name).
				Description("Checkboxes are preselected from local model-name patterns. Space toggles; Enter confirms. Review every suggestion."),
			huh.NewMultiSelect[string]().
				Title("Supported capabilities").
				Options(capabilityOptions...).
				Limit(len(capabilityOptions)).
				Value(&selectedCapabilities),
		))
		if err := caps.Run(); err != nil {
			return ErrCanceled
		}
		m.MediaSet = true
		m.Media = nil
		if vision {
			m.Media = append(m.Media, "image")
		}
		if audio {
			m.Media = append(m.Media, "audio")
		}
		if video {
			m.Media = append(m.Media, "video")
		}
		m.Tools, m.Reasoning, m.Thinking = &tools, &reasoning, &thinking
	}
	if err := modelLimitsForm(&m); err != nil {
		return err
	}
	if oldName != "" && oldName != m.Name {
		ed.DeleteModel(oldName)
	}
	ed.UpsertModel(m)
	fmt.Fprintf(os.Stderr, "configured %s -> %s\n", m.Name, p.Name)
	return nil
}

func modelLimitsForm(m *config.ModelDef) error {
	ctx, dims := limitInput(m.Ctx), limitInput(m.Dims)
	rpm, rpd := limitInput(m.RPM), limitInput(m.RPD)
	tpm, tpd := limitInput(m.TPM), limitInput(m.TPD)
	cpm, cpd := limitInput(m.CPM), limitInput(m.CPD)
	audioSec, audioMin := limitInput(m.AudioSec), limitInput(m.AudioMin)
	maxOutput := limitInput(m.MaxOutput)
	fields := []huh.Field{
		huh.NewNote().
			Title("Limits: " + m.Name).
			Description("Rate limits use 0 for unlimited. Context, dimensions and output limits use 0 for unset."),
	}
	switch m.Kind {
	case config.KindChat:
		fields = append(fields,
			huh.NewInput().Title("Context window (ctx)").Value(&ctx).Validate(validZeroOrPositiveInt),
			huh.NewInput().Title("Requests per minute (rpm)").Value(&rpm).Validate(validZeroOrPositiveInt),
			huh.NewInput().Title("Requests per day (rpd)").Value(&rpd).Validate(validZeroOrPositiveInt),
			huh.NewInput().Title("Tokens per minute (tpm)").Value(&tpm).Validate(validZeroOrPositiveInt),
			huh.NewInput().Title("Tokens per day (tpd)").Value(&tpd).Validate(validZeroOrPositiveInt),
			huh.NewInput().Title("Maximum output tokens (max-output)").Value(&maxOutput).Validate(validZeroOrPositiveInt),
		)
	case config.KindEmbeddings:
		fields = append(fields,
			huh.NewInput().Title("Embedding dimensions (dims)").Value(&dims).Validate(validZeroOrPositiveInt),
			huh.NewInput().Title("Requests per minute (rpm)").Value(&rpm).Validate(validZeroOrPositiveInt),
			huh.NewInput().Title("Requests per day (rpd)").Value(&rpd).Validate(validZeroOrPositiveInt),
			huh.NewInput().Title("Tokens per minute (tpm)").Value(&tpm).Validate(validZeroOrPositiveInt),
			huh.NewInput().Title("Tokens per day (tpd)").Value(&tpd).Validate(validZeroOrPositiveInt),
		)
	case config.KindTTS:
		fields = append(fields,
			huh.NewInput().Title("Requests per minute (rpm)").Value(&rpm).Validate(validZeroOrPositiveInt),
			huh.NewInput().Title("Requests per day (rpd)").Value(&rpd).Validate(validZeroOrPositiveInt),
			huh.NewInput().Title("Characters per minute (cpm)").Value(&cpm).Validate(validZeroOrPositiveInt),
			huh.NewInput().Title("Characters per day (cpd)").Value(&cpd).Validate(validZeroOrPositiveInt),
			huh.NewInput().Title("Audio seconds per day").Value(&audioSec).Validate(validZeroOrPositiveInt),
		)
	case config.KindSTT:
		fields = append(fields,
			huh.NewInput().Title("Requests per minute (rpm)").Value(&rpm).Validate(validZeroOrPositiveInt),
			huh.NewInput().Title("Requests per day (rpd)").Value(&rpd).Validate(validZeroOrPositiveInt),
			huh.NewInput().Title("Audio seconds per day").Value(&audioSec).Validate(validZeroOrPositiveInt),
			huh.NewInput().Title("Audio minutes per day").Value(&audioMin).Validate(validZeroOrPositiveInt),
		)
	}
	form := newForm(huh.NewGroup(fields...))
	if err := form.Run(); err != nil {
		return ErrCanceled
	}
	var err error
	if m.Ctx, err = parseZeroAsUnset(ctx); err != nil {
		return err
	}
	if m.Dims, err = parseZeroAsUnset(dims); err != nil {
		return err
	}
	if m.RPM, err = parseZeroAsUnset(rpm); err != nil {
		return err
	}
	if m.RPD, err = parseZeroAsUnset(rpd); err != nil {
		return err
	}
	if m.TPM, err = parseZeroAsUnset(tpm); err != nil {
		return err
	}
	if m.TPD, err = parseZeroAsUnset(tpd); err != nil {
		return err
	}
	if m.CPM, err = parseZeroAsUnset(cpm); err != nil {
		return err
	}
	if m.CPD, err = parseZeroAsUnset(cpd); err != nil {
		return err
	}
	if m.AudioSec, err = parseZeroAsUnset(audioSec); err != nil {
		return err
	}
	if m.AudioMin, err = parseZeroAsUnset(audioMin); err != nil {
		return err
	}
	if m.MaxOutput, err = parseZeroAsUnset(maxOutput); err != nil {
		return err
	}
	return nil
}

func manageModels(ed *config.Editable) (bool, error) {
	if len(ed.Models) == 0 {
		fmt.Fprintln(os.Stderr, "No models are configured yet.")
		pressEnter()
		return false, nil
	}
	changed := false
	for {
		var choice string
		options := make([]huh.Option[string], 0, len(ed.Models)+1)
		for _, m := range ed.Models {
			options = append(options, huh.NewOption(
				fmt.Sprintf("%s  [%s]  providers: %s", m.Name, m.Kind, strings.Join(m.Providers, ", ")),
				"model:"+m.Name,
			))
		}
		options = append(options, huh.NewOption("<- Back", "__back__"))
		form := newForm(huh.NewGroup(
			huh.NewSelect[string]().
				Title("Configured models").
				Description("Type to search configured models.").
				Options(options...).
				Height(listViewportHeight()).
				Filtering(true).
				Value(&choice),
		))
		if err := form.Run(); err != nil {
			return changed, ErrCanceled
		}
		if choice == "__back__" {
			return changed, nil
		}
		if !strings.HasPrefix(choice, "model:") {
			continue
		}
		name := strings.TrimPrefix(choice, "model:")
		var action string
		actionForm := newForm(huh.NewGroup(
			huh.NewSelect[string]().
				Title("Model: "+name).
				Options(
					huh.NewOption("Edit model settings", "edit"),
					huh.NewOption("Delete model", "delete"),
					huh.NewOption("<- Back", "back"),
				).
				Value(&action),
		))
		if err := actionForm.Run(); err != nil {
			return changed, ErrCanceled
		}
		switch action {
		case "edit":
			m, ok := ed.ModelDef(name)
			if !ok || len(m.Providers) == 0 {
				continue
			}
			p, ok := ed.Provider(m.Providers[0])
			if !ok {
				continue
			}
			upstream := m.Model
			if upstream == "" {
				upstream = m.Name
			}
			if err := configureModel(ed, p, upstream); err != nil {
				if errors.Is(err, ErrCanceled) {
					continue
				}
				return changed, err
			}
			changed = true
		case "delete":
			if confirm("Delete model " + name + "?") {
				ed.DeleteModel(name)
				changed = true
			}
		}
	}
}

// --- Client access keys (PROXY_KEYS) -----------------------------------------

func accessKeysSection(ed *config.Editable) (bool, error) {
	changed := false
	for {
		var choice string
		options := make([]huh.Option[string], 0, len(ed.ProxyKeys)+3)
		for i, key := range ed.ProxyKeys {
			options = append(options, huh.NewOption(
				fmt.Sprintf("Client key %d  %s", i+1, maskSecret(key)),
				fmt.Sprintf("key:%d", i),
			))
		}
		options = append(options,
			huh.NewOption("+ Generate new client key", "__generate__"),
			huh.NewOption("+ Add existing client key", "__add__"),
			huh.NewOption("<- Back", "__back__"),
		)
		form := newForm(huh.NewGroup(
			huh.NewNote().
				Title("Client Access Keys").
				Description("These are PROXY_KEYS: credentials used by applications calling llm-pico. They are separate from upstream provider API keys."),
			huh.NewSelect[string]().Title("Access keys").Options(options...).Height(listViewportHeight()).Value(&choice),
		))
		if err := form.Run(); err != nil {
			return changed, ErrCanceled
		}
		switch {
		case choice == "__back__":
			return changed, nil
		case choice == "__generate__":
			key, err := config.GenerateProxyKey()
			if err != nil {
				return changed, err
			}
			ed.ProxyKeys = append(ed.ProxyKeys, key)
			fmt.Fprintln(os.Stderr, "Generated client key. Copy it now; it will not be shown in full again:")
			fmt.Fprintln(os.Stderr, key)
			changed = true
			pressEnter()
		case choice == "__add__":
			value := ""
			input := newForm(huh.NewGroup(
				huh.NewInput().Title("Client access key").EchoMode(huh.EchoModePassword).Value(&value).
					Validate(func(s string) error {
						if strings.TrimSpace(s) == "" {
							return fmt.Errorf("key is required")
						}
						return nil
					}),
			))
			if err := input.Run(); err != nil {
				return changed, ErrCanceled
			}
			value = strings.TrimSpace(value)
			if contains(ed.ProxyKeys, value) {
				fmt.Fprintln(os.Stderr, "That client key is already configured.")
				pressEnter()
				continue
			}
			ed.ProxyKeys = append(ed.ProxyKeys, value)
			changed = true
		case strings.HasPrefix(choice, "key:"):
			i, err := strconv.Atoi(strings.TrimPrefix(choice, "key:"))
			if err != nil || i < 0 || i >= len(ed.ProxyKeys) {
				continue
			}
			if confirm(fmt.Sprintf("Remove client key %d?", i+1)) {
				ed.ProxyKeys = append(ed.ProxyKeys[:i], ed.ProxyKeys[i+1:]...)
				changed = true
			}
		}
	}
}

// --- Helpers -----------------------------------------------------------------

// newForm applies the TUI-wide navigation and search key bindings.
// Escape always leaves the current screen; Ctrl+C remains an emergency exit.
func newForm(groups ...*huh.Group) *huh.Form {
	return huh.NewForm(groups...).WithKeyMap(configKeyMap())
}

// newCatalogForm makes Enter leave the initial live-filter mode before it
// confirms the multi-selection. This keeps the catalog's type-to-filter UX
// while reserving Escape for navigation back to the provider list.
func newCatalogForm(groups ...*huh.Group) *huh.Form {
	keymap := configKeyMap()
	keymap.MultiSelect.SetFilter = key.NewBinding(
		key.WithKeys("enter"),
		key.WithHelp("enter", "finish search"),
	)
	return huh.NewForm(groups...).WithKeyMap(keymap)
}

func configKeyMap() *huh.KeyMap {
	keymap := huh.NewDefaultKeyMap()
	keymap.Quit = key.NewBinding(
		key.WithKeys("esc", "ctrl+c"),
		key.WithHelp("esc", "back"),
	)
	keymap.Select.ClearFilter = key.NewBinding(
		key.WithKeys("ctrl+u"),
		key.WithHelp("ctrl+u", "clear filter"),
		key.WithDisabled(),
	)
	keymap.MultiSelect.ClearFilter = key.NewBinding(
		key.WithKeys("ctrl+u"),
		key.WithHelp("ctrl+u", "clear filter"),
		key.WithDisabled(),
	)
	return keymap
}

// listViewportHeight reserves space for titles, descriptions, help and
// terminal margins, then caps the visible list. Huh also receives terminal
// resize events and clips the form when the window becomes smaller.
func listViewportHeight() int {
	_, rows, err := charmterm.GetSize(os.Stderr.Fd())
	if err != nil || rows <= 0 {
		_, rows, err = charmterm.GetSize(os.Stdout.Fd())
	}
	if err != nil || rows <= 0 {
		rows = 24
	}
	return listViewportHeightForRows(rows)
}

func listViewportHeightForRows(rows int) int {
	if rows <= 0 {
		rows = 24
	}
	height := rows - 8
	if height < 2 {
		height = 2
	}
	if height > 24 {
		height = 24
	}
	return height
}

// clearTerminal clears the display once before the first TUI view. It uses
// ANSI control sequences rather than starting a platform-specific shell command.
func clearTerminal() {
	_, _ = fmt.Fprint(os.Stdout, "\033[2J\033[H")
}

func defaultKeyName(provider string, number int) string {
	name := strings.ToUpper(provider)
	name = strings.NewReplacer("-", "_", ".", "_", "/", "_", " ", "_").Replace(name)
	suffix := ""
	if number > 1 {
		suffix = fmt.Sprintf("_%d", number)
	}
	return name + suffix + "_KEY"
}

func clearChatCapabilities(m *config.ModelDef) {
	m.Media, m.MediaSet = nil, false
	m.Tools, m.Reasoning, m.Thinking = nil, nil, nil
}

func clearKindSpecificSettings(m *config.ModelDef) {
	m.Dims = nil
	m.RPM, m.RPD, m.TPM, m.TPD = nil, nil, nil, nil
	m.CPM, m.CPD, m.AudioSec, m.AudioMin = nil, nil, nil, nil
	m.MaxOutput = nil
	clearChatCapabilities(m)
}

func limitInput(v *int) string {
	if v == nil {
		return "0"
	}
	return strconv.Itoa(*v)
}

func parseZeroAsUnset(s string) (*int, error) {
	s = strings.TrimSpace(s)
	if s == "" || s == "0" {
		return nil, nil
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return nil, fmt.Errorf("invalid integer %q", s)
	}
	if n < 0 {
		return nil, fmt.Errorf("value cannot be negative")
	}
	return &n, nil
}

func validZeroOrPositiveInt(s string) error {
	_, err := parseZeroAsUnset(s)
	return err
}

func maskSecret(value string) string {
	if value == "" {
		return "(missing)"
	}
	if len(value) <= 4 {
		return "••••"
	}
	return "••••••••" + value[len(value)-4:]
}

func modelConfiguredForProvider(ed *config.Editable, upstreamID, provider string) bool {
	for _, model := range ed.Models {
		if (model.Name == upstreamID || model.Model == upstreamID) && contains(model.Providers, provider) {
			return true
		}
	}
	return false
}

func contains(items []string, value string) bool {
	for _, item := range items {
		if item == value {
			return true
		}
	}
	return false
}

func containsFold(items []string, value string) bool {
	for _, item := range items {
		if strings.EqualFold(item, value) {
			return true
		}
	}
	return false
}

func valueOr(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}

func confirm(question string) bool {
	var answer bool
	form := newForm(huh.NewGroup(huh.NewConfirm().Title(question).Value(&answer)))
	if err := form.Run(); err != nil {
		return false
	}
	return answer
}

func pressEnter() {
	fmt.Fprint(os.Stderr, "Press enter to continue...")
	var buf [1]byte
	_, _ = os.Stdin.Read(buf[:])
}
