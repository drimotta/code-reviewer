package config

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"softwares.drimotta.dev/code-reviewer/review"
	"softwares.drimotta.dev/llm-connector/agent"
	llmcfg "softwares.drimotta.dev/llm-connector/config"
	"softwares.drimotta.dev/llm-connector/policy"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func newStubHTTPClient(handler func(r *http.Request) (int, string)) *http.Client {
	return &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			status, body := handler(r)
			return &http.Response{
				StatusCode: status,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(body)),
				Request:    r,
			}, nil
		}),
	}
}

func TestSearchPathsAndFallbacks(t *testing.T) {
	xdg := filepath.Join(t.TempDir(), "xdg")
	env := func(key string) (string, bool) {
		if key == "XDG_CONFIG_HOME" {
			return xdg, true
		}
		return "", false
	}
	got := SearchPaths(env, "/ignored/home")
	want := []string{
		filepath.Join(xdg, "code-reviewer", "llm-providers.yml"),
		filepath.Join(xdg, "extreme-programmers", "llm-providers.yml"),
		filepath.Join(xdg, "triage-bot", "llm-providers.yml"),
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("SearchPaths = %v, want %v", got, want)
	}

	// Falls back to <home>/.config when XDG_CONFIG_HOME is unset.
	home := filepath.Join(t.TempDir(), "home")
	emptyEnv := func(string) (string, bool) { return "", false }
	gotHome := SearchPaths(emptyEnv, home)
	wantHome := []string{
		filepath.Join(home, ".config", "code-reviewer", "llm-providers.yml"),
		filepath.Join(home, ".config", "extreme-programmers", "llm-providers.yml"),
		filepath.Join(home, ".config", "triage-bot", "llm-providers.yml"),
	}
	if !reflect.DeepEqual(gotHome, wantHome) {
		t.Fatalf("SearchPaths(home fallback) = %v, want %v", gotHome, wantHome)
	}
}

func TestLoadUsesFallbackAndExplicitPath(t *testing.T) {
	xdg := t.TempDir()
	env := func(key string) (string, bool) {
		if key == "XDG_CONFIG_HOME" {
			return xdg, true
		}
		return "", false
	}

	// Place config only under triage-bot fallback.
	fbPath := filepath.Join(xdg, "triage-bot", "llm-providers.yml")
	if err := os.MkdirAll(filepath.Dir(fbPath), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	yamlBody := `
default: local
providers:
  local:
    kind: ollama
    model: qwen2.5-coder:7b
`
	if err := os.WriteFile(fbPath, []byte(yamlBody), 0o600); err != nil {
		t.Fatalf("write fallback: %v", err)
	}

	cfg, err := Load("", env, "")
	if err != nil {
		t.Fatalf("Load fallback failed: %v", err)
	}
	if cfg.DefaultName() != "local" {
		t.Errorf("DefaultName = %q, want local", cfg.DefaultName())
	}

	// Explicit missing path must NOT fall back silently.
	missing := filepath.Join(xdg, "does-not-exist.yml")
	if _, err := Load(missing, env, ""); err == nil {
		t.Fatal("expected error for missing explicit config path")
	}

	// Invalid starter/config fails validation.
	badPath := filepath.Join(xdg, "bad.yml")
	if err := os.WriteFile(badPath, []byte("providers:\n  broken:\n    kind: unknown\n"), 0o600); err != nil {
		t.Fatalf("write bad: %v", err)
	}
	if _, err := Load(badPath, env, ""); err == nil {
		t.Fatal("expected validation error for unsupported provider kind")
	}
}

func TestBuildBackendEnforcesLocalOnlyPrivacyFailClosed(t *testing.T) {
	cfg := llmcfg.ProvidersFile{
		Default: "remote-anthropic",
		Providers: map[string]llmcfg.ProviderProfile{
			"remote-anthropic": {
				Kind:      "anthropic",
				Model:     "claude-sonnet-4-20250514",
				APIKeyEnv: "ANTHROPIC_API_KEY",
			},
			"remote-agent": {
				Kind: "claude-code",
			},
		},
	}
	env := func(key string) (string, bool) {
		if key == "ANTHROPIC_API_KEY" {
			return "test-key", true
		}
		return "", false
	}

	for _, name := range []string{"remote-anthropic", "remote-agent"} {
		_, cleanup, err := BuildBackend(cfg, BuildOptions{Provider: name, EnvLookup: env})
		if cleanup != nil {
			_ = cleanup()
		}
		if !errors.Is(err, policy.ErrRemoteBlocked) {
			t.Errorf("provider %q: err = %v, want ErrRemoteBlocked", name, err)
		}
	}

	// Succeeds when AllowRemote is explicitly true.
	b, cleanup, err := BuildBackend(cfg, BuildOptions{
		Provider:    "remote-anthropic",
		AllowRemote: true,
		EnvLookup:   env,
	})
	if err != nil {
		t.Fatalf("expected AllowRemote=true to succeed: %v", err)
	}
	defer func() { _ = cleanup() }()
	if _, ok := b.(*review.ChatBackend); !ok {
		t.Fatalf("got backend type %T, want *review.ChatBackend", b)
	}
}

func TestBuildBackendDispatchesChatKindsAndWritesAuditJSONL(t *testing.T) {
	client := newStubHTTPClient(func(r *http.Request) (int, string) {
		return http.StatusOK, `{"model":"m1","message":{"role":"assistant","content":"{\"verdict\":\"APPROVE\",\"summary\":\"ok\",\"criteria\":[],\"findings\":[],\"feedback\":\"\"}"},"prompt_eval_count":10,"eval_count":5}`
	})
	endpoint := "http://127.0.0.1:11434"

	localTrue := true
	env := func(key string) (string, bool) {
		return "secret-token", true
	}

	cases := []struct {
		name string
		prof llmcfg.ProviderProfile
	}{
		{name: "ollama", prof: llmcfg.ProviderProfile{Kind: "ollama", Model: "m1", Endpoint: endpoint}},
		{name: "anthropic", prof: llmcfg.ProviderProfile{Kind: "anthropic", Model: "m1", Endpoint: endpoint, APIKeyEnv: "KEY"}},
		{name: "gemini", prof: llmcfg.ProviderProfile{Kind: "gemini", Model: "m1", Endpoint: endpoint, APIKeyEnv: "KEY"}},
		{name: "openai-compat", prof: llmcfg.ProviderProfile{Kind: "openai-compat", Model: "m1", Endpoint: endpoint, APIKeyEnv: "KEY", LocalOnly: &localTrue}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := llmcfg.ProvidersFile{
				Default:   tc.name,
				Providers: map[string]llmcfg.ProviderProfile{tc.name: tc.prof},
			}
			auditPath := filepath.Join(t.TempDir(), "audit.jsonl")
			allowRemote := !tc.prof.IsLocalOnly()
			b, cleanup, err := BuildBackend(cfg, BuildOptions{
				AllowRemote: allowRemote,
				AuditJSONL:  auditPath,
				EnvLookup:   env,
				HTTPClient:  client,
			})
			if err != nil {
				t.Fatalf("BuildBackend failed: %v", err)
			}
			defer func() {
				if err := cleanup(); err != nil {
					t.Errorf("cleanup failed: %v", err)
				}
			}()
			if _, ok := b.(*review.ChatBackend); !ok {
				t.Fatalf("got %T, want *review.ChatBackend", b)
			}
			if tc.name == "ollama" {
				if _, err := b.Invoke(context.Background(), review.Invocation{
					SystemPrompt: "sys",
					UserPrompt:   "usr",
				}); err != nil {
					t.Fatalf("Invoke failed: %v", err)
				}
				if err := cleanup(); err != nil {
					t.Fatalf("cleanup failed: %v", err)
				}
				raw, err := os.ReadFile(auditPath)
				if err != nil {
					t.Fatalf("read audit log: %v", err)
				}
				var rec map[string]any
				if err := json.Unmarshal(raw, &rec); err != nil {
					t.Fatalf("invalid audit JSONL %q: %v", string(raw), err)
				}
				if rec["provider"] != "ollama" {
					t.Errorf("audit provider = %v, want ollama", rec["provider"])
				}
			}
		})
	}
}

func TestBuildBackendDispatchesAgentKinds(t *testing.T) {
	localTrue := true
	cases := []struct {
		name string
		prof llmcfg.ProviderProfile
	}{
		{name: "agy", prof: llmcfg.ProviderProfile{Kind: "agy", Model: "gemini-pro", LocalOnly: &localTrue}},
		{name: "claude-code", prof: llmcfg.ProviderProfile{Kind: "claude-code", Model: "sonnet", LocalOnly: &localTrue}},
		{name: "codex", prof: llmcfg.ProviderProfile{Kind: "codex", LocalOnly: &localTrue}},
		{name: "opencode", prof: llmcfg.ProviderProfile{Kind: "opencode", LocalOnly: &localTrue}},
		{name: "extcli", prof: llmcfg.ProviderProfile{Kind: "extcli", Command: "echo", LocalOnly: &localTrue}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := llmcfg.ProvidersFile{
				Default:   tc.name,
				Providers: map[string]llmcfg.ProviderProfile{tc.name: tc.prof},
			}
			execStub := func(ctx context.Context, workdir, stdin, name string, args ...string) ([]byte, error) {
				return []byte(`{"result":"ok"}`), nil
			}
			b, cleanup, err := BuildBackend(cfg, BuildOptions{
				AgentOptions: []agent.Option{agent.WithExec(execStub)},
			})
			if err != nil {
				t.Fatalf("BuildBackend(%s) failed: %v", tc.name, err)
			}
			defer func() { _ = cleanup() }()
			if _, ok := b.(*review.AgentBackend); !ok {
				t.Fatalf("got %T, want *review.AgentBackend", b)
			}
			if b.Model() != tc.prof.Model {
				t.Errorf("Model() = %q, want %q", b.Model(), tc.prof.Model)
			}
		})
	}
}

func TestDoctorDiagnostics(t *testing.T) {
	// Ollama health check hits /api/tags and verifies the configured model is pulled.
	client := newStubHTTPClient(func(r *http.Request) (int, string) {
		if r.URL.Path == "/api/tags" {
			return http.StatusOK, `{"models":[{"name":"qwen2.5-coder:7b"}]}`
		}
		return http.StatusNotFound, ""
	})

	cfg := llmcfg.ProvidersFile{
		Default: "local",
		Providers: map[string]llmcfg.ProviderProfile{
			"local":         {Kind: "ollama", Model: "qwen2.5-coder:7b", Endpoint: "http://127.0.0.1:11434"},
			"missing-model": {Kind: "ollama", Model: "unpulled:latest", Endpoint: "http://127.0.0.1:11434"},
			"remote":        {Kind: "anthropic", Model: "claude-sonnet-4-20250514", APIKeyEnv: "ANTHROPIC_API_KEY"},
		},
	}

	okReport := Doctor(context.Background(), cfg, BuildOptions{
		Provider:   "local",
		HTTPClient: client,
	})
	if !okReport.Healthy || okReport.Error != "" || !okReport.LocalOnly || okReport.Kind != "ollama" {
		t.Fatalf("unexpected healthy report: %+v", okReport)
	}

	unpulledReport := Doctor(context.Background(), cfg, BuildOptions{
		Provider:   "missing-model",
		HTTPClient: client,
	})
	if unpulledReport.Healthy || !strings.Contains(unpulledReport.Error, "unpulled:latest") {
		t.Fatalf("unexpected unpulled model report: %+v", unpulledReport)
	}

	blockedReport := Doctor(context.Background(), cfg, BuildOptions{
		Provider: "remote",
	})
	if blockedReport.Healthy || !strings.Contains(blockedReport.Error, "local-only") {
		t.Fatalf("unexpected blocked report: %+v", blockedReport)
	}

	missingReport := Doctor(context.Background(), cfg, BuildOptions{
		Provider: "nonexistent",
	})
	if missingReport.Healthy || !strings.Contains(missingReport.Error, "not found") {
		t.Fatalf("unexpected missing report: %+v", missingReport)
	}
}

func TestStarterConfigYAMLIsValid(t *testing.T) {
	path := filepath.Join(t.TempDir(), "llm-providers.yml")
	if err := os.WriteFile(path, []byte(StarterConfigYAML()), 0o600); err != nil {
		t.Fatalf("write starter config: %v", err)
	}
	cfg, err := Load(path, nil, "")
	if err != nil {
		t.Fatalf("starter config failed to load/validate: %v", err)
	}
	if cfg.DefaultName() == "" {
		t.Fatal("starter config must declare a default provider")
	}
}
