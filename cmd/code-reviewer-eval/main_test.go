package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"softwares.drimotta.dev/code-reviewer/evals"
	"softwares.drimotta.dev/code-reviewer/review"
)

type fakeLiveBackend struct {
	name      string
	model     string
	localOnly bool
	verdict   review.VerdictStatus
}

func (f *fakeLiveBackend) Name() string    { return f.name }
func (f *fakeLiveBackend) Model() string   { return f.model }
func (f *fakeLiveBackend) LocalOnly() bool { return f.localOnly }

func (f *fakeLiveBackend) Invoke(_ context.Context, _ review.Invocation) (review.Result, error) {
	raw, err := json.Marshal(map[string]any{
		"verdict":  f.verdict,
		"summary":  "fake live verdict",
		"criteria": []any{},
		"findings": []any{},
		"feedback": "",
	})
	if err != nil {
		return review.Result{}, err
	}
	return review.Result{
		Content:  string(raw),
		Provider: f.name,
		Model:    f.model,
	}, nil
}

func TestDefaultOfflineMarkdownExecution(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), nil, &stdout, &stderr, runDeps{})
	if code != 0 {
		t.Fatalf("exit code = %d, want 0; stderr:\n%s", code, stderr.String())
	}
	out := stdout.String()
	for _, want := range []string{"# Eval Suite Report", "offline-scripted", "7/7 passed", "PASS"} {
		if !strings.Contains(out, want) {
			t.Errorf("stdout missing %q:\n%s", want, out)
		}
	}
}

func TestOfflineJSONFormatExecution(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"--format", "json"}, &stdout, &stderr, runDeps{})
	if code != 0 {
		t.Fatalf("exit code = %d, want 0; stderr:\n%s", code, stderr.String())
	}
	var summary evals.SuiteSummary
	if err := json.Unmarshal(stdout.Bytes(), &summary); err != nil {
		t.Fatalf("invalid json output: %v\n%s", err, stdout.String())
	}
	if !summary.AllPassed() || summary.Total != 7 || summary.Passed != 7 || summary.Failed != 0 {
		t.Errorf("unexpected summary: %+v", summary)
	}
}

func TestRejectsInvalidFormatAndLiveFlagsWithoutLive(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want string
	}{
		{name: "invalid format", args: []string{"--format", "yaml"}, want: "unsupported --format"},
		{name: "provider without live", args: []string{"--provider", "agy"}, want: "--live"},
		{name: "providers-file without live", args: []string{"--providers-file", "/tmp/p.yml"}, want: "--live"},
		{name: "allow-remote without live", args: []string{"--allow-remote"}, want: "--live"},
		{name: "audit-jsonl without live", args: []string{"--audit-jsonl", "/tmp/audit.jsonl"}, want: "--live"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := run(context.Background(), tc.args, &stdout, &stderr, runDeps{})
			if code == 0 {
				t.Fatalf("expected non-zero exit for args %v", tc.args)
			}
			if !strings.Contains(stderr.String(), tc.want) {
				t.Errorf("stderr %q missing %q", stderr.String(), tc.want)
			}
		})
	}
}

func TestLiveFlagWiringAndPresets(t *testing.T) {
	var gotOpts evals.LiveOptions
	deps := runDeps{
		buildLive: func(opts evals.LiveOptions) (review.Backend, func() error, error) {
			gotOpts = opts
			return evals.NewOfflineBackend(), func() error { return nil }, nil
		},
	}

	// Ollama qwen3-coder preset without --allow-remote.
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{
		"--live",
		"--provider", "ollama-qwen3-coder",
		"--providers-file", "/tmp/llm-providers.yml",
		"--format", "json",
	}, &stdout, &stderr, deps)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0; stderr:\n%s", code, stderr.String())
	}
	if gotOpts.Provider != "ollama-qwen3-coder" || gotOpts.ProvidersFile != "/tmp/llm-providers.yml" || gotOpts.AllowRemote {
		t.Errorf("unexpected ollama LiveOptions: %+v", gotOpts)
	}

	// Agy preset with --allow-remote.
	stdout.Reset()
	stderr.Reset()
	code = run(context.Background(), []string{
		"--live",
		"--provider", "agy",
		"--providers-file", "/tmp/llm-providers.yml",
		"--allow-remote",
		"--audit-jsonl", "/tmp/audit.jsonl",
		"--format", "md",
	}, &stdout, &stderr, deps)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0; stderr:\n%s", code, stderr.String())
	}
	if gotOpts.Provider != "agy" || !gotOpts.AllowRemote || gotOpts.AuditJSONL != "/tmp/audit.jsonl" {
		t.Errorf("unexpected agy LiveOptions: %+v", gotOpts)
	}
}

func TestExitsNonZeroWhenEvalFailsAndPrintsReport(t *testing.T) {
	deps := runDeps{
		buildLive: func(_ evals.LiveOptions) (review.Backend, func() error, error) {
			return &fakeLiveBackend{
				name:      "always-approve",
				model:     "bad-model",
				localOnly: true,
				verdict:   review.VerdictApprove,
			}, func() error { return nil }, nil
		},
	}

	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"--live", "--format", "json"}, &stdout, &stderr, deps)
	if code == 0 {
		t.Fatal("expected non-zero exit when eval scenarios fail")
	}

	var summary evals.SuiteSummary
	if err := json.Unmarshal(stdout.Bytes(), &summary); err != nil {
		t.Fatalf("expected valid JSON report even on failure: %v\n%s", err, stdout.String())
	}
	if summary.AllPassed() || summary.Failed != 2 {
		t.Errorf("expected 2 failures, got: %+v", summary)
	}
}

func TestLiveInvalidConfigAndBlockedAgyReturnNonZero(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing.yml")
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"--live", "--providers-file", missing}, &stdout, &stderr, runDeps{})
	if code == 0 {
		t.Fatal("expected non-zero exit for missing providers file")
	}

	cfgPath := filepath.Join(t.TempDir(), "llm-providers.yml")
	yamlBody := "default: agy\nproviders:\n  agy:\n    kind: agy\n    model: gemini-2.5-pro\n"
	if err := os.WriteFile(cfgPath, []byte(yamlBody), 0o600); err != nil {
		t.Fatalf("write providers file: %v", err)
	}

	stdout.Reset()
	stderr.Reset()
	code = run(context.Background(), []string{"--live", "--provider", "agy", "--providers-file", cfgPath}, &stdout, &stderr, runDeps{})
	if code == 0 {
		t.Fatal("expected non-zero exit for agy without --allow-remote")
	}
	if !strings.Contains(stderr.String(), "local-only") {
		t.Errorf("expected privacy error on stderr, got: %s", stderr.String())
	}
}

func TestHelpListsOllamaAndAgyPresetExamples(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"--help"}, &stdout, &stderr, runDeps{})
	if code != 0 {
		t.Fatalf("exit code = %d, want 0; stderr:\n%s", code, stderr.String())
	}
	help := stdout.String() + stderr.String()
	for _, want := range []string{"ollama-qwen3-coder", "qwen3-coder", "agy", "--allow-remote", "--providers-file", "--format"} {
		if !strings.Contains(help, want) {
			t.Errorf("help text missing %q:\n%s", want, help)
		}
	}
}
