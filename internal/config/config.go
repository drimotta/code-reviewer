// Package config loads llm-providers.yml registries via llm-connector, enforces
// fail-closed local-only privacy policy, constructs review.Backend instances,
// manages optional JSONL audit metering, and runs provider health diagnostics.
package config

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"

	"softwares.drimotta.dev/code-reviewer/review"
	"softwares.drimotta.dev/llm-connector/agent"
	"softwares.drimotta.dev/llm-connector/chat"
	llmcfg "softwares.drimotta.dev/llm-connector/config"
	"softwares.drimotta.dev/llm-connector/meter"
	"softwares.drimotta.dev/llm-connector/policy"
	"softwares.drimotta.dev/llm-connector/registry"
)

// AppName is the primary XDG config directory name used for code-reviewer.
const AppName = "code-reviewer"

var fallbackApps = []string{"extreme-programmers", "triage-bot"}

// SearchPaths returns the ordered XDG llm-providers.yml candidate paths for
// code-reviewer, followed by extreme-programmers and triage-bot fallbacks.
//
// env and home are injectable so tests can resolve paths deterministically
// without mutating process environment variables.
func SearchPaths(env llmcfg.EnvLookup, home string) []string {
	return llmcfg.DefaultSearchPathsWithFallbacks(AppName, env, home, fallbackApps...)
}

// DefaultConfigPath returns the primary XDG llm-providers.yml path where
// `code-reviewer init` writes starter configuration.
func DefaultConfigPath(env llmcfg.EnvLookup, home string) (string, error) {
	paths := SearchPaths(env, home)
	if len(paths) == 0 {
		return "", fmt.Errorf("cannot determine XDG config directory: set XDG_CONFIG_HOME or HOME")
	}
	return paths[0], nil
}

// Load reads and validates a providers YAML registry.
//
// When explicitPath is non-empty, only that file is loaded so mistyped paths
// fail loudly instead of silently falling back to another app's config.
func Load(explicitPath string, env llmcfg.EnvLookup, home string) (llmcfg.ProvidersFile, error) {
	var (
		cfg llmcfg.ProvidersFile
		err error
	)
	if p := strings.TrimSpace(explicitPath); p != "" {
		cfg, err = llmcfg.Load(p)
	} else {
		paths := SearchPaths(env, home)
		if len(paths) == 0 {
			return llmcfg.ProvidersFile{}, fmt.Errorf("cannot determine provider config search paths: set XDG_CONFIG_HOME or HOME")
		}
		cfg, err = llmcfg.Load(paths[0], paths[1:]...)
	}
	if err != nil {
		return llmcfg.ProvidersFile{}, err
	}
	if err := cfg.Validate(); err != nil {
		return llmcfg.ProvidersFile{}, err
	}
	return cfg, nil
}

// BuildOptions controls provider selection, privacy enforcement, audit logging,
// and dependency injection when constructing a review.Backend or running Doctor.
type BuildOptions struct {
	// Provider names the profile in ProvidersFile; empty uses DefaultName().
	Provider string
	// AllowRemote must be true to construct a non-local provider or CLI runner.
	AllowRemote bool
	// AuditJSONL optionally opens an append-only JSONL meter observer at this path.
	AuditJSONL string
	// EnvLookup overrides os.LookupEnv for API key and config resolution.
	EnvLookup llmcfg.EnvLookup
	// HTTPClient overrides the default HTTP client for chat providers.
	HTTPClient *http.Client
	// Observer attaches an additional meter.Observer alongside any AuditJSONL writer.
	Observer meter.Observer
	// AgentOptions forwards agent.Option overrides (such as agent.WithExec).
	AgentOptions []agent.Option
}

// BuildBackend resolves the requested provider profile, enforces fail-closed
// local-only privacy unless opts.AllowRemote is true, optionally opens an
// append-only JSONL audit writer, and dispatches to review.NewChatBackend or
// review.NewAgentBackend based on CanonicalKind().
//
// Callers must invoke the returned cleanup function to close any opened audit
// file handle. The returned cleanup is idempotent and always non-nil on success.
func BuildBackend(cfg llmcfg.ProvidersFile, opts BuildOptions) (review.Backend, func() error, error) {
	resolvedName, prof, kind, err := resolveProfile(cfg, opts.Provider, opts.AllowRemote)
	if err != nil {
		return nil, noopClose, err
	}

	observer, cleanup, err := openObserver(opts.AuditJSONL, opts.Observer)
	if err != nil {
		return nil, noopClose, err
	}

	regOpts := registry.Options{
		AllowRemote:  opts.AllowRemote,
		EnvLookup:    opts.EnvLookup,
		HTTPClient:   opts.HTTPClient,
		Observer:     observer,
		AgentOptions: opts.AgentOptions,
	}

	var backend review.Backend
	if isChatKind(kind) {
		p, buildErr := registry.BuildChat(cfg, resolvedName, regOpts)
		if buildErr != nil {
			_ = cleanup()
			return nil, noopClose, buildErr
		}
		backend, err = review.NewChatBackend(p)
	} else if isAgentKind(kind) {
		r, buildErr := registry.BuildAgent(cfg, resolvedName, regOpts)
		if buildErr != nil {
			_ = cleanup()
			return nil, noopClose, buildErr
		}
		backend, err = review.NewAgentBackend(r, review.WithAgentModel(prof.Model))
	} else {
		_ = cleanup()
		return nil, noopClose, fmt.Errorf("provider %q has unsupported kind %q", resolvedName, kind)
	}

	if err != nil {
		_ = cleanup()
		return nil, noopClose, err
	}
	return backend, cleanup, nil
}

// DoctorReport describes configuration validity, privacy status, and live
// health-check outcome for a single provider profile.
type DoctorReport struct {
	Provider  string `json:"provider"`
	Kind      string `json:"kind"`
	Model     string `json:"model,omitempty"`
	LocalOnly bool   `json:"local_only"`
	Healthy   bool   `json:"healthy"`
	Error     string `json:"error,omitempty"`
}

// Doctor validates the selected provider profile against privacy policy,
// constructs the underlying llm-connector adapter, and invokes HealthCheck.
func Doctor(ctx context.Context, cfg llmcfg.ProvidersFile, opts BuildOptions) DoctorReport {
	if ctx == nil {
		ctx = context.Background()
	}

	name := strings.TrimSpace(opts.Provider)
	if name == "" {
		name = cfg.DefaultName()
	}
	report := DoctorReport{Provider: name}

	prof, ok := cfg.Providers[name]
	if !ok {
		report.Error = fmt.Errorf("provider profile %q not found", name).Error()
		return report
	}
	kind := prof.CanonicalKind()
	report.Kind = kind
	report.Model = prof.Model
	report.LocalOnly = prof.IsLocalOnly()

	if err := policy.EnforcePrivacy(name, kind, prof.IsLocalOnly(), opts.AllowRemote); err != nil {
		report.Error = err.Error()
		return report
	}

	regOpts := registry.Options{
		AllowRemote:  opts.AllowRemote,
		EnvLookup:    opts.EnvLookup,
		HTTPClient:   opts.HTTPClient,
		Observer:     opts.Observer,
		AgentOptions: opts.AgentOptions,
	}

	var hcErr error
	switch {
	case isChatKind(kind):
		var p chat.Provider
		p, hcErr = registry.BuildChat(cfg, name, regOpts)
		if hcErr == nil {
			hcErr = p.HealthCheck(ctx)
		}
	case isAgentKind(kind):
		var r *agent.Runner
		r, hcErr = registry.BuildAgent(cfg, name, regOpts)
		if hcErr == nil {
			hcErr = r.HealthCheck(ctx)
		}
	default:
		hcErr = fmt.Errorf("provider %q has unsupported kind %q", name, kind)
	}

	if hcErr != nil {
		report.Error = hcErr.Error()
		return report
	}
	report.Healthy = true
	return report
}

// StarterConfigYAML returns a commented starter llm-providers.yml template
// defaulting to a local-only Ollama profile to preserve privacy by default.
func StarterConfigYAML() string {
	return `# code-reviewer provider configuration
# Only local-only providers run by default; pass --allow-remote for remote APIs or CLIs.
default: local

providers:
  local:
    kind: ollama
    model: qwen2.5-coder:7b
    endpoint: http://127.0.0.1:11434

  # anthropic:
  #   kind: anthropic
  #   model: claude-sonnet-4-20250514
  #   api_key_env: ANTHROPIC_API_KEY

  # gemini:
  #   kind: gemini
  #   model: gemini-2.5-pro
  #   api_key_env: GEMINI_API_KEY

  # openai:
  #   kind: openai-compat
  #   model: gpt-4o
  #   endpoint: https://api.openai.com/v1
  #   api_key_env: OPENAI_API_KEY

  # claude-cli:
  #   kind: claude-code
  #   model: sonnet
`
}

func resolveProfile(cfg llmcfg.ProvidersFile, name string, allowRemote bool) (string, llmcfg.ProviderProfile, string, error) {
	resolvedName := strings.TrimSpace(name)
	if resolvedName == "" {
		resolvedName = cfg.DefaultName()
	}
	prof, ok := cfg.Providers[resolvedName]
	if !ok {
		return "", llmcfg.ProviderProfile{}, "", fmt.Errorf("provider profile %q not found", resolvedName)
	}
	kind := prof.CanonicalKind()
	if err := policy.EnforcePrivacy(resolvedName, kind, prof.IsLocalOnly(), allowRemote); err != nil {
		return "", llmcfg.ProviderProfile{}, "", err
	}
	return resolvedName, prof, kind, nil
}

func isChatKind(kind string) bool {
	switch kind {
	case "ollama", "anthropic", "gemini", "openai-compat":
		return true
	default:
		return false
	}
}

func isAgentKind(kind string) bool {
	switch kind {
	case "agy", "claude-code", "codex", "opencode", "extcli":
		return true
	default:
		return false
	}
}

func openObserver(auditPath string, extra meter.Observer) (meter.Observer, func() error, error) {
	path := strings.TrimSpace(auditPath)
	if path == "" {
		return extra, noopClose, nil
	}
	w, err := meter.OpenAppendJSONL(path)
	if err != nil {
		return nil, noopClose, err
	}
	// Wrap Close with sync.Once so callers that both explicitly flush/check
	// cleanup and defer cleanup never hit double-close errors.
	var (
		once     sync.Once
		closeErr error
	)
	cleanup := func() error {
		once.Do(func() {
			closeErr = w.Close()
		})
		return closeErr
	}
	return meter.MultiObserver(w, extra), cleanup, nil
}

func noopClose() error { return nil }
