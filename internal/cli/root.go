// Package cli implements the Cobra command-line interface for code-reviewer,
// wiring review, mcp, doctor, and init subcommands on top of gitdiff,
// internal/config, internal/mcp, and package review.
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"softwares.drimotta.dev/code-reviewer/gitdiff"
	"softwares.drimotta.dev/code-reviewer/internal/config"
	"softwares.drimotta.dev/code-reviewer/internal/mcp"
	"softwares.drimotta.dev/code-reviewer/review"
	llmcfg "softwares.drimotta.dev/llm-connector/config"
)

// ProviderOptions captures the shared provider and privacy flags passed to
// review, mcp, and doctor commands.
type ProviderOptions struct {
	Provider      string
	ProvidersFile string
	AllowRemote   bool
	AuditJSONL    string
}

// Dependencies holds injectable factories so CLI unit tests run without
// touching real network providers or process environment variables.
type Dependencies struct {
	BackendFactory func(ctx context.Context, opts ProviderOptions) (review.Backend, func() error, error)
	DoctorFunc     func(ctx context.Context, opts ProviderOptions) (config.DoctorReport, error)
	EnvLookup      llmcfg.EnvLookup
	HomeDir        string
}

// NewRootCmd returns the production Cobra root command wired with default
// config-backed provider and doctor implementations.
func NewRootCmd() *cobra.Command {
	return NewRootCmdWithDeps(Dependencies{})
}

// NewRootCmdWithDeps constructs the Cobra root command using deps for backend
// creation, health diagnostics, and XDG path resolution.
func NewRootCmdWithDeps(deps Dependencies) *cobra.Command {
	if deps.BackendFactory == nil {
		deps.BackendFactory = func(_ context.Context, opts ProviderOptions) (review.Backend, func() error, error) {
			cfg, err := config.Load(opts.ProvidersFile, deps.EnvLookup, deps.HomeDir)
			if err != nil {
				return nil, nil, err
			}
			return config.BuildBackend(cfg, config.BuildOptions{
				Provider:    opts.Provider,
				AllowRemote: opts.AllowRemote,
				AuditJSONL:  opts.AuditJSONL,
				EnvLookup:   deps.EnvLookup,
			})
		}
	}
	if deps.DoctorFunc == nil {
		deps.DoctorFunc = func(ctx context.Context, opts ProviderOptions) (config.DoctorReport, error) {
			cfg, err := config.Load(opts.ProvidersFile, deps.EnvLookup, deps.HomeDir)
			if err != nil {
				return config.DoctorReport{}, err
			}
			return config.Doctor(ctx, cfg, config.BuildOptions{
				Provider:    opts.Provider,
				AllowRemote: opts.AllowRemote,
				AuditJSONL:  opts.AuditJSONL,
				EnvLookup:   deps.EnvLookup,
			}), nil
		}
	}

	var shared ProviderOptions
	root := &cobra.Command{
		Use:           "code-reviewer",
		Short:         "Structured LLM-powered code review CLI and MCP server",
		SilenceUsage:  true,
	}

	pf := root.PersistentFlags()
	pf.StringVar(&shared.Provider, "provider", "", "provider profile name from llm-providers.yml")
	pf.StringVar(&shared.ProvidersFile, "providers-file", "", "explicit path to llm-providers.yml")
	pf.BoolVar(&shared.AllowRemote, "allow-remote", false, "allow non-local providers and external coding-agent CLIs")
	pf.StringVar(&shared.AuditJSONL, "audit-jsonl", "", "append llm-connector CallEvent audit records as JSONL")

	root.AddCommand(
		newReviewCmd(&shared, deps),
		newMCPCmd(&shared, deps),
		newDoctorCmd(&shared, deps),
		newInitCmd(&shared, deps),
	)
	return root
}

func newReviewCmd(shared *ProviderOptions, deps Dependencies) *cobra.Command {
	var (
		repo          string
		base          string
		head          string
		staged        bool
		diffSource    string
		criteria      []string
		planPath      string
		verifyPath    string
		reReview      bool
		instructions  string
		format        string
		failOnChanges bool
	)

	cmd := &cobra.Command{
		Use:   "review",
		Short: "Review a git diff or raw patch and emit a structured verdict",
		RunE: func(cmd *cobra.Command, _ []string) error {
			var err error
			format, err = normalizeFormat(format)
			if err != nil {
				return err
			}
			if diffSource != "" && (staged || base != "" || head != "") {
				return fmt.Errorf("cannot combine --diff with --staged, --base, or --head")
			}

			ctx := commandContext(cmd)

			diff, workdir, err := loadReviewDiff(ctx, cmd.InOrStdin(), diffSource, gitdiff.Options{
				Repo:   repo,
				Base:   base,
				Head:   head,
				Staged: staged,
			})
			if err != nil {
				return err
			}

			req := review.Request{
				Diff:              diff,
				IsReReview:        reReview,
				Workdir:           workdir,
				ExtraInstructions: instructions,
			}
			for i, desc := range criteria {
				if strings.TrimSpace(desc) == "" {
					continue
				}
				req.Criteria = append(req.Criteria, review.Criterion{
					ID:          fmt.Sprintf("ac-%d", i+1),
					Description: desc,
					Source:      "cli",
				})
			}

			if strings.TrimSpace(planPath) != "" {
				plan, err := loadPlanSummary(planPath)
				if err != nil {
					return err
				}
				req.Plan = plan
			}
			if strings.TrimSpace(verifyPath) != "" {
				results, err := loadVerificationResults(verifyPath)
				if err != nil {
					return err
				}
				req.VerificationResults = results
			}

			backend, cleanup, err := deps.BackendFactory(ctx, *shared)
			if err != nil {
				return err
			}
			if cleanup != nil {
				defer func() { _ = cleanup() }()
			}

			reviewer, err := review.NewReviewer(backend)
			if err != nil {
				return err
			}

			verdict, err := reviewer.Review(ctx, req)
			if err != nil {
				return err
			}

			if err := writeVerdict(cmd.OutOrStdout(), verdict, format); err != nil {
				return err
			}
			if failOnChanges && verdict.Verdict != review.VerdictApprove {
				return fmt.Errorf("review verdict is %s", verdict.Verdict)
			}
			return nil
		},
	}

	f := cmd.Flags()
	f.StringVar(&repo, "repo", ".", "path to git repository")
	f.StringVar(&base, "base", "", "base git ref for commit range diff")
	f.StringVar(&head, "head", "", "head git ref for commit range diff")
	f.BoolVar(&staged, "staged", false, "review staged changes only")
	f.StringVar(&diffSource, "diff", "", "read unified diff from file path or '-' for stdin")
	// Use StringArrayVar rather than StringSliceVar so commas inside an
	// acceptance criterion are preserved verbatim.
	f.StringArrayVar(&criteria, "ac", nil, "acceptance criterion to evaluate (repeatable)")
	f.StringVar(&planPath, "plan", "", "path to plan summary JSON or plain-text file")
	f.StringVar(&verifyPath, "verify-json", "", "path to JSON file containing VerificationResult array or object")
	f.BoolVar(&reReview, "re-review", false, "run post-refactor re-review mode")
	f.StringVar(&instructions, "instructions", "", "extra review instructions")
	f.StringVar(&format, "format", "md", "output format: md or json")
	f.BoolVar(&failOnChanges, "fail-on-changes", false, "exit non-zero when verdict is not APPROVE")
	return cmd
}

func newMCPCmd(shared *ProviderOptions, deps Dependencies) *cobra.Command {
	return &cobra.Command{
		Use:   "mcp",
		Short: "Run the line-delimited JSON-RPC 2.0 stdio MCP server",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := commandContext(cmd)
			srv := mcp.NewServer(mcp.Options{
				DefaultProvider: shared.Provider,
				ProvidersFile:   shared.ProvidersFile,
				AllowRemote:     shared.AllowRemote,
				AuditJSONL:      shared.AuditJSONL,
				BackendFactory: func(ctx context.Context, opts mcp.ProviderOptions) (review.Backend, func() error, error) {
					return deps.BackendFactory(ctx, ProviderOptions{
						Provider:      opts.Provider,
						ProvidersFile: opts.ProvidersFile,
						AllowRemote:   opts.AllowRemote,
						AuditJSONL:    opts.AuditJSONL,
					})
				},
				DoctorFunc: func(ctx context.Context, opts mcp.ProviderOptions) (any, error) {
					return deps.DoctorFunc(ctx, ProviderOptions{
						Provider:      opts.Provider,
						ProvidersFile: opts.ProvidersFile,
						AllowRemote:   opts.AllowRemote,
					})
				},
			})
			return srv.Serve(ctx, cmd.InOrStdin(), cmd.OutOrStdout())
		},
	}
}

func newDoctorCmd(shared *ProviderOptions, deps Dependencies) *cobra.Command {
	var format string
	cmd := &cobra.Command{
		Use:   "doctor",
		Short: "Validate provider configuration, privacy policy, and connectivity",
		RunE: func(cmd *cobra.Command, _ []string) error {
			var err error
			format, err = normalizeFormat(format)
			if err != nil {
				return err
			}
			ctx := commandContext(cmd)
			report, err := deps.DoctorFunc(ctx, *shared)
			if err != nil {
				return err
			}
			if err := writeDoctorReport(cmd.OutOrStdout(), report, format); err != nil {
				return err
			}
			if !report.Healthy {
				if report.Error != "" {
					return fmt.Errorf("doctor check failed for %q: %s", report.Provider, report.Error)
				}
				return fmt.Errorf("doctor check failed for %q", report.Provider)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&format, "format", "md", "output format: md or json")
	return cmd
}

func newInitCmd(shared *ProviderOptions, deps Dependencies) *cobra.Command {
	var (
		outPath string
		force   bool
	)
	cmd := &cobra.Command{
		Use:   "init",
		Short: "Write a starter local-only llm-providers.yml configuration file",
		RunE: func(cmd *cobra.Command, _ []string) error {
			target := strings.TrimSpace(outPath)
			if target == "" {
				target = strings.TrimSpace(shared.ProvidersFile)
			}
			if target == "" {
				var err error
				target, err = config.DefaultConfigPath(deps.EnvLookup, deps.HomeDir)
				if err != nil {
					return err
				}
			}
			if !force {
				if _, err := os.Stat(target); err == nil {
					return fmt.Errorf("config file %q already exists (pass --force to overwrite)", target)
				} else if !errors.Is(err, os.ErrNotExist) {
					return err
				}
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return fmt.Errorf("create config directory: %w", err)
			}
			if err := os.WriteFile(target, []byte(config.StarterConfigYAML()), 0o600); err != nil {
				return fmt.Errorf("write config file %q: %w", target, err)
			}
			_, err := fmt.Fprintf(cmd.OutOrStdout(), "Wrote starter config to %s\n", target)
			return err
		},
	}
	cmd.Flags().StringVar(&outPath, "out", "", "target path for starter llm-providers.yml")
	cmd.Flags().BoolVar(&force, "force", false, "overwrite an existing configuration file")
	return cmd
}

func loadReviewDiff(ctx context.Context, stdin io.Reader, diffSource string, gitOpts gitdiff.Options) (review.Diff, string, error) {
	if diffSource == "" {
		res, err := gitdiff.Collect(ctx, gitOpts)
		if err != nil {
			return review.Diff{}, "", err
		}
		return review.Diff{
			Patch:     res.Patch,
			BaseRef:   res.BaseRef,
			HeadRef:   res.HeadRef,
			Files:     res.Files,
			Truncated: res.Truncated,
		}, gitOpts.Repo, nil
	}

	var (
		raw []byte
		err error
	)
	if diffSource == "-" {
		raw, err = io.ReadAll(stdin)
		if err != nil {
			return review.Diff{}, "", fmt.Errorf("read diff from stdin: %w", err)
		}
	} else {
		raw, err = os.ReadFile(diffSource)
		if err != nil {
			return review.Diff{}, "", fmt.Errorf("read diff file %q: %w", diffSource, err)
		}
	}
	return review.Diff{Patch: string(raw)}, "", nil
}

func loadPlanSummary(path string) (*review.PlanSummary, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read plan file %q: %w", path, err)
	}
	trimmed := strings.TrimSpace(string(raw))
	if strings.HasPrefix(trimmed, "{") {
		var plan review.PlanSummary
		if err := json.Unmarshal([]byte(trimmed), &plan); err != nil {
			return nil, fmt.Errorf("parse plan json %q: %w", path, err)
		}
		return &plan, nil
	}
	return &review.PlanSummary{Summary: trimmed}, nil
}

func loadVerificationResults(path string) ([]review.VerificationResult, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read verify json %q: %w", path, err)
	}
	trimmed := strings.TrimSpace(string(raw))
	if strings.HasPrefix(trimmed, "[") {
		var list []review.VerificationResult
		if err := json.Unmarshal([]byte(trimmed), &list); err != nil {
			return nil, fmt.Errorf("parse verify json array %q: %w", path, err)
		}
		return list, nil
	}
	var single review.VerificationResult
	if err := json.Unmarshal([]byte(trimmed), &single); err != nil {
		return nil, fmt.Errorf("parse verify json object %q: %w", path, err)
	}
	return []review.VerificationResult{single}, nil
}

func writeVerdict(w io.Writer, v review.Verdict, format string) error {
	if format == "json" {
		return writeJSON(w, v)
	}

	var b strings.Builder
	fmt.Fprintf(&b, "# Review Verdict: %s\n\n", v.Verdict)
	if v.Summary != "" {
		fmt.Fprintf(&b, "%s\n\n", v.Summary)
	}
	fmt.Fprintf(&b, "- **Verdict ID:** `%s`\n", v.ID)
	if v.Provider != "" || v.Model != "" {
		fmt.Fprintf(&b, "- **Provider / Model:** `%s` / `%s`\n", v.Provider, v.Model)
	}
	if v.Usage.TotalTokens > 0 {
		fmt.Fprintf(&b, "- **Tokens:** %d (in: %d, out: %d)\n", v.Usage.TotalTokens, v.Usage.InputTokens, v.Usage.OutputTokens)
	}

	if len(v.Criteria) > 0 {
		b.WriteString("\n## Acceptance Criteria\n\n")
		for _, c := range v.Criteria {
			label := c.Description
			if label == "" {
				label = c.ID
			}
			fmt.Fprintf(&b, "- **[%s]** %s", c.Status, label)
			if c.Evidence != "" {
				fmt.Fprintf(&b, " — %s", c.Evidence)
			}
			b.WriteByte('\n')
		}
	}

	if len(v.Findings) > 0 {
		b.WriteString("\n## Findings\n\n")
		for _, f := range v.Findings {
			loc := f.File
			if f.Line > 0 {
				loc = fmt.Sprintf("%s:%d", f.File, f.Line)
			}
			prefix := string(f.Severity)
			if prefix == "" {
				prefix = "INFO"
			}
			if loc != "" {
				fmt.Fprintf(&b, "- **[%s]** `%s`: ", prefix, loc)
			} else {
				fmt.Fprintf(&b, "- **[%s]** ", prefix)
			}
			if f.Title != "" {
				fmt.Fprintf(&b, "%s — ", f.Title)
			}
			b.WriteString(f.Message)
			if f.Suggestion != "" {
				fmt.Fprintf(&b, " (Suggestion: %s)", f.Suggestion)
			}
			b.WriteByte('\n')
		}
	}

	if strings.TrimSpace(v.Feedback) != "" {
		fmt.Fprintf(&b, "\n## Feedback\n\n%s\n", v.Feedback)
	}

	_, err := io.WriteString(w, b.String())
	return err
}

func writeDoctorReport(w io.Writer, r config.DoctorReport, format string) error {
	if format == "json" {
		return writeJSON(w, r)
	}
	status := "HEALTHY"
	if !r.Healthy {
		status = "UNHEALTHY"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Provider: %s (%s)\n", r.Provider, r.Kind)
	if r.Model != "" {
		fmt.Fprintf(&b, "Model: %s\n", r.Model)
	}
	fmt.Fprintf(&b, "Local-only: %t\n", r.LocalOnly)
	fmt.Fprintf(&b, "Status: %s\n", status)
	if r.Error != "" {
		fmt.Fprintf(&b, "Error: %s\n", r.Error)
	}
	_, err := io.WriteString(w, b.String())
	return err
}

func normalizeFormat(raw string) (string, error) {
	f := strings.ToLower(strings.TrimSpace(raw))
	if f != "md" && f != "json" {
		return "", fmt.Errorf("unsupported --format %q (expected md or json)", raw)
	}
	return f, nil
}

func commandContext(cmd *cobra.Command) context.Context {
	if ctx := cmd.Context(); ctx != nil {
		return ctx
	}
	return context.Background()
}

func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}
