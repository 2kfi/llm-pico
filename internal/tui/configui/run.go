package configui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/arkan/llm-pico/internal/config"
	"github.com/arkan/llm-pico/internal/modelcatalog"
	"github.com/charmbracelet/huh"
)

var ErrCanceled = errors.New("canceled")

// Run opens the interactive config editor for dir.
func Run(dir string) error {
	ed, err := config.LoadEditable(dir)
	if err != nil {
		return err
	}
	if len(ed.ProxyKeys) == 0 {
		k, err := config.GenerateProxyKey()
		if err != nil {
			return err
		}
		ed.ProxyKeys = []string{k}
		fmt.Fprintln(os.Stderr, "no PROXY_KEYS found; generated one:", k)
	}
	for {
		action, err := mainMenu(ed)
		if err != nil {
			if errors.Is(err, ErrCanceled) {
				return nil
			}
			return err
		}
		switch action.kind {
		case "quit":
			return nil
		case "add-provider":
			if err := addProvider(ed); err != nil && !errors.Is(err, ErrCanceled) {
				return err
			}
		case "provider":
			if err := providerMenu(ed, action.name); err != nil && !errors.Is(err, ErrCanceled) {
				return err
			}
		}
	}
}

type menuAction struct {
	kind string
	name string
}

func mainMenu(ed *config.Editable) (menuAction, error) {
	var choice string
	options := []huh.Option[string]{
		huh.NewOption("+ Add provider", "__add__"),
	}
	for _, p := range ed.Providers {
		label := fmt.Sprintf("%s  (%s)", p.Name, p.Adapter)
		if p.BaseURL != "" {
			label += "  " + p.BaseURL
		}
		options = append(options, huh.NewOption(label, "p:"+p.Name))
	}
	options = append(options, huh.NewOption("Save & quit", "__quit__"))

	form := huh.NewForm(huh.NewGroup(
		huh.NewSelect[string]().
			Title("llm-pico config").
			Description(fmt.Sprintf("Config dir: %s   Providers: %d   Models: %d", ed.Dir, len(ed.Providers), len(ed.Models))).
			Options(options...).
			Value(&choice),
	))
	if err := form.Run(); err != nil {
		return menuAction{}, ErrCanceled
	}
	switch choice {
	case "__add__":
		return menuAction{kind: "add-provider"}, nil
	case "__quit__":
		if err := ed.Validate(); err != nil {
			if !confirm(fmt.Sprintf("Config has errors:\n%v\n\nSave anyway?", err)) {
				return mainMenu(ed)
			}
		}
		if err := ed.Save(); err != nil {
			return menuAction{}, err
		}
		fmt.Fprintln(os.Stderr, "saved. send SIGHUP to a running llm-pico to reload, or restart it.")
		return menuAction{kind: "quit"}, nil
	default:
		if strings.HasPrefix(choice, "p:") {
			return menuAction{kind: "provider", name: strings.TrimPrefix(choice, "p:")}, nil
		}
	}
	return menuAction{kind: "quit"}, nil
}

func addProvider(ed *config.Editable) error {
	name := ""
	adapter := "openai"
	baseURL := ""
	keyName := ""
	keyValue := ""

	form := huh.NewForm(huh.NewGroup(
		huh.NewInput().Title("Provider name").Description("Slot name used in models.yaml (e.g. openai-1, my-relay)").Value(&name).
			Validate(func(s string) error {
				s = strings.TrimSpace(s)
				if s == "" {
					return fmt.Errorf("name is required")
				}
				if strings.ContainsAny(s, " \t") {
					return fmt.Errorf("name must not contain spaces")
				}
				return nil
			}),
		huh.NewSelect[string]().Title("Adapter type").Options(
			huh.NewOption("openai", "openai"),
			huh.NewOption("anthropic", "anthropic"),
			huh.NewOption("gemini", "gemini"),
			huh.NewOption("openai-compat (any OpenAI-compatible endpoint)", "openai-compat"),
		).Value(&adapter),
		huh.NewInput().Title("Base URL").Description("Optional for openai/anthropic/gemini; required for openai-compat").Value(&baseURL),
		huh.NewInput().Title("Key name").Description("Env key name in keys.env (e.g. OPENAI_1_KEY)").Value(&keyName),
		huh.NewInput().Title("Key value").Description("The upstream API key value (stored in keys.env)").EchoMode(huh.EchoModePassword).Value(&keyValue),
	))
	if err := form.Run(); err != nil {
		return ErrCanceled
	}
	name = strings.TrimSpace(name)
	adapter = strings.TrimSpace(adapter)
	baseURL = strings.TrimSpace(baseURL)
	keyName = strings.TrimSpace(keyName)
	if keyName == "" {
		keyName = defaultKeyName(name)
	}
	keyValue = strings.TrimSpace(keyValue)

	if adapter == "openai-compat" && baseURL == "" {
		return fmt.Errorf("openai-compat requires a base URL")
	}
	if _, exists := ed.Provider(name); exists {
		return fmt.Errorf("provider %q already exists", name)
	}
	if keyValue == "" {
		return fmt.Errorf("key value is required for a new provider")
	}

	ed.UpsertProvider(config.ProviderDef{Name: name, Adapter: adapter, BaseURL: baseURL, Keys: []string{keyName}})
	ed.SetKey(keyName, keyValue)
	fmt.Fprintf(os.Stderr, "added provider %s\n", name)
	return nil
}

func defaultKeyName(providerName string) string {
	s := strings.ToUpper(providerName)
	s = strings.NewReplacer("-", "_", ".", "_", "/", "_", " ", "_").Replace(s)
	if !strings.HasSuffix(s, "_KEY") {
		s += "_KEY"
	}
	return s
}

func providerMenu(ed *config.Editable, name string) error {
	for {
		p, ok := ed.Provider(name)
		if !ok {
			return nil
		}
		models := ed.ModelsForProvider(name)
		var choice string
		options := []huh.Option[string]{
			huh.NewOption("Load models from /models endpoint (pick & add)", "fetch"),
			huh.NewOption("Add model manually", "manual"),
			huh.NewOption(fmt.Sprintf("View/edit models for this provider (%d)", len(models)), "models"),
			huh.NewOption("Edit provider", "edit"),
			huh.NewOption("Delete provider", "delete"),
			huh.NewOption("Back", "back"),
		}
		desc := fmt.Sprintf("adapter=%s  base=%s  keys=%s", p.Adapter, valueOr(p.BaseURL, "(default)"), strings.Join(p.Keys, ", "))
		form := huh.NewForm(huh.NewGroup(
			huh.NewSelect[string]().Title("Provider: "+p.Name).Description(desc).Options(options...).Value(&choice),
		))
		if err := form.Run(); err != nil {
			return ErrCanceled
		}
		switch choice {
		case "fetch":
			if err := fetchAndAddModels(ed, p); err != nil && !errors.Is(err, ErrCanceled) {
				fmt.Fprintln(os.Stderr, "error:", err)
				pressEnter()
			}
		case "manual":
			if err := addModelManual(ed, p); err != nil && !errors.Is(err, ErrCanceled) {
				fmt.Fprintln(os.Stderr, "error:", err)
				pressEnter()
			}
		case "models":
			if err := modelsMenu(ed, p); err != nil && !errors.Is(err, ErrCanceled) {
				return err
			}
		case "edit":
			if err := editProvider(ed, name); err != nil && !errors.Is(err, ErrCanceled) {
				fmt.Fprintln(os.Stderr, "error:", err)
				pressEnter()
			}
		case "delete":
			if confirm(fmt.Sprintf("Delete provider %q and keep its models?", name)) {
				ed.DeleteProvider(name)
				return nil
			}
		case "back":
			return nil
		}
	}
}

func valueOr(v, fallback string) string {
	if v == "" {
		return fallback
	}
	return v
}

func fetchAndAddModels(ed *config.Editable, p config.ProviderDef) error {
	if len(p.Keys) == 0 {
		return fmt.Errorf("provider has no key configured")
	}
	keyName := p.Keys[0]
	keyValue := ed.Keys[keyName]
	if keyValue == "" {
		return fmt.Errorf("key %s has no value in keys.env", keyName)
	}

	fmt.Fprintf(os.Stderr, "Loading models from %s (%s)...\n", p.Name, p.Adapter)
	ids, err := modelcatalog.List(context.Background(), p.Adapter, p.BaseURL, keyValue)
	if err != nil {
		// Don't block - let user enter manually.
		fmt.Fprintf(os.Stderr, "Could not load models: %v\n", err)
		if !confirm("Add a model manually instead?") {
			return nil
		}
		return addModelManual(ed, p)
	}

	// Pre-unselect models already configured for this provider.
	already := map[string]bool{}
	for _, m := range ed.ModelsForProvider(p.Name) {
		already[m.Model] = true
		already[m.Name] = true
	}

	var selected []string
	options := make([]huh.Option[string], 0, len(ids))
	for _, id := range ids {
		label := id
		if already[id] {
			label += " (already configured)"
		}
		options = append(options, huh.NewOption(label, id))
	}

	form := huh.NewForm(huh.NewGroup(
		huh.NewMultiSelect[string]().
			Title(fmt.Sprintf("Models from %s", p.Name)).
			Description("Space to select, enter to confirm. Pick the models you want to add.").
			Options(options...).
			Limit(20).
			Value(&selected),
	))
	if err := form.Run(); err != nil {
		return ErrCanceled
	}
	if len(selected) == 0 {
		return nil
	}

	for _, id := range selected {
		fmt.Fprintf(os.Stderr, "\nConfiguring %s\n", id)
		if err := configureModel(ed, p, id); err != nil {
			if errors.Is(err, ErrCanceled) {
				if !confirm("Stop adding remaining models?") {
					continue
				}
				return nil
			}
			return err
		}
	}
	return nil
}

func addModelManual(ed *config.Editable, p config.ProviderDef) error {
	return configureModel(ed, p, "")
}

func configureModel(ed *config.Editable, p config.ProviderDef, upstreamID string) error {
	name := upstreamID
	upstream := upstreamID
	kind := "chat"

	// If model already exists, default to editing/merging.
	if upstreamID != "" {
		for _, m := range ed.Models {
			if m.Name == upstreamID || m.Model == upstreamID {
				name = m.Name
				if m.Model != "" {
					upstream = m.Model
				}
				kind = string(m.Kind)
				break
			}
		}
	}

	form := huh.NewForm(huh.NewGroup(
		huh.NewInput().Title("Model name (caller-facing)").Description("The name clients use in the 'model' field").Value(&name).
			Validate(func(s string) error {
				if strings.TrimSpace(s) == "" {
					return fmt.Errorf("name is required")
				}
				return nil
			}),
		huh.NewInput().Title("Upstream model").Description("Model name sent to the provider; leave same as name if identical").Value(&upstream),
		huh.NewSelect[string]().Title("Kind").Options(
			huh.NewOption("chat", "chat"),
			huh.NewOption("embeddings", "embeddings"),
			huh.NewOption("tts (text-to-speech)", "tts"),
			huh.NewOption("stt (speech-to-text)", "stt"),
		).Value(&kind),
	))
	if err := form.Run(); err != nil {
		return ErrCanceled
	}
	name = strings.TrimSpace(name)
	upstream = strings.TrimSpace(upstream)
	if upstream == name {
		upstream = "" // omit when same; loader uses name
	}

	m := config.ModelDef{Name: name, Kind: config.Kind(kind), Model: upstream}
	// Preserve existing fields if reconfiguring.
	for _, existing := range ed.Models {
		if existing.Name == name {
			m = existing
			m.Kind = config.Kind(kind)
			m.Model = upstream
			break
		}
	}
	// Ensure provider is attached.
	hasProvider := false
	for _, pp := range m.Providers {
		if pp == p.Name {
			hasProvider = true
			break
		}
	}
	if !hasProvider {
		m.Providers = append(m.Providers, p.Name)
	}

	if err := limitsForm(&m); err != nil {
		return err
	}

	ed.UpsertModel(m)
	fmt.Fprintf(os.Stderr, "saved model %s -> provider %s\n", m.Name, p.Name)
	return nil
}

func limitsForm(m *config.ModelDef) error {
	ctx := intStr(m.Ctx)
	dims := intStr(m.Dims)
	rpm := intStr(m.RPM)
	rpd := intStr(m.RPD)
	tpm := intStr(m.TPM)
	tpd := intStr(m.TPD)
	cpm := intStr(m.CPM)
	cpd := intStr(m.CPD)
	audioSec := intStr(m.AudioSec)
	audioMin := intStr(m.AudioMin)
	maxOut := intStr(m.MaxOutput)

	var fields []huh.Field
	fields = append(fields, huh.NewNote().
		Title("Limits for "+m.Name).
		Description("Leave blank to skip a limit. Numbers only."))

	switch m.Kind {
	case config.KindChat:
		fields = append(fields,
			huh.NewInput().Title("ctx (context window)").Value(&ctx).Validate(validOptionalInt),
			huh.NewInput().Title("rpm (requests/min)").Value(&rpm).Validate(validOptionalInt),
			huh.NewInput().Title("rpd (requests/day)").Value(&rpd).Validate(validOptionalInt),
			huh.NewInput().Title("tpm (tokens/min)").Value(&tpm).Validate(validOptionalInt),
			huh.NewInput().Title("tpd (tokens/day)").Value(&tpd).Validate(validOptionalInt),
			huh.NewInput().Title("max-output (optional)").Value(&maxOut).Validate(validOptionalInt),
		)
	case config.KindEmbeddings:
		fields = append(fields,
			huh.NewInput().Title("dims (embedding dimensions)").Value(&dims).Validate(validOptionalInt),
			huh.NewInput().Title("rpm (requests/min)").Value(&rpm).Validate(validOptionalInt),
			huh.NewInput().Title("rpd (requests/day)").Value(&rpd).Validate(validOptionalInt),
			huh.NewInput().Title("tpm (tokens/min)").Value(&tpm).Validate(validOptionalInt),
			huh.NewInput().Title("tpd (tokens/day)").Value(&tpd).Validate(validOptionalInt),
		)
	case config.KindTTS:
		fields = append(fields,
			huh.NewInput().Title("rpm (requests/min)").Value(&rpm).Validate(validOptionalInt),
			huh.NewInput().Title("rpd (requests/day)").Value(&rpd).Validate(validOptionalInt),
			huh.NewInput().Title("cpm (chars/min)").Value(&cpm).Validate(validOptionalInt),
			huh.NewInput().Title("cpd (chars/day)").Value(&cpd).Validate(validOptionalInt),
			huh.NewInput().Title("daily-audio-sec").Value(&audioSec).Validate(validOptionalInt),
		)
	case config.KindSTT:
		fields = append(fields,
			huh.NewInput().Title("rpm (requests/min)").Value(&rpm).Validate(validOptionalInt),
			huh.NewInput().Title("rpd (requests/day)").Value(&rpd).Validate(validOptionalInt),
			huh.NewInput().Title("daily-audio-sec").Value(&audioSec).Validate(validOptionalInt),
			huh.NewInput().Title("audio-min (minutes/day)").Value(&audioMin).Validate(validOptionalInt),
		)
	}

	form := huh.NewForm(huh.NewGroup(fields...))
	if err := form.Run(); err != nil {
		return ErrCanceled
	}

	var err error
	if m.Ctx, err = parseOptionalInt(ctx); err != nil {
		return err
	}
	if m.Dims, err = parseOptionalInt(dims); err != nil {
		return err
	}
	if m.RPM, err = parseOptionalInt(rpm); err != nil {
		return err
	}
	if m.RPD, err = parseOptionalInt(rpd); err != nil {
		return err
	}
	if m.TPM, err = parseOptionalInt(tpm); err != nil {
		return err
	}
	if m.TPD, err = parseOptionalInt(tpd); err != nil {
		return err
	}
	if m.CPM, err = parseOptionalInt(cpm); err != nil {
		return err
	}
	if m.CPD, err = parseOptionalInt(cpd); err != nil {
		return err
	}
	if m.AudioSec, err = parseOptionalInt(audioSec); err != nil {
		return err
	}
	if m.AudioMin, err = parseOptionalInt(audioMin); err != nil {
		return err
	}
	if m.MaxOutput, err = parseOptionalInt(maxOut); err != nil {
		return err
	}
	return nil
}

func modelsMenu(ed *config.Editable, p config.ProviderDef) error {
	for {
		models := ed.ModelsForProvider(p.Name)
		if len(models) == 0 {
			fmt.Fprintln(os.Stderr, "No models for this provider.")
			pressEnter()
			return nil
		}
		var choice string
		options := make([]huh.Option[string], 0, len(models)+1)
		for _, m := range models {
			label := fmt.Sprintf("%s  [%s]", m.Name, m.Kind)
			if m.Model != "" && m.Model != m.Name {
				label += "  upstream=" + m.Model
			}
			options = append(options, huh.NewOption(label, m.Name))
		}
		options = append(options, huh.NewOption("Back", "__back__"))
		form := huh.NewForm(huh.NewGroup(
			huh.NewSelect[string]().Title("Models for "+p.Name).Options(options...).Value(&choice),
		))
		if err := form.Run(); err != nil {
			return ErrCanceled
		}
		if choice == "__back__" {
			return nil
		}
		if err := editModel(ed, p, choice); err != nil && !errors.Is(err, ErrCanceled) {
			fmt.Fprintln(os.Stderr, "error:", err)
			pressEnter()
		}
	}
}

func editModel(ed *config.Editable, p config.ProviderDef, modelName string) error {
	var m config.ModelDef
	found := false
	for _, x := range ed.Models {
		if x.Name == modelName {
			m = x
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("model %q not found", modelName)
	}

	var action string
	form := huh.NewForm(huh.NewGroup(
		huh.NewSelect[string]().Title("Model: "+m.Name).Options(
			huh.NewOption("Edit limits/settings", "edit"),
			huh.NewOption("Remove from this provider", "unlink"),
			huh.NewOption("Delete model entirely", "delete"),
			huh.NewOption("Back", "back"),
		).Value(&action),
	))
	if err := form.Run(); err != nil {
		return ErrCanceled
	}
	switch action {
	case "edit":
		// Reuse configureModel flow but keep name fixed.
		kind := string(m.Kind)
		upstream := m.Model
		name := m.Name
		f2 := huh.NewForm(huh.NewGroup(
			huh.NewInput().Title("Model name (caller-facing)").Value(&name).
				Validate(func(s string) error {
					if strings.TrimSpace(s) == "" {
						return fmt.Errorf("name is required")
					}
					return nil
				}),
			huh.NewInput().Title("Upstream model").Description("Leave blank if same as name").Value(&upstream),
			huh.NewSelect[string]().Title("Kind").Options(
				huh.NewOption("chat", "chat"),
				huh.NewOption("embeddings", "embeddings"),
				huh.NewOption("tts (text-to-speech)", "tts"),
				huh.NewOption("stt (speech-to-text)", "stt"),
			).Value(&kind),
		))
		if err := f2.Run(); err != nil {
			return ErrCanceled
		}
		m.Name = strings.TrimSpace(name)
		m.Model = strings.TrimSpace(upstream)
		if m.Model == m.Name {
			m.Model = ""
		}
		m.Kind = config.Kind(kind)
		if err := limitsForm(&m); err != nil {
			return err
		}
		// If name changed, remove old.
		if m.Name != modelName {
			ed.DeleteModel(modelName)
		}
		ed.UpsertModel(m)
		fmt.Fprintf(os.Stderr, "updated model %s\n", m.Name)
	case "unlink":
		var keep []string
		for _, pn := range m.Providers {
			if pn != p.Name {
				keep = append(keep, pn)
			}
		}
		m.Providers = keep
		if len(m.Providers) == 0 {
			if confirm("Model has no providers left. Delete it?") {
				ed.DeleteModel(m.Name)
			} else {
				m.Providers = []string{p.Name}
				ed.UpsertModel(m)
			}
		} else {
			ed.UpsertModel(m)
			fmt.Fprintf(os.Stderr, "removed %s from %s\n", p.Name, m.Name)
		}
	case "delete":
		if confirm(fmt.Sprintf("Delete model %q?", m.Name)) {
			ed.DeleteModel(m.Name)
		}
	}
	return nil
}

func editProvider(ed *config.Editable, name string) error {
	p, ok := ed.Provider(name)
	if !ok {
		return fmt.Errorf("provider %q not found", name)
	}
	adapter := p.Adapter
	baseURL := p.BaseURL
	keyName := ""
	if len(p.Keys) > 0 {
		keyName = p.Keys[0]
	}
	keyValue := ed.Keys[keyName]
	newName := p.Name

	form := huh.NewForm(huh.NewGroup(
		huh.NewInput().Title("Provider name").Value(&newName),
		huh.NewSelect[string]().Title("Adapter type").Options(
			huh.NewOption("openai", "openai"),
			huh.NewOption("anthropic", "anthropic"),
			huh.NewOption("gemini", "gemini"),
			huh.NewOption("openai-compat", "openai-compat"),
		).Value(&adapter),
		huh.NewInput().Title("Base URL").Value(&baseURL),
		huh.NewInput().Title("Key name").Value(&keyName),
		huh.NewInput().Title("Key value (leave blank to keep existing)").EchoMode(huh.EchoModePassword).Value(&keyValue),
	))
	if err := form.Run(); err != nil {
		return ErrCanceled
	}
	newName = strings.TrimSpace(newName)
	adapter = strings.TrimSpace(adapter)
	baseURL = strings.TrimSpace(baseURL)
	keyName = strings.TrimSpace(keyName)
	keyValue = strings.TrimSpace(keyValue)
	if newName == "" || keyName == "" {
		return fmt.Errorf("name and key name are required")
	}
	if adapter == "openai-compat" && baseURL == "" {
		return fmt.Errorf("openai-compat requires a base URL")
	}
	if keyValue == "" {
		keyValue = ed.Keys[keyName]
	}
	if keyValue == "" {
		// try old key name
		if len(p.Keys) > 0 {
			keyValue = ed.Keys[p.Keys[0]]
		}
	}
	if keyValue == "" {
		return fmt.Errorf("key value is required")
	}

	// Rename references in models if name changed.
	if newName != name {
		ed.DeleteProvider(name)
		for i := range ed.Models {
			for j, pn := range ed.Models[i].Providers {
				if pn == name {
					ed.Models[i].Providers[j] = newName
				}
			}
		}
	}
	p.Name = newName
	p.Adapter = adapter
	p.BaseURL = baseURL
	p.Keys = []string{keyName}
	ed.UpsertProvider(p)
	ed.SetKey(keyName, keyValue)
	fmt.Fprintf(os.Stderr, "updated provider %s\n", newName)
	return nil
}

func confirm(question string) bool {
	var ok bool
	form := huh.NewForm(huh.NewGroup(
		huh.NewConfirm().Title(question).Value(&ok),
	))
	if err := form.Run(); err != nil {
		return false
	}
	return ok
}

func pressEnter() {
	fmt.Fprint(os.Stderr, "Press enter to continue...")
	var buf [1]byte
	_, _ = os.Stdin.Read(buf[:])
}

func intStr(v *int) string {
	if v == nil {
		return ""
	}
	return strconv.Itoa(*v)
}

func parseOptionalInt(s string) (*int, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, nil
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return nil, fmt.Errorf("invalid number: %q", s)
	}
	if n <= 0 {
		return nil, fmt.Errorf("must be positive: %d", n)
	}
	return &n, nil
}

func validOptionalInt(s string) error {
	_, err := parseOptionalInt(s)
	return err
}
