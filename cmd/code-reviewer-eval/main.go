// Command code-reviewer-eval runs the code-reviewer agentic evaluation suite
// in deterministic offline replay mode by default, or against a live provider
// configured in llm-providers.yml when --live is passed.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"softwares.drimotta.dev/code-reviewer/evals"
	"softwares.drimotta.dev/code-reviewer/review"
)

type runDeps struct {
	buildLive func(opts evals.LiveOptions) (review.Backend, func() error, error)
}

func main() {
	os.Exit(run(context.Background(), os.Args[1:], os.Stdout, os.Stderr, runDeps{}))
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer, deps runDeps) int {
	if ctx == nil {
		ctx = context.Background()
	}
	if deps.buildLive == nil {
		deps.buildLive = evals.BuildLiveBackend
	}

	var (
		live          bool
		provider      string
		providersFile string
		allowRemote   bool
		auditJSONL    string
		format        string
	)

	fs := flag.NewFlagSet("code-reviewer-eval", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.BoolVar(&live, "live", false, "run evals against a live provider from llm-providers.yml instead of offline replay")
	fs.StringVar(&provider, "provider", "", "provider profile or preset name (e.g. ollama-qwen3-coder, agy)")
	fs.StringVar(&providersFile, "providers-file", "", "explicit path to llm-providers.yml")
	fs.BoolVar(&allowRemote, "allow-remote", false, "allow non-local providers and external coding-agent CLIs (e.g. agy)")
	fs.StringVar(&auditJSONL, "audit-jsonl", "", "append llm-connector CallEvent audit records as JSONL")
	fs.StringVar(&format, "format", "md", "output format: md or json")
	fs.Usage = func() {
		printUsage(fs, stderr)
	}

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 1
	}

	normalizedFormat, err := evals.NormalizeFormat(format)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}

	// Reject live-only flags in offline mode so callers cannot mistakenly think
	// they evaluated a live provider when offline replay ran instead.
	if !live && (strings.TrimSpace(provider) != "" || strings.TrimSpace(providersFile) != "" || allowRemote || strings.TrimSpace(auditJSONL) != "") {
		fmt.Fprintln(stderr, "error: --provider, --providers-file, --allow-remote, and --audit-jsonl require --live")
		return 1
	}

	var (
		backend review.Backend
		cleanup func() error
	)
	if live {
		backend, cleanup, err = deps.buildLive(evals.LiveOptions{
			Provider:      provider,
			ProvidersFile: providersFile,
			AllowRemote:   allowRemote,
			AuditJSONL:    auditJSONL,
		})
		if err != nil {
			fmt.Fprintf(stderr, "error: build live backend: %v\n", err)
			return 1
		}
		if cleanup != nil {
			defer func() { _ = cleanup() }()
		}
	} else {
		backend = evals.NewOfflineBackend()
	}

	summary, err := evals.RunAll(ctx, backend)
	if err != nil {
		fmt.Fprintf(stderr, "error: run eval suite: %v\n", err)
		return 1
	}

	rendered, err := evals.FormatSummary(summary, normalizedFormat)
	if err != nil {
		fmt.Fprintf(stderr, "error: format eval summary: %v\n", err)
		return 1
	}
	if _, err := io.WriteString(stdout, rendered); err != nil {
		fmt.Fprintf(stderr, "error: write output: %v\n", err)
		return 1
	}
	if !summary.AllPassed() {
		return 1
	}
	return 0
}

func printUsage(fs *flag.FlagSet, w io.Writer) {
	fmt.Fprintln(w, "Usage: code-reviewer-eval [flags]")
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "Runs the code-reviewer agentic evaluation suite (offline scripted replay by default).")
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "Flags:")
	fs.PrintDefaults()
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "Examples:")
	fmt.Fprintln(w, "  # Deterministic offline replay (default)")
	fmt.Fprintln(w, "  code-reviewer-eval --format md")
	for _, p := range evals.DefaultPresets() {
		fmt.Fprintf(w, "\n  # %s\n", p.Description)
		remoteFlag := ""
		if p.RequiresAllowRemote {
			remoteFlag = " --allow-remote"
		}
		fmt.Fprintf(w, "  code-reviewer-eval --live --provider %s --providers-file llm-providers.yml%s --format json\n", p.Name, remoteFlag)
	}
}
