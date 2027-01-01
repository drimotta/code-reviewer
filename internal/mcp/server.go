// Package mcp implements a line-delimited JSON-RPC 2.0 stdio Model Context
// Protocol (MCP) server exposing review_diff, review_repo, and review_doctor.
//
// It lives in internal/mcp so package review stays completely decoupled from
// transport framing and CLI configuration.
package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"runtime/debug"
	"strings"

	"softwares.drimotta.dev/code-reviewer/gitdiff"
	"softwares.drimotta.dev/code-reviewer/internal/config"
	"softwares.drimotta.dev/code-reviewer/review"
)

// ProtocolVersion is the MCP protocol revision advertised during initialize.
const ProtocolVersion = "2024-11-05"

const serverInstructions = "Use review_diff for a supplied unified diff, review_repo to collect and review git changes from a local repository, and review_doctor to verify provider configuration and health. Local-only providers run by default; pass allow_remote=true to explicitly permit remote providers or external coding-agent CLIs."

const (
	errCodeParse          = -32700
	errCodeInvalidRequest = -32600
	errCodeMethodNotFound = -32601
)

// ProviderOptions carries resolved provider configuration for a single MCP
// tool call.
type ProviderOptions struct {
	Provider      string
	ProvidersFile string
	AllowRemote   bool
	AuditJSONL    string
}

// BackendFactory builds a review.Backend and returns an idempotent cleanup
// function (to close any audit writer) for a single tool invocation.
type BackendFactory func(ctx context.Context, opts ProviderOptions) (review.Backend, func() error, error)

// DoctorFunc runs provider health diagnostics for review_doctor.
type DoctorFunc func(ctx context.Context, opts ProviderOptions) (any, error)

// Options configures a Server instance.
type Options struct {
	Name            string
	Version         string
	DefaultProvider string
	ProvidersFile   string
	AllowRemote     bool
	AuditJSONL      string
	BackendFactory  BackendFactory
	DoctorFunc      DoctorFunc
}

// Server handles line-delimited JSON-RPC 2.0 MCP requests over stdio streams.
type Server struct {
	name            string
	version         string
	defaultProvider string
	providersFile   string
	allowRemote     bool
	auditJSONL      string
	backendFactory  BackendFactory
	doctorFunc      DoctorFunc
}

// NewServer constructs an MCP Server wired with default config-backed factories
// unless custom BackendFactory or DoctorFunc hooks are provided.
func NewServer(opts Options) *Server {
	name := strings.TrimSpace(opts.Name)
	if name == "" {
		name = config.AppName
	}
	version := strings.TrimSpace(opts.Version)
	if version == "" {
		version = "0.1.0"
	}
	version = resolveServerVersion(version, debug.ReadBuildInfo)
	bf := opts.BackendFactory
	if bf == nil {
		bf = defaultBackendFactory
	}
	df := opts.DoctorFunc
	if df == nil {
		df = defaultDoctorFunc
	}
	return &Server{
		name:            name,
		version:         version,
		defaultProvider: strings.TrimSpace(opts.DefaultProvider),
		providersFile:   strings.TrimSpace(opts.ProvidersFile),
		allowRemote:     opts.AllowRemote,
		auditJSONL:      strings.TrimSpace(opts.AuditJSONL),
		backendFactory:  bf,
		doctorFunc:      df,
	}
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type toolCallParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

type toolResult struct {
	Content []toolContent `json:"content"`
	IsError bool          `json:"isError,omitempty"`
}

type toolContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type commonToolArgs struct {
	Criteria            []review.Criterion          `json:"criteria"`
	Plan                *review.PlanSummary         `json:"plan"`
	VerificationResults []review.VerificationResult `json:"verification_results"`
	PreRefactorPatch    string                      `json:"pre_refactor_patch"`
	IsReReview          bool                        `json:"is_re_review"`
	ExtraInstructions   string                      `json:"extra_instructions"`
	Workdir             string                      `json:"workdir"`
	Provider            string                      `json:"provider"`
	ProvidersFile       string                      `json:"providers_file"`
	AllowRemote         *bool                       `json:"allow_remote"`
	AuditJSONL          string                      `json:"audit_jsonl"`
}

type reviewDiffArgs struct {
	commonToolArgs
	Patch     string   `json:"patch"`
	BaseRef   string   `json:"base_ref"`
	HeadRef   string   `json:"head_ref"`
	Files     []string `json:"files"`
	Truncated bool     `json:"truncated"`
}

type reviewRepoArgs struct {
	commonToolArgs
	Repo     string `json:"repo"`
	Base     string `json:"base"`
	Head     string `json:"head"`
	Staged   bool   `json:"staged"`
	MaxBytes int    `json:"max_bytes"`
}

type doctorArgs struct {
	Provider      string `json:"provider"`
	ProvidersFile string `json:"providers_file"`
	AllowRemote   *bool  `json:"allow_remote"`
}

// Serve reads line-delimited JSON-RPC 2.0 messages from in and writes replies
// to out until EOF or context cancellation.
//
// It uses bufio.Reader.ReadBytes('\n') rather than bufio.Scanner so large
// unified diffs exceeding Scanner's 64 KiB default token limit are handled
// without failing.
func (s *Server) Serve(ctx context.Context, in io.Reader, out io.Writer) error {
	if ctx == nil {
		ctx = context.Background()
	}
	reader := bufio.NewReader(in)
	enc := json.NewEncoder(out)
	enc.SetEscapeHTML(false)

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		line, readErr := reader.ReadBytes('\n')
		if len(line) > 0 {
			trimmed := strings.TrimSpace(string(line))
			if trimmed != "" {
				if resp := s.handleLine(ctx, []byte(trimmed)); resp != nil {
					if err := enc.Encode(resp); err != nil {
						return fmt.Errorf("write mcp response: %w", err)
					}
				}
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				return nil
			}
			return fmt.Errorf("read mcp input: %w", readErr)
		}
	}
}

func (s *Server) handleLine(ctx context.Context, line []byte) *rpcResponse {
	var req rpcRequest
	if err := json.Unmarshal(line, &req); err != nil {
		return errorResponse(json.RawMessage("null"), errCodeParse, "Parse error: "+err.Error())
	}

	// JSON-RPC notifications omit the id field or pass explicit id:null and must
	// never receive a response.
	isNotification := len(req.ID) == 0 || string(bytes.TrimSpace(req.ID)) == "null"

	if req.JSONRPC != "2.0" || strings.TrimSpace(req.Method) == "" {
		if isNotification {
			return nil
		}
		return errorResponse(req.ID, errCodeInvalidRequest, "Invalid Request")
	}

	if isNotification || strings.HasPrefix(req.Method, "notifications/") {
		return nil
	}

	switch req.Method {
	case "initialize":
		return &rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"protocolVersion": ProtocolVersion,
				"capabilities": map[string]any{
					"tools": map[string]any{},
				},
				"serverInfo": map[string]any{
					"name":    s.name,
					"version": s.version,
				},
				"instructions": serverInstructions,
			},
		}
	case "tools/list":
		return &rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"tools": toolDefinitions(),
			},
		}
	case "tools/call":
		res := s.handleToolCall(ctx, req.Params)
		return &rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  res,
		}
	default:
		return errorResponse(req.ID, errCodeMethodNotFound, fmt.Sprintf("Method not found: %s", req.Method))
	}
}

func (s *Server) handleToolCall(ctx context.Context, rawParams json.RawMessage) toolResult {
	var params toolCallParams
	if err := json.Unmarshal(rawParams, &params); err != nil {
		return toolError(fmt.Errorf("invalid tools/call params: %w", err))
	}

	switch params.Name {
	case "review_diff":
		var args reviewDiffArgs
		if len(params.Arguments) > 0 {
			if err := json.Unmarshal(params.Arguments, &args); err != nil {
				return toolError(fmt.Errorf("invalid review_diff arguments: %w", err))
			}
		}
		diff := review.Diff{
			Patch:     args.Patch,
			BaseRef:   args.BaseRef,
			HeadRef:   args.HeadRef,
			Files:     args.Files,
			Truncated: args.Truncated,
		}
		return s.runReview(ctx, diff, args.commonToolArgs)

	case "review_repo":
		var args reviewRepoArgs
		if len(params.Arguments) > 0 {
			if err := json.Unmarshal(params.Arguments, &args); err != nil {
				return toolError(fmt.Errorf("invalid review_repo arguments: %w", err))
			}
		}
		collected, err := gitdiff.Collect(ctx, gitdiff.Options{
			Repo:     args.Repo,
			Base:     args.Base,
			Head:     args.Head,
			Staged:   args.Staged,
			MaxBytes: args.MaxBytes,
		})
		if err != nil {
			return toolError(err)
		}
		diff := review.Diff{
			Patch:     collected.Patch,
			BaseRef:   collected.BaseRef,
			HeadRef:   collected.HeadRef,
			Files:     collected.Files,
			Truncated: collected.Truncated,
		}
		if args.Workdir == "" {
			args.Workdir = args.Repo
		}
		return s.runReview(ctx, diff, args.commonToolArgs)

	case "review_doctor":
		var args doctorArgs
		if len(params.Arguments) > 0 {
			if err := json.Unmarshal(params.Arguments, &args); err != nil {
				return toolError(fmt.Errorf("invalid review_doctor arguments: %w", err))
			}
		}
		opts := s.resolveProviderOptions(args.Provider, args.ProvidersFile, args.AllowRemote, "")
		report, err := s.doctorFunc(ctx, opts)
		if err != nil {
			return toolError(err)
		}
		res := toolJSON(report)
		if !res.IsError && len(res.Content) > 0 && doctorReportUnhealthy(report, []byte(res.Content[0].Text)) {
			// Preserve the full JSON diagnostic payload while signalling MCP tool failure.
			res.IsError = true
		}
		return res

	default:
		return toolError(fmt.Errorf("unknown tool %q", params.Name))
	}
}

func (s *Server) runReview(ctx context.Context, diff review.Diff, args commonToolArgs) toolResult {
	opts := s.resolveProviderOptions(args.Provider, args.ProvidersFile, args.AllowRemote, args.AuditJSONL)
	backend, cleanup, err := s.backendFactory(ctx, opts)
	if err != nil {
		return toolError(err)
	}
	if cleanup != nil {
		defer func() { _ = cleanup() }()
	}

	reviewer, err := review.NewReviewer(backend)
	if err != nil {
		return toolError(err)
	}

	req := review.Request{
		Diff:                diff,
		IsReReview:          args.IsReReview,
		Workdir:             args.Workdir,
		Criteria:            args.Criteria,
		VerificationResults: args.VerificationResults,
		Plan:                args.Plan,
		ExtraInstructions:   args.ExtraInstructions,
	}
	if strings.TrimSpace(args.PreRefactorPatch) != "" {
		req.PreRefactorDiff = &review.Diff{Patch: args.PreRefactorPatch}
	}

	verdict, err := reviewer.Review(ctx, req)
	if err != nil {
		return toolError(err)
	}
	return toolJSON(verdict)
}

// resolveProviderOptions merges per-call overrides with server defaults.
// An explicit per-call allow_remote boolean overrides the server default so
// MCP clients can opt in or out per invocation when the server starts with
// fail-closed --allow-remote=false.
func (s *Server) resolveProviderOptions(provider, providersFile string, allowRemote *bool, auditJSONL string) ProviderOptions {
	p := strings.TrimSpace(provider)
	if p == "" {
		p = s.defaultProvider
	}
	pf := strings.TrimSpace(providersFile)
	if pf == "" {
		pf = s.providersFile
	}
	aj := strings.TrimSpace(auditJSONL)
	if aj == "" {
		aj = s.auditJSONL
	}
	remote := s.allowRemote
	if allowRemote != nil {
		remote = *allowRemote
	}
	return ProviderOptions{
		Provider:      p,
		ProvidersFile: pf,
		AllowRemote:   remote,
		AuditJSONL:    aj,
	}
}

// resolveServerVersion appends the embedded VCS revision build metadata when
// available so MCP clients can identify exact server builds during initialize.
func resolveServerVersion(base string, readInfo func() (*debug.BuildInfo, bool)) string {
	if readInfo == nil || strings.Contains(base, "+") {
		return base
	}
	info, ok := readInfo()
	if !ok || info == nil {
		return base
	}
	for _, setting := range info.Settings {
		if setting.Key == "vcs.revision" {
			rev := strings.TrimSpace(setting.Value)
			if rev == "" {
				return base
			}
			if len(rev) > 12 {
				rev = rev[:12]
			}
			return base + "+" + rev
		}
	}
	return base
}

// doctorReportUnhealthy reports whether a doctor result indicates an unhealthy
// provider, supporting both concrete config.DoctorReport values and generic
// JSON-encoded maps returned by custom DoctorFunc hooks.
func doctorReportUnhealthy(report any, rawJSON []byte) bool {
	switch r := report.(type) {
	case config.DoctorReport:
		return !r.Healthy
	case *config.DoctorReport:
		return r != nil && !r.Healthy
	}
	var probe struct {
		Healthy *bool `json:"healthy"`
	}
	if err := json.Unmarshal(rawJSON, &probe); err == nil && probe.Healthy != nil {
		return !*probe.Healthy
	}
	return false
}

func defaultBackendFactory(_ context.Context, opts ProviderOptions) (review.Backend, func() error, error) {
	cfg, err := config.Load(opts.ProvidersFile, nil, "")
	if err != nil {
		return nil, nil, err
	}
	return config.BuildBackend(cfg, config.BuildOptions{
		Provider:    opts.Provider,
		AllowRemote: opts.AllowRemote,
		AuditJSONL:  opts.AuditJSONL,
	})
}

func defaultDoctorFunc(ctx context.Context, opts ProviderOptions) (any, error) {
	cfg, err := config.Load(opts.ProvidersFile, nil, "")
	if err != nil {
		return nil, err
	}
	return config.Doctor(ctx, cfg, config.BuildOptions{
		Provider:    opts.Provider,
		AllowRemote: opts.AllowRemote,
	}), nil
}

func errorResponse(id json.RawMessage, code int, msg string) *rpcResponse {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	return &rpcResponse{
		JSONRPC: "2.0",
		ID:      id,
		Error:   &rpcError{Code: code, Message: msg},
	}
}

func toolJSON(v any) toolResult {
	b, err := json.Marshal(v)
	if err != nil {
		return toolError(fmt.Errorf("marshal tool result: %w", err))
	}
	return toolResult{
		Content: []toolContent{{Type: "text", Text: string(b)}},
	}
}

func toolError(err error) toolResult {
	return toolResult{
		Content: []toolContent{{Type: "text", Text: err.Error()}},
		IsError: true,
	}
}

func reviewToolProperties(specific map[string]any) map[string]any {
	props := map[string]any{
		"criteria": map[string]any{
			"type":        "array",
			"description": "Acceptance criteria to evaluate against the diff.",
			"items": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"id":          map[string]any{"type": "string", "description": "Optional criterion identifier."},
					"description": map[string]any{"type": "string", "description": "Requirement or acceptance check description."},
					"source":      map[string]any{"type": "string", "description": "Origin of the criterion (e.g. plan, spec, ticket)."},
				},
			},
		},
		"plan": map[string]any{
			"type":        "object",
			"description": "High-level task plan summary for scope and design alignment.",
			"properties": map[string]any{
				"summary":        map[string]any{"type": "string", "description": "Executive summary of the planned change."},
				"steps":          map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Planned implementation steps."},
				"affected_files": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Expected files modified by the change."},
				"risks":          map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Known risks or edge cases."},
			},
		},
		"verification_results": map[string]any{
			"type":        "array",
			"description": "Test, vet, lint, or build verification evidence.",
			"items": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"command":   map[string]any{"type": "string", "description": "Verification command executed."},
					"passed":    map[string]any{"type": "boolean", "description": "Whether the verification command succeeded."},
					"exit_code": map[string]any{"type": "integer", "description": "Process exit code."},
					"output":    map[string]any{"type": "string", "description": "Captured stdout/stderr output."},
				},
			},
		},
		"pre_refactor_patch": map[string]any{"type": "string"},
		"is_re_review":       map[string]any{"type": "boolean"},
		"extra_instructions": map[string]any{"type": "string"},
		"workdir":            map[string]any{"type": "string"},
		"provider":           map[string]any{"type": "string"},
		"providers_file":     map[string]any{"type": "string"},
		"allow_remote":       map[string]any{"type": "boolean"},
		"audit_jsonl":        map[string]any{"type": "string"},
	}
	for k, v := range specific {
		props[k] = v
	}
	return props
}

func toolDefinitions() []map[string]any {
	return []map[string]any{
		{
			"name":        "review_diff",
			"description": "Review a supplied unified diff and return a structured review verdict JSON object.",
			"inputSchema": map[string]any{
				"type":     "object",
				"required": []string{"patch"},
				"properties": reviewToolProperties(map[string]any{
					"patch":     map[string]any{"type": "string", "description": "Unified diff content to review."},
					"base_ref":  map[string]any{"type": "string"},
					"head_ref":  map[string]any{"type": "string"},
					"files":     map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"truncated": map[string]any{"type": "boolean"},
				}),
			},
		},
		{
			"name":        "review_repo",
			"description": "Collect a diff from a local git repository and return a structured review verdict JSON object.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": reviewToolProperties(map[string]any{
					"repo":      map[string]any{"type": "string", "description": "Path to the git repository."},
					"base":      map[string]any{"type": "string"},
					"head":      map[string]any{"type": "string"},
					"staged":    map[string]any{"type": "boolean"},
					"max_bytes": map[string]any{"type": "integer"},
				}),
			},
		},
		{
			"name":        "review_doctor",
			"description": "Check configuration validity, privacy policy compliance, and provider health.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"provider":       map[string]any{"type": "string"},
					"providers_file": map[string]any{"type": "string"},
					"allow_remote":   map[string]any{"type": "boolean"},
				},
			},
		},
	}
}
