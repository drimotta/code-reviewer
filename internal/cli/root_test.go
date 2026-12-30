package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"softwares.drimotta.dev/code-reviewer/internal/config"
	"softwares.drimotta.dev/code-reviewer/review"
	"softwares.drimotta.dev/llm-connector/meter"
)

type fakeBackend struct {
	name    string
	model   string
	res     review.Result
	lastInv review.Invocation
}

func (f *fakeBackend) Name() string    { return f.name }
func (f *fakeBackend) Model() string   { return f.model }
func (f *fakeBackend) LocalOnly() bool { return true }
func (f *fakeBackend) Invoke(_ context.Context, inv review.Invocation) (review.Result, error) {
	f.lastInv = inv
	return f.res, nil
}

func newTestDeps(fb *fakeBackend, docReport config.DoctorReport, envXDG string) (Dependencies, *bool) {
	cleaned := false
	deps := Dependencies{
		BackendFactory: func(context.Context, ProviderOptions) (review.Backend, func() error, error) {
			return fb, func() error {
				cleaned = true
				return nil
			}, nil
		},
		DoctorFunc: func(context.Context, ProviderOptions) (config.DoctorReport, error) {
			return docReport, nil
		},
		EnvLookup: func(key string) (string, bool) {
			if key == "XDG_CONFIG_HOME" && envXDG != "" {
				return envXDG, true
			}
			return "", false
		},
	}
	return deps, &cleaned
}

func TestReviewStdinDiffMarkdownAndAllFlags(t *testing.T) {
	fb := &fakeBackend{
		name:  "local",
		model: "qwen2.5-coder:7b",
		res: review.Result{
			Content: `{"verdict":"APPROVE","summary":"Looks solid","criteria":[{"id":"ac-1","description":"Works, even with commas","status":"PASS","evidence":"seen in diff"}],"findings":[{"severity":"NIT","file":"a.go","line":3,"title":"naming","message":"Minor naming nit","suggestion":"rename x"}],"feedback":"Keep it up"}`,
			Usage:   meter.Usage{InputTokens: 40, OutputTokens: 15},
		},
	}
	deps, cleaned := newTestDeps(fb, config.DoctorReport{}, "")

	tmp := t.TempDir()
	planPath := filepath.Join(tmp, "plan.json")
	if err := os.WriteFile(planPath, []byte(`{"summary":"Add helper","steps":["step1"],"affected_files":["a.go"]}`), 0o600); err != nil {
		t.Fatalf("write plan: %v", err)
	}
	verifyPath := filepath.Join(tmp, "verify.json")
	if err := os.WriteFile(verifyPath, []byte(`[{"command":"go test ./...","exit_code":0,"passed":true}]`), 0o600); err != nil {
		t.Fatalf("write verify: %v", err)
	}

	cmd := NewRootCmdWithDeps(deps)
	var stdout, stderr bytes.Buffer
	cmd.SetIn(strings.NewReader("diff --git a/a.go b/a.go\n+func Add() {}\n"))
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{
		"review",
		"--diff", "-",
		"--ac", "Works, even with commas",
		"--ac", "Second criterion",
		"--plan", planPath,
		"--verify-json", verifyPath,
		"--re-review",
		"--instructions", "Check edge cases",
		"--provider", "local",
		"--providers-file", filepath.Join(tmp, "llm-providers.yml"),
		"--allow-remote",
		"--audit-jsonl", filepath.Join(tmp, "audit.jsonl"),
		"--format", "md",
		"--fail-on-changes",
	})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("Execute failed: %v (stderr: %s)", err, stderr.String())
	}
	if !*cleaned {
		t.Error("expected backend cleanup to run")
	}

	out := stdout.String()
	for _, want := range []string{"APPROVE", "Looks solid", "Works, even with commas", "Minor naming nit", "Keep it up"} {
		if !strings.Contains(out, want) {
			t.Errorf("markdown output missing %q:\n%s", want, out)
		}
	}
	for _, want := range []string{"Works, even with commas", "Second criterion", "Add helper", "go test ./...", "Check edge cases"} {
		if !strings.Contains(fb.lastInv.UserPrompt, want) {
			t.Errorf("user prompt missing %q:\n%s", want, fb.lastInv.UserPrompt)
		}
	}
	if !strings.Contains(fb.lastInv.SystemPrompt, "Re-Review") {
		t.Errorf("expected re-review system prompt, got:\n%s", fb.lastInv.SystemPrompt)
	}
}

func TestReviewDiffFileJSONAndFailOnChanges(t *testing.T) {
	fb := &fakeBackend{
		name:  "local",
		model: "m1",
		res: review.Result{
			Content: `{"verdict":"REQUEST_CHANGES","summary":"Missing error check","criteria":[],"findings":[{"severity":"HIGH","file":"b.go","line":10,"message":"ignore err"}],"feedback":"Handle the error"}`,
		},
	}
	deps, _ := newTestDeps(fb, config.DoctorReport{}, "")

	diffPath := filepath.Join(t.TempDir(), "change.patch")
	if err := os.WriteFile(diffPath, []byte("+_ = doSomething()\n"), 0o600); err != nil {
		t.Fatalf("write diff: %v", err)
	}

	cmd := NewRootCmdWithDeps(deps)
	var stdout bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"review", "--diff", diffPath, "--format", "json", "--fail-on-changes"})

	err := cmd.Execute()
	if err == nil {
		t.Fatal("expected non-nil error when --fail-on-changes sees REQUEST_CHANGES")
	}

	var verdict review.Verdict
	if jerr := json.Unmarshal(stdout.Bytes(), &verdict); jerr != nil {
		t.Fatalf("expected valid JSON verdict on stdout even with --fail-on-changes: %v\n%s", jerr, stdout.String())
	}
	if verdict.Verdict != review.VerdictRequestChanges {
		t.Errorf("Verdict = %q, want REQUEST_CHANGES", verdict.Verdict)
	}
}

func TestReviewRepoStagedAndRangeFlags(t *testing.T) {
	repo := t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(),
			"GIT_CONFIG_GLOBAL=/dev/null",
			"GIT_CONFIG_NOSYSTEM=1",
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}
	run("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "x.go"), []byte("package x\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	run("add", ".")
	run("commit", "-m", "init")
	base := run("rev-parse", "HEAD")

	if err := os.WriteFile(filepath.Join(repo, "x.go"), []byte("package x\nvar One = 1\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	run("add", "x.go")
	run("commit", "-m", "second")
	head := run("rev-parse", "HEAD")

	if err := os.WriteFile(filepath.Join(repo, "x.go"), []byte("package x\nvar Staged = 2\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	run("add", "x.go")

	fb := &fakeBackend{
		name:  "local",
		model: "m1",
		res:   review.Result{Content: `{"verdict":"APPROVE","summary":"ok","criteria":[],"findings":[],"feedback":""}`},
	}
	deps, _ := newTestDeps(fb, config.DoctorReport{}, "")

	// Staged mode.
	cmd := NewRootCmdWithDeps(deps)
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetArgs([]string{"review", "--repo", repo, "--staged", "--format", "json"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("staged review failed: %v", err)
	}
	if !strings.Contains(fb.lastInv.UserPrompt, "var Staged = 2") {
		t.Errorf("expected staged diff in prompt:\n%s", fb.lastInv.UserPrompt)
	}

	// Range mode.
	cmd = NewRootCmdWithDeps(deps)
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetArgs([]string{"review", "--repo", repo, "--base", base, "--head", head, "--format", "json"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("range review failed: %v", err)
	}
	if !strings.Contains(fb.lastInv.UserPrompt, "var One = 1") || strings.Contains(fb.lastInv.UserPrompt, "var Staged = 2") {
		t.Errorf("expected range diff only in prompt:\n%s", fb.lastInv.UserPrompt)
	}
}

func TestDoctorSubcommand(t *testing.T) {
	deps, _ := newTestDeps(&fakeBackend{}, config.DoctorReport{
		Provider:  "local",
		Kind:      "ollama",
		Model:     "qwen2.5-coder:7b",
		LocalOnly: true,
		Healthy:   true,
	}, "")

	var out bytes.Buffer
	cmd := NewRootCmdWithDeps(deps)
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"doctor", "--format", "json"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("doctor healthy failed: %v", err)
	}
	if !strings.Contains(out.String(), `"healthy": true`) {
		t.Errorf("unexpected doctor JSON: %s", out.String())
	}

	// Unhealthy report returns an error.
	badDeps, _ := newTestDeps(&fakeBackend{}, config.DoctorReport{
		Provider: "remote",
		Healthy:  false,
		Error:    "blocked by policy",
	}, "")
	cmd = NewRootCmdWithDeps(badDeps)
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"doctor"})
	if err := cmd.Execute(); err == nil {
		t.Fatal("expected error for unhealthy doctor report")
	}
}

func TestInitSubcommandWritesStarterConfig(t *testing.T) {
	xdg := t.TempDir()
	deps, _ := newTestDeps(&fakeBackend{}, config.DoctorReport{}, xdg)

	var out bytes.Buffer
	cmd := NewRootCmdWithDeps(deps)
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"init"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("init failed: %v", err)
	}

	target := filepath.Join(xdg, "code-reviewer", "llm-providers.yml")
	if _, err := config.Load(target, nil, ""); err != nil {
		t.Fatalf("generated starter config invalid: %v", err)
	}

	// Second init without --force refuses to overwrite.
	cmd = NewRootCmdWithDeps(deps)
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"init"})
	if err := cmd.Execute(); err == nil {
		t.Fatal("expected init to fail when config already exists without --force")
	}
}

func TestMCPSubcommandOverStdio(t *testing.T) {
	fb := &fakeBackend{
		name:  "local",
		model: "m1",
		res:   review.Result{Content: `{"verdict":"APPROVE","summary":"ok","criteria":[],"findings":[],"feedback":""}`},
	}
	deps, _ := newTestDeps(fb, config.DoctorReport{Provider: "local", Healthy: true}, "")

	cmd := NewRootCmdWithDeps(deps)
	var out bytes.Buffer
	cmd.SetIn(strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}` + "\n"))
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"mcp"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("mcp subcommand failed: %v", err)
	}
	if !strings.Contains(out.String(), `"protocolVersion":"2024-11-05"`) {
		t.Errorf("unexpected mcp output: %s", out.String())
	}
}
