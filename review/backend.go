package review

import (
	"context"
	"fmt"
	"strings"
	"time"

	"softwares.drimotta.dev/llm-connector/agent"
	"softwares.drimotta.dev/llm-connector/chat"
	"softwares.drimotta.dev/llm-connector/meter"
)

// Invocation describes a single structured review call sent to a Backend.
type Invocation struct {
	SystemPrompt string
	UserPrompt   string
	JSONSchema   map[string]any
	Workdir      string
}

// Result captures the raw structured content and audit metadata returned by a
// Backend.
type Result struct {
	Content  string
	Provider string
	Model    string
	CallID   string
	Usage    meter.Usage
	Duration time.Duration
}

// Backend abstracts HTTP chat providers and external coding-agent CLIs behind
// a single interface consumed by Reviewer.
type Backend interface {
	Name() string
	Model() string
	LocalOnly() bool
	Invoke(ctx context.Context, inv Invocation) (Result, error)
}

// ChatOption configures a ChatBackend.
type ChatOption func(*ChatBackend)

// WithTemperature sets an optional sampling temperature forwarded to
// chat.Provider.
func WithTemperature(temp float64) ChatOption {
	return func(b *ChatBackend) {
		v := temp
		b.temperature = &v
	}
}

// WithSeed sets an optional deterministic decoding seed forwarded to
// chat.Provider.
func WithSeed(seed int) ChatOption {
	return func(b *ChatBackend) {
		v := seed
		b.seed = &v
	}
}

// WithMaxTokens sets an optional upper bound on generated output tokens.
func WithMaxTokens(maxTokens int) ChatOption {
	return func(b *ChatBackend) {
		if maxTokens > 0 {
			b.maxTokens = maxTokens
		}
	}
}

// ChatBackend adapts a softwares.drimotta.dev/llm-connector/chat.Provider to
// the review Backend interface.
type ChatBackend struct {
	provider    chat.Provider
	temperature *float64
	seed        *int
	maxTokens   int
}

// NewChatBackend wraps provider as a Backend enforcing JSONMode and JSONSchema
// on every invocation.
func NewChatBackend(provider chat.Provider, opts ...ChatOption) (*ChatBackend, error) {
	if provider == nil {
		return nil, fmt.Errorf("chat backend requires a non-nil chat.Provider")
	}
	b := &ChatBackend{provider: provider}
	for _, opt := range opts {
		if opt != nil {
			opt(b)
		}
	}
	return b, nil
}

// Name returns the underlying chat provider's name.
func (b *ChatBackend) Name() string {
	if b == nil || b.provider == nil {
		return ""
	}
	return b.provider.Name()
}

// Model returns the underlying chat provider's configured model identifier.
func (b *ChatBackend) Model() string {
	if b == nil || b.provider == nil {
		return ""
	}
	return b.provider.Model()
}

// LocalOnly reports whether the underlying chat provider is restricted to
// local execution.
func (b *ChatBackend) LocalOnly() bool {
	if b == nil || b.provider == nil {
		return false
	}
	return b.provider.LocalOnly()
}

// Invoke sends system and user messages with JSONMode and JSONSchema enabled
// to the wrapped chat.Provider.
func (b *ChatBackend) Invoke(ctx context.Context, inv Invocation) (Result, error) {
	if b == nil || b.provider == nil {
		return Result{}, fmt.Errorf("chat backend is not initialized")
	}

	msgs := make([]chat.Message, 0, 2)
	if inv.SystemPrompt != "" {
		msgs = append(msgs, chat.Message{
			Role:    chat.RoleSystem,
			Content: inv.SystemPrompt,
		})
	}
	msgs = append(msgs, chat.Message{
		Role:    chat.RoleUser,
		Content: inv.UserPrompt,
	})

	req := chat.ChatRequest{
		Messages:   msgs,
		JSONMode:   true,
		JSONSchema: inv.JSONSchema,
		MaxTokens:  b.maxTokens,
	}
	// Copy optional numeric pointers so downstream providers cannot mutate
	// backend configuration across concurrent reviews.
	if b.temperature != nil {
		temp := *b.temperature
		req.Temperature = &temp
	}
	if b.seed != nil {
		seed := *b.seed
		req.Seed = &seed
	}

	resp, err := b.provider.Chat(ctx, req)
	if err != nil {
		return Result{}, err
	}

	model := resp.Model
	if model == "" {
		model = b.provider.Model()
	}
	return Result{
		Content:  resp.Content,
		Provider: b.provider.Name(),
		Model:    model,
		CallID:   resp.CallID,
		Usage:    resp.Usage.Normalize(),
		Duration: resp.Duration,
	}, nil
}

// AgentOption configures an AgentBackend.
type AgentOption func(*AgentBackend)

// WithAgentModel overrides the model label reported by AgentBackend when model
// is non-empty.
//
// NewAgentBackend automatically inherits runner.Model() when configured, so
// empty overrides are ignored to avoid discarding the runner's configured model.
func WithAgentModel(model string) AgentOption {
	return func(b *AgentBackend) {
		if trimmed := strings.TrimSpace(model); trimmed != "" {
			b.model = trimmed
		}
	}
}

// AgentBackend adapts a *softwares.drimotta.dev/llm-connector/agent.Runner to
// the review Backend interface.
type AgentBackend struct {
	runner *agent.Runner
	model  string
}

// NewAgentBackend wraps runner as a read-only ModePlan Backend, automatically
// populating its model label from runner.Model() when non-empty unless
// overridden via WithAgentModel.
func NewAgentBackend(runner *agent.Runner, opts ...AgentOption) (*AgentBackend, error) {
	if runner == nil {
		return nil, fmt.Errorf("agent backend requires a non-nil agent.Runner")
	}
	b := &AgentBackend{
		runner: runner,
		model:  strings.TrimSpace(runner.Model()),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(b)
		}
	}
	return b, nil
}

// Name returns the underlying agent runner's name.
func (b *AgentBackend) Name() string {
	if b == nil || b.runner == nil {
		return ""
	}
	return b.runner.Name()
}

// Model returns the optional configured model label for the agent backend.
func (b *AgentBackend) Model() string {
	if b == nil {
		return ""
	}
	return b.model
}

// LocalOnly reports whether the underlying agent runner is restricted to local
// execution.
func (b *AgentBackend) LocalOnly() bool {
	if b == nil || b.runner == nil {
		return false
	}
	return b.runner.LocalOnly()
}

// Invoke runs the wrapped agent.Runner in ModePlan with the combined system and
// user prompt, JSONSchema, and Workdir.
func (b *AgentBackend) Invoke(ctx context.Context, inv Invocation) (Result, error) {
	if b == nil || b.runner == nil {
		return Result{}, fmt.Errorf("agent backend is not initialized")
	}

	prompt := combinePrompts(inv.SystemPrompt, inv.UserPrompt)
	resp, err := b.runner.Run(ctx, agent.Request{
		Workdir:    inv.Workdir,
		Mode:       agent.ModePlan,
		Prompt:     prompt,
		JSONSchema: inv.JSONSchema,
	})
	if err != nil {
		return Result{}, err
	}

	return Result{
		Content:  resp.Content,
		Provider: b.runner.Name(),
		Model:    b.model,
		CallID:   resp.CallID,
		Usage:    resp.Usage.Normalize(),
		Duration: resp.Duration,
	}, nil
}

func combinePrompts(systemPrompt, userPrompt string) string {
	sys := strings.TrimSpace(systemPrompt)
	usr := strings.TrimSpace(userPrompt)
	switch {
	case sys == "":
		return usr
	case usr == "":
		return sys
	default:
		return sys + "\n\n" + usr
	}
}
