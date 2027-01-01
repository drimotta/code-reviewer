package review

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"softwares.drimotta.dev/llm-connector/agent"
	"softwares.drimotta.dev/llm-connector/chat"
	"softwares.drimotta.dev/llm-connector/meter"
)

type fakeChatProvider struct {
	name      string
	model     string
	localOnly bool
	lastReq   chat.ChatRequest
	resp      chat.ChatResponse
	err       error
}

func (f *fakeChatProvider) Name() string                      { return f.name }
func (f *fakeChatProvider) Model() string                     { return f.model }
func (f *fakeChatProvider) LocalOnly() bool                   { return f.localOnly }
func (f *fakeChatProvider) HealthCheck(context.Context) error { return nil }
func (f *fakeChatProvider) Chat(_ context.Context, req chat.ChatRequest) (chat.ChatResponse, error) {
	f.lastReq = req
	if f.err != nil {
		return chat.ChatResponse{}, f.err
	}
	return f.resp, nil
}

func TestNewChatBackendRejectsNilProvider(t *testing.T) {
	if _, err := NewChatBackend(nil); err == nil {
		t.Fatal("expected error for nil chat.Provider")
	}
}

func TestChatBackendWithFakeProvider(t *testing.T) {
	fp := &fakeChatProvider{
		name:      "fake-chat",
		model:     "qwen-coder",
		localOnly: true,
		resp: chat.ChatResponse{
			CallID:   "call-123",
			Content:  `{"verdict":"APPROVE","summary":"ok","criteria":[],"findings":[],"feedback":""}`,
			Model:    "qwen-coder-2",
			Usage:    meter.Usage{InputTokens: 42, OutputTokens: 18},
			Duration: 25 * time.Millisecond,
		},
	}

	b, err := NewChatBackend(fp, WithTemperature(0.1), WithSeed(7), WithMaxTokens(512))
	if err != nil {
		t.Fatalf("NewChatBackend failed: %v", err)
	}
	if b.Name() != "fake-chat" || b.Model() != "qwen-coder" || !b.LocalOnly() {
		t.Fatalf("unexpected backend metadata: name=%q model=%q local=%v", b.Name(), b.Model(), b.LocalOnly())
	}

	schema := ReviewVerdictSchema()
	res, err := b.Invoke(context.Background(), Invocation{
		SystemPrompt: "sys prompt",
		UserPrompt:   "user prompt",
		JSONSchema:   schema,
	})
	if err != nil {
		t.Fatalf("Invoke failed: %v", err)
	}

	if len(fp.lastReq.Messages) != 2 {
		t.Fatalf("got %d messages, want 2", len(fp.lastReq.Messages))
	}
	if fp.lastReq.Messages[0].Role != chat.RoleSystem || fp.lastReq.Messages[0].Content != "sys prompt" {
		t.Errorf("unexpected system message: %+v", fp.lastReq.Messages[0])
	}
	if fp.lastReq.Messages[1].Role != chat.RoleUser || fp.lastReq.Messages[1].Content != "user prompt" {
		t.Errorf("unexpected user message: %+v", fp.lastReq.Messages[1])
	}
	if !fp.lastReq.JSONMode {
		t.Error("expected JSONMode=true")
	}
	if fp.lastReq.JSONSchema["type"] != "object" {
		t.Errorf("expected JSONSchema forwarded, got %+v", fp.lastReq.JSONSchema)
	}
	if fp.lastReq.Temperature == nil || *fp.lastReq.Temperature != 0.1 {
		t.Errorf("expected Temperature=0.1, got %v", fp.lastReq.Temperature)
	}
	if fp.lastReq.Seed == nil || *fp.lastReq.Seed != 7 {
		t.Errorf("expected Seed=7, got %v", fp.lastReq.Seed)
	}
	if fp.lastReq.MaxTokens != 512 {
		t.Errorf("expected MaxTokens=512, got %d", fp.lastReq.MaxTokens)
	}

	if res.Provider != "fake-chat" || res.Model != "qwen-coder-2" || res.CallID != "call-123" {
		t.Errorf("unexpected result metadata: %+v", res)
	}
	if res.Usage.TotalTokens != 60 {
		t.Errorf("expected normalized TotalTokens=60, got %+v", res.Usage)
	}
	if res.Duration != 25*time.Millisecond {
		t.Errorf("expected Duration=25ms, got %v", res.Duration)
	}
}

func TestChatBackendPropagatesProviderError(t *testing.T) {
	wantErr := errors.New("boom")
	fp := &fakeChatProvider{name: "fake-chat", err: wantErr}
	b, err := NewChatBackend(fp)
	if err != nil {
		t.Fatalf("NewChatBackend failed: %v", err)
	}
	if _, err := b.Invoke(context.Background(), Invocation{UserPrompt: "diff"}); !errors.Is(err, wantErr) {
		t.Fatalf("got err=%v, want %v", err, wantErr)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

func TestChatBackendWithHTTPTestServer(t *testing.T) {
	var capturedBody map[string]any
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if err := json.Unmarshal(raw, &capturedBody); err != nil {
			t.Errorf("unmarshal body: %v", err)
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"model": "local-test-model",
			"choices": [{"message": {"content": "{\"verdict\":\"APPROVE\",\"summary\":\"clean\",\"criteria\":[],\"findings\":[],\"feedback\":\"\"}"}}],
			"usage": {"prompt_tokens": 100, "completion_tokens": 25}
		}`))
	})

	// Route HTTP requests directly through httptest.ResponseRecorder so the
	// full OpenAI-compatible wire serialization path is exercised without
	// binding a loopback TCP socket in restricted sandboxes.
	httpClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, r)
			return rec.Result(), nil
		}),
	}

	provider, err := chat.NewOpenAICompat(chat.OpenAICompatConfig{
		Name:       "local-openai",
		Model:      "local-test-model",
		Endpoint:   "http://127.0.0.1:11434",
		LocalOnly:  true,
		HTTPClient: httpClient,
	})
	if err != nil {
		t.Fatalf("NewOpenAICompat failed: %v", err)
	}

	b, err := NewChatBackend(provider, WithTemperature(0), WithSeed(42))
	if err != nil {
		t.Fatalf("NewChatBackend failed: %v", err)
	}

	res, err := b.Invoke(context.Background(), Invocation{
		SystemPrompt: "Review carefully",
		UserPrompt:   "```diff\n+ok\n```",
		JSONSchema:   ReviewVerdictSchema(),
	})
	if err != nil {
		t.Fatalf("Invoke failed: %v", err)
	}

	if capturedBody["seed"] != float64(42) {
		t.Errorf("expected seed=42 in HTTP request, got %#v", capturedBody["seed"])
	}
	if capturedBody["temperature"] != float64(0) {
		t.Errorf("expected temperature=0 in HTTP request, got %#v", capturedBody["temperature"])
	}
	if _, ok := capturedBody["response_format"].(map[string]any); !ok {
		t.Errorf("expected response_format object in HTTP request, got %#v", capturedBody["response_format"])
	}
	if res.CallID == "" {
		t.Error("expected non-empty CallID from OpenAICompat provider")
	}
	if res.Provider != "local-openai" || res.Model != "local-test-model" {
		t.Errorf("unexpected result provider/model: %+v", res)
	}
	if res.Usage.TotalTokens != 125 {
		t.Errorf("expected TotalTokens=125, got %+v", res.Usage)
	}
}

func TestNewAgentBackendRejectsNilRunner(t *testing.T) {
	if _, err := NewAgentBackend(nil); err == nil {
		t.Fatal("expected error for nil agent.Runner")
	}
}

func TestAgentBackendUsesModePlanWorkdirAndSchema(t *testing.T) {
	var gotWorkdir string
	var gotStdin string
	var gotArgs []string

	runner, err := agent.NewGeneric(
		agent.GenericConfig{
			Name:         "fake-agent",
			Binary:       "fake-cli",
			ArgsTemplate: []string{"--mode", "{{mode}}", "--schema", "{{schema_path}}"},
			StdinMode:    true,
			OutputParser: "json",
			LocalOnly:    true,
		},
		agent.WithExec(func(_ context.Context, workdir, stdin, _ string, args ...string) ([]byte, error) {
			gotWorkdir = workdir
			gotStdin = stdin
			gotArgs = append([]string(nil), args...)
			return []byte(`{
				"structured_output": {
					"verdict": "REQUEST_CHANGES",
					"summary": "needs test",
					"criteria": [],
					"findings": [],
					"feedback": "add edge test"
				},
				"usage": {"input_tokens": 30, "output_tokens": 20}
			}`), nil
		}),
	)
	if err != nil {
		t.Fatalf("NewGeneric failed: %v", err)
	}

	b, err := NewAgentBackend(runner, WithAgentModel("claude-sonnet"))
	if err != nil {
		t.Fatalf("NewAgentBackend failed: %v", err)
	}
	if b.Name() != "fake-agent" || b.Model() != "claude-sonnet" || !b.LocalOnly() {
		t.Fatalf("unexpected metadata: name=%q model=%q local=%v", b.Name(), b.Model(), b.LocalOnly())
	}

	res, err := b.Invoke(context.Background(), Invocation{
		SystemPrompt: "SYSTEM INSTRUCTIONS",
		UserPrompt:   "USER DIFF",
		JSONSchema:   ReviewVerdictSchema(),
		Workdir:      "/tmp/target-repo",
	})
	if err != nil {
		t.Fatalf("Invoke failed: %v", err)
	}

	if gotWorkdir != "/tmp/target-repo" {
		t.Errorf("workdir = %q, want /tmp/target-repo", gotWorkdir)
	}
	if !strings.Contains(gotStdin, "SYSTEM INSTRUCTIONS") || !strings.Contains(gotStdin, "USER DIFF") {
		t.Errorf("combined prompt missing parts: %q", gotStdin)
	}
	if len(gotArgs) != 4 || gotArgs[0] != "--mode" || gotArgs[1] != string(agent.ModePlan) || gotArgs[2] != "--schema" || gotArgs[3] == "" {
		t.Errorf("unexpected CLI args: %#v", gotArgs)
	}
	if res.CallID == "" {
		t.Error("expected non-empty CallID from agent.Runner")
	}
	if res.Provider != "fake-agent" || res.Model != "claude-sonnet" {
		t.Errorf("unexpected result provider/model: %+v", res)
	}
	if res.Usage.TotalTokens != 50 {
		t.Errorf("expected TotalTokens=50, got %+v", res.Usage)
	}
	if !strings.Contains(res.Content, "REQUEST_CHANGES") {
		t.Errorf("unexpected content: %q", res.Content)
	}
}

func TestAgentBackendPopulatesModelFromRunnerAndAllowsOverride(t *testing.T) {
	runner, err := agent.NewGeneric(
		agent.GenericConfig{
			Name:         "agent-with-model",
			Binary:       "fake-cli",
			Model:        "gemini-2.5-pro",
			ArgsTemplate: []string{"--mode", "{{mode}}"},
			StdinMode:    true,
			OutputParser: "json",
			LocalOnly:    true,
		},
		agent.WithExec(func(_ context.Context, _, _, _ string, _ ...string) ([]byte, error) {
			return []byte(`{"result":"ok"}`), nil
		}),
	)
	if err != nil {
		t.Fatalf("NewGeneric failed: %v", err)
	}

	// Without WithAgentModel, AgentBackend inherits runner.Model().
	b, err := NewAgentBackend(runner)
	if err != nil {
		t.Fatalf("NewAgentBackend failed: %v", err)
	}
	if b.Model() != "gemini-2.5-pro" {
		t.Fatalf("Model() = %q, want gemini-2.5-pro", b.Model())
	}
	res, err := b.Invoke(context.Background(), Invocation{UserPrompt: "diff"})
	if err != nil {
		t.Fatalf("Invoke failed: %v", err)
	}
	if res.Model != "gemini-2.5-pro" {
		t.Errorf("res.Model = %q, want gemini-2.5-pro", res.Model)
	}

	// WithAgentModel("") preserves runner.Model() instead of clearing it.
	bEmptyOpt, err := NewAgentBackend(runner, WithAgentModel("   "))
	if err != nil {
		t.Fatalf("NewAgentBackend(empty opt) failed: %v", err)
	}
	if bEmptyOpt.Model() != "gemini-2.5-pro" {
		t.Errorf("Model() with blank WithAgentModel = %q, want gemini-2.5-pro", bEmptyOpt.Model())
	}

	// Non-empty WithAgentModel still overrides runner.Model().
	bOverride, err := NewAgentBackend(runner, WithAgentModel("claude-sonnet"))
	if err != nil {
		t.Fatalf("NewAgentBackend(override) failed: %v", err)
	}
	if bOverride.Model() != "claude-sonnet" {
		t.Errorf("Model() with override = %q, want claude-sonnet", bOverride.Model())
	}
}
