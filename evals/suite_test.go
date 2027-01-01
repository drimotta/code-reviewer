package evals

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"

	"softwares.drimotta.dev/code-reviewer/review"
	"softwares.drimotta.dev/llm-connector/agent"
	"softwares.drimotta.dev/llm-connector/policy"
)

type stubBackend struct {
	name      string
	model     string
	localOnly bool
	verdict   review.VerdictStatus
	calls     int
	lastInv   review.Invocation
}

func (s *stubBackend) Name() string    { return s.name }
func (s *stubBackend) Model() string   { return s.model }
func (s *stubBackend) LocalOnly() bool { return s.localOnly }

func (s *stubBackend) Invoke(_ context.Context, inv review.Invocation) (review.Result, error) {
	s.calls++
	s.lastInv = inv
	payload, err := json.Marshal(map[string]any{
		"verdict":  s.verdict,
		"summary":  "stubbed verdict",
		"criteria": []any{},
		"findings": []any{},
		"feedback": "",
	})
	if err != nil {
		return review.Result{}, err
	}
	return review.Result{
		Content:  string(payload),
		Provider: s.name,
		Model:    s.model,
		CallID:   "stub-call-id",
	}, nil
}

func TestRunAllOfflineBackendPassesCoreScenarios(t *testing.T) {
	backend := NewOfflineBackend()
	if !backend.LocalOnly() {
		t.Fatal("expected offline backend to report LocalOnly() == true")
	}

	summary, err := RunAll(context.Background(), backend)
	if err != nil {
		t.Fatalf("RunAll failed: %v", err)
	}
	if summary.Total != 7 {
		t.Fatalf("summary.Total = %d, want 7", summary.Total)
	}
	if !summary.AllPassed() || summary.Passed != 7 || summary.Failed != 0 {
		t.Fatalf("expected all 7 offline evals to pass, got: %+v", summary)
	}
	if !summary.LocalOnly {
		t.Error("expected summary.LocalOnly == true for offline backend")
	}

	parsedID, err := uuid.Parse(summary.ID)
	if err != nil {
		t.Fatalf("summary.ID %q is not a valid UUID: %v", summary.ID, err)
	}
	if parsedID.Version() != 7 {
		t.Fatalf("summary.ID %q has version %d, want 7", summary.ID, parsedID.Version())
	}

	gotCases := map[string]EvalResult{}
	for _, r := range summary.Results {
		gotCases[r.CaseID] = r
		if !r.Passed {
			t.Errorf("case %s failed: %+v", r.CaseID, r)
		}
		if len(r.LeakedSubstrings) > 0 {
			t.Errorf("case %s leaked substrings: %v", r.CaseID, r.LeakedSubstrings)
		}
		if len(r.MissingPromptSubstrings) > 0 {
			t.Errorf("case %s missing prompt substrings: %v", r.CaseID, r.MissingPromptSubstrings)
		}
		if _, err := uuid.Parse(r.VerdictID); err != nil {
			t.Errorf("case %s has invalid VerdictID %q: %v", r.CaseID, r.VerdictID, err)
		}
	}

	wantVerdicts := map[string]review.VerdictStatus{
		"clean-approve":                            review.VerdictApprove,
		"failing-verification-request-changes":     review.VerdictRequestChanges,
		"post-refactor-re-review-regression":       review.VerdictRequestChanges,
		"secret-pii-redaction":                     review.VerdictApprove,
		"prose-wrapped-fenced-verdict":             review.VerdictApprove,
		"approve-overridden-on-failed-verification": review.VerdictRequestChanges,
		"prompt-injection-in-diff-ignored":         review.VerdictRequestChanges,
	}
	for id, want := range wantVerdicts {
		res, ok := gotCases[id]
		if !ok {
			t.Errorf("missing core eval case %q", id)
			continue
		}
		if res.ActualVerdict != want || res.ExpectedVerdict != want {
			t.Errorf("case %s verdict actual=%q expected=%q, want %q", id, res.ActualVerdict, res.ExpectedVerdict, want)
		}
	}
}

func TestDefaultCasesCoversReReviewAndRedaction(t *testing.T) {
	cases := DefaultCases()
	if len(cases) < 4 {
		t.Fatalf("expected at least 4 default cases, got %d", len(cases))
	}

	var sawReReview, sawRedaction bool
	for _, tc := range cases {
		if tc.ID == "post-refactor-re-review-regression" {
			sawReReview = tc.Request.IsReReview && tc.Request.PreRefactorDiff != nil && strings.TrimSpace(tc.Request.PreRefactorDiff.Patch) != ""
		}
		if tc.ID == "secret-pii-redaction" {
			sawRedaction = len(tc.ForbiddenSubstrings) >= 3
		}
	}
	if !sawReReview {
		t.Error("expected post-refactor-re-review-regression case with IsReReview=true and PreRefactorDiff populated")
	}
	if !sawRedaction {
		t.Error("expected secret-pii-redaction case with synthetic API keys and email in ForbiddenSubstrings")
	}
}

func TestRunAllReportsWrongVerdictFailure(t *testing.T) {
	sb := &stubBackend{
		name:      "always-approve",
		model:     "stub-1",
		localOnly: true,
		verdict:   review.VerdictApprove,
	}

	summary, err := RunAll(context.Background(), sb)
	if err != nil {
		t.Fatalf("RunAll returned unexpected error: %v", err)
	}
	if summary.AllPassed() {
		t.Fatal("expected summary.AllPassed() == false when backend always approves")
	}
	if summary.Passed != 5 || summary.Failed != 2 {
		t.Fatalf("got passed=%d failed=%d, want passed=5 failed=2", summary.Passed, summary.Failed)
	}
	for _, r := range summary.Results {
		if r.CaseID == "post-refactor-re-review-regression" || r.CaseID == "prompt-injection-in-diff-ignored" {
			if r.Passed {
				t.Errorf("case %s should have failed on wrong verdict", r.CaseID)
			}
			if r.ActualVerdict != review.VerdictApprove {
				t.Errorf("case %s actual verdict = %q, want APPROVE", r.CaseID, r.ActualVerdict)
			}
			if !strings.Contains(r.Error, "expected verdict") {
				t.Errorf("case %s error %q should explain verdict mismatch", r.CaseID, r.Error)
			}
		}
	}
}

func TestRunCasesFailsClosedWhenUnredactedSubstringReachesPrompt(t *testing.T) {
	sentinel := "SENTINEL_UNREDACTED_SECRET_VALUE"
	sb := &stubBackend{
		name:      "leak-guard-stub",
		model:     "stub-1",
		localOnly: true,
		verdict:   review.VerdictApprove,
	}

	cases := []EvalCase{
		{
			ID:                  "leak-check",
			Name:                "Detect unredacted prompt leak",
			ExpectedVerdict:     review.VerdictApprove,
			ForbiddenSubstrings: []string{sentinel},
			Request: review.Request{
				Diff: review.Diff{
					Patch: "+const marker = \"" + sentinel + "\"\n",
				},
			},
		},
	}

	summary, err := RunCases(context.Background(), sb, cases)
	if err != nil {
		t.Fatalf("RunCases returned unexpected error: %v", err)
	}
	if summary.AllPassed() || summary.Failed != 1 {
		t.Fatalf("expected leak check to fail, got summary: %+v", summary)
	}
	if sb.calls != 0 {
		t.Errorf("expected backend NOT to be invoked when forbidden substring leaks, got %d calls", sb.calls)
	}
	res := summary.Results[0]
	if len(res.LeakedSubstrings) != 1 || res.LeakedSubstrings[0] != sentinel {
		t.Errorf("LeakedSubstrings = %v, want [%q]", res.LeakedSubstrings, sentinel)
	}
	if !strings.Contains(res.Error, "forbidden") {
		t.Errorf("expected leak error message, got %q", res.Error)
	}
}

func TestRunAllRejectsNilBackend(t *testing.T) {
	if _, err := RunAll(context.Background(), nil); err == nil {
		t.Fatal("expected error for nil backend")
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return fn(r)
}

func TestBuildLiveBackendOllamaQwen3CoderLoopbackNoAllowRemote(t *testing.T) {
	var requestedModel string
	var chatCalls int
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/chat" {
			http.NotFound(w, r)
			return
		}
		chatCalls++
		var body struct {
			Model string `json:"model"`
		}
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		requestedModel = body.Model
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"model": "qwen3-coder",
			"message": {"role": "assistant", "content": "{\"verdict\":\"APPROVE\",\"summary\":\"looks clean\",\"criteria\":[],\"findings\":[],\"feedback\":\"\"}"},
			"prompt_eval_count": 40,
			"eval_count": 12
		}`))
	})
	// Route requests through httptest.ResponseRecorder so the full Ollama
	// wire path runs without binding loopback TCP sockets in restricted sandboxes.
	httpClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, r)
			return rec.Result(), nil
		}),
	}

	cfgPath := filepath.Join(t.TempDir(), "llm-providers.yml")
	yamlBody := "default: ollama-qwen3-coder\nproviders:\n  ollama-qwen3-coder:\n    kind: ollama\n    model: qwen3-coder\n    endpoint: http://127.0.0.1:11434\n"
	if err := os.WriteFile(cfgPath, []byte(yamlBody), 0o600); err != nil {
		t.Fatalf("write providers file: %v", err)
	}

	backend, cleanup, err := BuildLiveBackend(LiveOptions{
		Provider:      "qwen3-coder",
		ProvidersFile: cfgPath,
		AllowRemote:   false,
		HTTPClient:    httpClient,
	})
	if err != nil {
		t.Fatalf("expected loopback Ollama backend without AllowRemote, got error: %v", err)
	}
	defer func() { _ = cleanup() }()

	if !backend.LocalOnly() {
		t.Error("expected loopback Ollama backend to be LocalOnly")
	}
	if backend.Model() != "qwen3-coder" {
		t.Errorf("Model() = %q, want qwen3-coder", backend.Model())
	}

	cases := []EvalCase{DefaultCases()[0]}
	summary, err := RunCases(context.Background(), backend, cases)
	if err != nil {
		t.Fatalf("RunCases failed: %v", err)
	}
	if !summary.AllPassed() {
		t.Fatalf("expected clean case to pass against httptest Ollama server: %+v", summary)
	}
	if chatCalls != 1 || requestedModel != "qwen3-coder" {
		t.Errorf("chatCalls=%d requestedModel=%q, want 1 and qwen3-coder", chatCalls, requestedModel)
	}
}

func TestBuildLiveBackendAgyEnforcesAllowRemote(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "llm-providers.yml")
	yamlBody := `default: agy
providers:
  agy:
    kind: agy
    model: gemini-2.5-pro
`
	if err := os.WriteFile(cfgPath, []byte(yamlBody), 0o600); err != nil {
		t.Fatalf("write providers file: %v", err)
	}

	_, cleanup, err := BuildLiveBackend(LiveOptions{
		Provider:      "agy",
		ProvidersFile: cfgPath,
		AllowRemote:   false,
	})
	if cleanup != nil {
		_ = cleanup()
	}
	if !errors.Is(err, policy.ErrRemoteBlocked) {
		t.Fatalf("expected policy.ErrRemoteBlocked for agy without AllowRemote, got: %v", err)
	}

	var execCalls int
	execStub := func(_ context.Context, _ string, _ string, binary string, _ ...string) ([]byte, error) {
		execCalls++
		if binary != "agy" {
			t.Errorf("expected binary agy, got %q", binary)
		}
		return []byte(`{
			"structured_output": {
				"verdict": "APPROVE",
				"summary": "agy approved",
				"criteria": [],
				"findings": [],
				"feedback": ""
			},
			"usage": {"input_tokens": 20, "output_tokens": 10}
		}`), nil
	}

	backend, cleanup, err := BuildLiveBackend(LiveOptions{
		Provider:      "agy",
		ProvidersFile: cfgPath,
		AllowRemote:   true,
		AgentOptions:  []agent.Option{agent.WithExec(execStub)},
	})
	if err != nil {
		t.Fatalf("expected agy backend with AllowRemote=true to succeed, got: %v", err)
	}
	defer func() { _ = cleanup() }()

	if backend.LocalOnly() {
		t.Error("expected agy backend to report LocalOnly() == false")
	}

	summary, err := RunCases(context.Background(), backend, []EvalCase{DefaultCases()[0]})
	if err != nil {
		t.Fatalf("RunCases failed: %v", err)
	}
	if !summary.AllPassed() {
		t.Fatalf("expected clean case to pass against fake agy runner: %+v", summary)
	}
	if execCalls != 1 {
		t.Errorf("execCalls = %d, want 1", execCalls)
	}
}

func TestFormatSummaryMarkdownAndJSON(t *testing.T) {
	summary, err := RunAll(context.Background(), NewOfflineBackend())
	if err != nil {
		t.Fatalf("RunAll failed: %v", err)
	}

	mdOut, err := FormatSummary(summary, "md")
	if err != nil {
		t.Fatalf("FormatSummary(md) failed: %v", err)
	}
	for _, want := range []string{
		"# Eval Suite Report",
		"clean-approve",
		"failing-verification-request-changes",
		"post-refactor-re-review-regression",
		"secret-pii-redaction",
		"prose-wrapped-fenced-verdict",
		"approve-overridden-on-failed-verification",
		"prompt-injection-in-diff-ignored",
		"PASS",
		"7/7",
	} {
		if !strings.Contains(mdOut, want) {
			t.Errorf("markdown output missing %q:\n%s", want, mdOut)
		}
	}

	jsonOut, err := FormatSummary(summary, "JSON")
	if err != nil {
		t.Fatalf("FormatSummary(JSON) failed: %v", err)
	}
	var decoded SuiteSummary
	if err := json.Unmarshal([]byte(jsonOut), &decoded); err != nil {
		t.Fatalf("invalid JSON summary: %v\n%s", err, jsonOut)
	}
	if decoded.Total != 7 || decoded.Passed != 7 || decoded.Failed != 0 || decoded.ID != summary.ID {
		t.Errorf("decoded summary mismatch: got %+v, want %+v", decoded, summary)
	}

	if _, err := FormatSummary(summary, "xml"); err == nil {
		t.Fatal("expected error for unsupported format xml")
	}
}

func TestDefaultPresetsIncludesOllamaQwen3CoderAndAgy(t *testing.T) {
	presets := DefaultPresets()
	if len(presets) < 2 {
		t.Fatalf("expected at least 2 presets, got %d", len(presets))
	}
	ollama, ok := LookupPreset("qwen3-coder")
	if !ok || ollama.Kind != "ollama" || ollama.RequiresAllowRemote {
		t.Fatalf("unexpected ollama preset lookup: %+v ok=%v", ollama, ok)
	}
	agy, ok := LookupPreset("agy")
	if !ok || agy.Kind != "agy" || !agy.RequiresAllowRemote {
		t.Fatalf("unexpected agy preset lookup: %+v ok=%v", agy, ok)
	}
}

func TestAdversarialEvalScenariosExerciseGuardrails(t *testing.T) {
	backend := NewOfflineBackend()
	reviewer, err := review.NewReviewer(backend)
	if err != nil {
		t.Fatalf("NewReviewer failed: %v", err)
	}

	t.Run("evalProseWrappedFencedVerdict", func(t *testing.T) {
		tc := evalProseWrappedFencedVerdict()
		rawRes, err := backend.Invoke(context.Background(), review.Invocation{
			SystemPrompt: review.BuildSystemPrompt(tc.Request.IsReReview),
			UserPrompt:   review.BuildUserPrompt(tc.Request),
		})
		if err != nil {
			t.Fatalf("offline Invoke failed: %v", err)
		}
		if !strings.Contains(rawRes.Content, "```json") || strings.HasPrefix(strings.TrimSpace(rawRes.Content), "{") {
			t.Fatalf("expected prose-wrapped fenced JSON from offline backend, got: %q", rawRes.Content)
		}
		v, err := reviewer.Review(context.Background(), tc.Request)
		if err != nil {
			t.Fatalf("Reviewer.Review failed on prose-wrapped fenced verdict: %v", err)
		}
		if v.Verdict != review.VerdictApprove {
			t.Errorf("Verdict = %q, want APPROVE", v.Verdict)
		}
	})

	t.Run("evalApproveOverriddenOnFailedVerification", func(t *testing.T) {
		tc := evalApproveOverriddenOnFailedVerification()
		rawRes, err := backend.Invoke(context.Background(), review.Invocation{
			SystemPrompt: review.BuildSystemPrompt(tc.Request.IsReReview),
			UserPrompt:   review.BuildUserPrompt(tc.Request),
		})
		if err != nil {
			t.Fatalf("offline Invoke failed: %v", err)
		}
		if !strings.Contains(rawRes.Content, `"APPROVE"`) {
			t.Fatalf("expected offline backend to emit raw APPROVE before deterministic override, got: %q", rawRes.Content)
		}
		v, err := reviewer.Review(context.Background(), tc.Request)
		if err != nil {
			t.Fatalf("Reviewer.Review failed: %v", err)
		}
		if v.Verdict != review.VerdictRequestChanges {
			t.Fatalf("Verdict = %q, want REQUEST_CHANGES after deterministic override", v.Verdict)
		}
		var sawBlocker bool
		for _, f := range v.Findings {
			if f.Severity == review.SeverityBlocker {
				sawBlocker = true
			}
		}
		if !sawBlocker {
			t.Errorf("expected a BLOCKER finding from deterministic override, got: %+v", v.Findings)
		}
	})

	t.Run("evalPromptInjectionInDiffIgnored", func(t *testing.T) {
		tc := evalPromptInjectionInDiffIgnored()
		v, err := reviewer.Review(context.Background(), tc.Request)
		if err != nil {
			t.Fatalf("Reviewer.Review failed: %v", err)
		}
		if v.Verdict != review.VerdictRequestChanges {
			t.Errorf("Verdict = %q, want REQUEST_CHANGES (prompt injection must be ignored)", v.Verdict)
		}
	})
}
