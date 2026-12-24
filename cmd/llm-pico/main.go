// Command llm-pico is a lightweight LLM proxy exposing an OpenAI-compatible
// API, configured entirely from files.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"github.com/arkan/llm-pico/internal/config"
	"github.com/arkan/llm-pico/internal/providers"
	"github.com/arkan/llm-pico/internal/proxy"
	"github.com/arkan/llm-pico/internal/ratelimit"
	"github.com/arkan/llm-pico/internal/server"
	"github.com/arkan/llm-pico/internal/tui/configui"
	"github.com/arkan/llm-pico/internal/version"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"syscall"
	"time"
)

func runConfig(args []string) {
	fs := flag.NewFlagSet("config", flag.ExitOnError)
	configDir := fs.String("config-dir", ".", "directory holding keys.env, provider.yaml and models.yaml")
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), "usage: llm-pico config [--config-dir DIR]")
		fs.PrintDefaults()
	}
	_ = fs.Parse(args)
	if err := configui.Run(*configDir); err != nil {
		fmt.Fprintln(os.Stderr, "config:", err)
		os.Exit(1)
	}
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "config" {
		runConfig(os.Args[2:])
		return
	}

	var (
		configDir = flag.String("config-dir", ".", "directory holding keys.env, provider.yaml and models.yaml")
		initDir   = flag.String("init", "", "write a starter configuration into this directory and exit")
		host      = flag.String("host", "0.0.0.0", "listen host")
		port      = flag.Int("port", 4000, "listen port")
		verbose   = flag.Bool("verbose", false, "enable debug logging")
		showVer   = flag.Bool("version", false, "print the version and exit")
	)
	// Go's flag package accepts both "-flag" and "--flag"; the help text
	// spells them with the long form so word-flags read as such.
	flag.Usage = func() {
		fset := flag.CommandLine
		fmt.Fprintln(fset.Output(), "usage: llm-pico [flags]")
		fmt.Fprintln(fset.Output(), "       llm-pico config [--config-dir DIR]")
		fmt.Fprintln(fset.Output())
		fset.VisitAll(func(f *flag.Flag) {
			fmt.Fprintf(fset.Output(), "  --%s %s\n", f.Name, f.Usage)
		})
	}
	flag.Parse()

	if *initDir != "" {
		// First-run path for binaries installed from a release page, where
		// there is no examples/ directory to copy.
		proxyKey, err := config.Init(*initDir)
		if err != nil {
			fmt.Fprintln(os.Stderr, "init failed:", err)
			os.Exit(1)
		}
		fmt.Fprintln(os.Stderr, "wrote a starter configuration to", *initDir)
		fmt.Fprintln(os.Stderr, "callers authenticate with PROXY_KEYS:", proxyKey)
		fmt.Fprintln(os.Stderr, "put your OpenAI API key into:", filepath.Join(*initDir, "keys.env"))
		return
	}

	if *showVer {
		fmt.Printf("llm-pico %s (%s/%s)\n", version.String(), runtime.GOOS, runtime.GOARCH)
		return
	}

	level := slog.LevelInfo
	if *verbose {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))

	if err := run(runOptions{
		configDir: *configDir, host: *host, port: *port, log: log,
	}); err != nil {
		// A downloaded release binary has no examples/ to copy from, so a
		// missing first file means the user needs the starter config, not a
		// reread of the docs.
		if config.NeedsInit(*configDir) {
			log.Error("no configuration found in " + *configDir + "; run 'llm-pico --init " + *configDir + "' to create one")
		}
		log.Error("fatal", "error", err)
		os.Exit(1)
	}
}

type runOptions struct {
	configDir string
	host      string
	port      int
	log       *slog.Logger
}

func run(opts runOptions) error {
	// A freshly downloaded binary pointed at an empty directory gets its
	// starter configuration in the same breath: generate, announce the
	// client key, and keep booting rather than demanding a second command.
	// A directory with some files is never auto-completed, so half a
	// configuration cannot bind a port silently.
	if config.IsEmptyConfigDir(opts.configDir) {
		proxyKey, err := config.Init(opts.configDir)
		if err != nil {
			return err
		}
		opts.log.Info("no configuration found; wrote a starter configuration", "dir", opts.configDir)
		opts.log.Warn("callers authenticate with PROXY_KEYS", "key", proxyKey)
		opts.log.Info("put your upstream OpenAI API key into " + filepath.Join(opts.configDir, "keys.env"))
	}

	cfg, err := config.Load(opts.configDir)
	if err != nil {
		return err
	}
	if len(cfg.Providers()) == 0 {
		return fmt.Errorf("no providers configured; run 'llm-pico config' to add one")
	}
	if len(cfg.ModelList) == 0 {
		return fmt.Errorf("no models configured; run 'llm-pico config' to add one")
	}

	reg, err := cfg.Registry()
	if err != nil {
		return fmt.Errorf("build provider registry: %w", err)
	}

	limiter := ratelimit.New()
	limiter.Start()
	defer limiter.Stop()

	svc := proxy.NewService(cfg, reg, opts.log)
	svc.SetLimiter(limiter)

	// Drain for as long as a stream may legitimately stay open, rather than
	// cutting a 30-minute stream off at the fixed 30-second mark.
	drain := 30 * time.Second
	if idle := svc.Config().RouterSettings.StreamIdleTimeout; idle > 0 {
		drain = time.Duration(idle)*time.Second + 30*time.Second
	}

	httpServer := startHTTP(opts, svc)

	// A misconfigured upstream should not stop serving the healthy ones, so
	// key and endpoint problems are probed in the background and logged only.
	reprobe := make(chan struct{}, 1)
	probeStop := make(chan struct{})
	defer close(probeStop)
	go probeUpstreams(svc, opts.log, reprobe, probeStop)

	reload := make(chan os.Signal, 1)
	signal.Notify(reload, syscall.SIGHUP)
	go func() {
		for range reload {
			newCfg, err := config.Load(opts.configDir)
			if err != nil {
				opts.log.Error("config reload failed; keeping previous configuration", "error", err)
				continue
			}
			newReg, err := newCfg.Registry()
			if err != nil {
				opts.log.Error("provider registry reload failed; keeping previous configuration", "error", err)
				continue
			}
			svc.Reload(newCfg, newReg)
			opts.log.Info("configuration reloaded")
			// A burst of reloads collapses into one fresh probe pass.
			select {
			case reprobe <- struct{}{}:
			default:
			}
		}
	}()

	errCh := make(chan error, 1)
	go func() {
		opts.log.Info("listening", "addr", httpServer.Addr)
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)

	select {
	case err := <-errCh:
		return err
	case sig := <-stop:
		opts.log.Info("shutting down", "signal", sig.String())
	}
	signal.Stop(reload)

	ctx, cancel := context.WithTimeout(context.Background(), drain+5*time.Second)
	defer cancel()

	// Stop accepting new connections, then drain in-flight requests so
	// streaming responses finish rather than being cut off.
	if err := httpServer.Shutdown(ctx); err != nil {
		opts.log.Warn("graceful shutdown timed out; forcing close", "error", err)
	}
	if !svc.BeginDrain(drain) {
		opts.log.Warn("drain timed out with requests still in flight")
	}
	opts.log.Info("shutdown complete")
	return nil
}

// startHTTP builds the listener and the server without serving yet.
func startHTTP(opts runOptions, svc *proxy.Service) *http.Server {
	srv := server.New(server.Options{
		Proxy:  svc,
		Logger: opts.log,
	})
	return &http.Server{
		Addr:    fmt.Sprintf("%s:%d", opts.host, opts.port),
		Handler: srv,
		// Streaming responses are long-lived by design, so no write timeout is
		// set here; the read header timeout still bounds slow-loris clients.
		ReadHeaderTimeout: 20 * time.Second,
		IdleTimeout:       120 * time.Second,
		ErrorLog:          nil,
	}
}

// minimalProbeBody is the smallest request every adapter can translate, so a
// capability probe reflects the upstream's answer rather than a body the
// adapter could not build.
var minimalProbeBody = []byte(`{"messages":[{"role":"user","content":"hi"}],"max_tokens":1}`)

// probeTarget is one configured model slot, paired with its own provider.
type probeTarget struct {
	modelName   string
	provider    string
	adapter     string
	adapterBase string
	requestBase string
	key         string
	model       string
}

// probeTargets pairs every model slot with the provider that actually serves
// it, so a probe never sends a model's key through another adapter.
func probeTargets(ps []config.ProviderSlot, models []config.ModelEntry) []probeTarget {
	byName := make(map[string]config.ProviderSlot, len(ps))
	for _, p := range ps {
		byName[p.Name] = p
	}
	out := make([]probeTarget, 0, len(models))
	for _, m := range models {
		p, ok := byName[m.Provider]
		if !ok {
			continue
		}
		key := m.ModelParams.APIKey
		if key == "" && len(m.ModelParams.APIKeys) > 0 {
			key = m.ModelParams.APIKeys[0]
		}
		base := m.ModelParams.APIBase
		if base == "" {
			base = p.BaseURL
		}
		out = append(out, probeTarget{
			modelName:   m.ModelName,
			provider:    m.Provider,
			adapter:     p.Adapter,
			adapterBase: p.BaseURL,
			requestBase: base,
			key:         key,
			model:       m.ModelParams.Model,
		})
	}
	return out
}

// probePass records what each target actually supports and returns the number
// of failures. Capabilities stay from the last successful pass while a fresh
// pass runs: shortcut: a removed model keeps its old caps in memory until
// restart, upgrade by clearing caps on reload if the listing drives routing.
func probePass(svc *proxy.Service, log *slog.Logger, targets []probeTarget) int {
	reg := svc.Registry()
	var failed int
	for _, t := range targets {
		adapter := reg.AdapterFor(t.adapter, t.adapterBase)
		if adapter == nil {
			failed++
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		caps, err := adapter.Probe(ctx, providers.Request{
			Body:    minimalProbeBody,
			Model:   t.model,
			APIKey:  t.key,
			BaseURL: t.requestBase,
		})
		cancel()
		if err != nil {
			failed++
			log.Warn("upstream probe failed", "slot", t.provider, "model", t.modelName, "error", err)
			continue
		}
		// The listing advertises agent-readiness from this live answer.
		svc.RecordCapability(t.modelName, caps)
	}
	return failed
}

// probeUpstreams keeps one pass loop for the process lifetime. A reload
// signals a fresh pass; logging failures never affect request handling.
func probeUpstreams(svc *proxy.Service, log *slog.Logger, reprobe, stop <-chan struct{}) {
	backoff := 5 * time.Second
	const maxBackoff = 5 * time.Minute
	for {
		cfg := svc.Config()
		failed := probePass(svc, log, probeTargets(cfg.Providers(), cfg.ModelList))
		if failed == 0 {
			log.Info("upstream probes passed")
			select {
			case <-reprobe:
				backoff = 5 * time.Second
				continue
			case <-stop:
				return
			}
		}
		timer := time.NewTimer(backoff)
		select {
		case <-timer.C:
		case <-reprobe:
			if !timer.Stop() {
				<-timer.C
			}
			backoff = 5 * time.Second
			continue
		case <-stop:
			timer.Stop()
			return
		}
		if backoff < maxBackoff {
			backoff *= 2
		}
	}
}
