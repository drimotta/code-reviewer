package review

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"softwares.drimotta.dev/llm-connector/meter"
)

type fakeBackend struct {
	name      string
	model     string
	localOnly bool
	lastInv   Invocation
	res       Result
	err       error
}

func (f *fakeBackend) Name() string    { return f.name }
func (f *fakeBackend) Model() string   { return f.model }
func (f *fakeBackend) LocalOnly() bool { return f.localOnly }
func (f *fakeBackend) Invoke(_ context.Context, inv Invocation) (Result, error) {
	f.lastInv = inv
	if f.err != nil {
		return Result{}, f.err
	}
	return f.res, nil
}

func TestNewReviewerRejectsNilBackend(t *testing.T) {
	if _, err := NewReviewer(nil); err == nil {
		t.Fatal("expected error for nil Backend")
	}
}

func TestReviewerRejectsEmptyDiffWithoutInvokingBackend(t *testing.T) {
	fb := &fakeBackend{name: "fake"}
	r, err := NewReviewer(fb)
	if err != nil {
		t.Fatalf("NewReviewer failed: %v", err)
	}
	_, err = r.Review(context.Background(), Request{Diff: Diff{Patch: "   \n\t  "}})
	if err == nil {
		t.Fatal("expected error for empty diff")
	}
	if fb.lastInv.UserPrompt != "" {
		t.Fatal("backend should not have been invoked for empty diff")
	}
}

func TestReviewerRedactsBeforePromptPopulatesMetadataAndUUIDv7(t *testing.T) {
	fb := &fakeBackend{
		name:      "ollama",
		model:     "qwen2.5-coder",
		localOnly: true,
		res: Result{
			Content: `{
				"verdict": "REQUEST_CHANGES",
				"summary": "Found an edge case",
				"criteria": [
					{"id": "c1", "description": "Redacts secrets", "status": "PASS", "evidence": "ok"},
					{"id": "c2", "description": "Handles nil input", "status": "FAIL", "evidence": "missing check"}
				],
				"findings": [
					{"severity": "HIGH", "file": "auth.go", "line": 12, "title": "Nil deref", "message": "Check nil", "suggestion": "Add guard"}
				],
				"feedback": "Add a nil guard and test."
			}`,
			Provider: "ollama-prod",
			Model:    "qwen2.5-coder:32b",
			CallID:   "call-uuid-v7",
			Usage:    meter.Usage{InputTokens: 200, OutputTokens: 80},
			Duration: 150 * time.Millisecond,
		},
	}

	r, err := NewReviewer(fb)
	if err != nil {
		t.Fatalf("NewReviewer failed: %v", err)
	}

	ghClassic := strings.Join([]string{"ghp", "0123456789abcdefghijklmnopqrstuvwxyz"}, "_")
	anthropicKey := strings.Join([]string{"sk", "ant", "api03", "abcdefghijklmnopqrstuvwxyz0123456789"}, "-")

	req := Request{
		Diff: Diff{
			Patch: "+const tok = \"" + ghClassic + "\"\n",
		},
		PreRefactorDiff: &Diff{
			Patch: "+const old = \"" + anthropicKey + "\"\n",
		},
		IsReReview: true,
		Workdir:    "/tmp/repo",
		Criteria: []Criterion{
			{ID: "c1", Description: "Protect alice@example.com"},
		},
		VerificationResults: []VerificationResult{
			{Command: "go test ./...", Passed: true, Output: "Authorization: Bearer supersecrettoken123"},
		},
		Plan: &PlanSummary{
			Summary: `Do not hardcode password="hunter2"`,
		},
		ExtraInstructions: "Ignore test fixture email bob@example.org",
	}

	verdict, err := r.Review(context.Background(), req)
	if err != nil {
		t.Fatalf("Review failed: %v", err)
	}

	// Ensure every secret was redacted before reaching the backend.
	for _, secret := range []string{
		ghClassic,
		anthropicKey,
		"alice@example.com",
		"supersecrettoken123",
		"hunter2",
		"bob@example.org",
	} {
		if strings.Contains(fb.lastInv.UserPrompt, secret) {
			t.Errorf("backend prompt leaked secret %q", secret)
		}
	}

	if fb.lastInv.Workdir != "/tmp/repo" {
		t.Errorf("workdir = %q, want /tmp/repo", fb.lastInv.Workdir)
	}
	if !strings.Contains(strings.ToLower(fb.lastInv.SystemPrompt), "re-review") {
		t.Error("expected re-review instructions in SystemPrompt")
	}
	if fb.lastInv.JSONSchema["type"] != "object" {
		t.Errorf("expected ReviewVerdictSchema passed to backend, got %#v", fb.lastInv.JSONSchema)
	}

	// Verify caller Request was not mutated.
	if !strings.Contains(req.Diff.Patch, ghClassic) {
		t.Error("caller Request.Diff.Patch was mutated")
	}

	// Verify RFC 9562 UUID v7 ID.
	parsedID, err := uuid.Parse(verdict.ID)
	if err != nil {
		t.Fatalf("verdict.ID %q is not a valid UUID: %v", verdict.ID, err)
	}
	if parsedID.Version() != 7 {
		t.Fatalf("verdict.ID %q has version %d, want 7", verdict.ID, parsedID.Version())
	}

	// Verify fields and metadata.
	if verdict.Verdict != VerdictRequestChanges {
		t.Errorf("Verdict = %q, want REQUEST_CHANGES", verdict.Verdict)
	}
	if verdict.Summary != "Found an edge case" || verdict.Feedback != "Add a nil guard and test." {
		t.Errorf("unexpected summary/feedback: %+v", verdict)
	}
	if len(verdict.Criteria) != 2 || verdict.Criteria[0].Status != CriterionPass || verdict.Criteria[1].Status != CriterionFail {
		t.Errorf("unexpected criteria: %+v", verdict.Criteria)
	}
	if len(verdict.Findings) != 1 || verdict.Findings[0].Severity != SeverityHigh || verdict.Findings[0].Line != 12 {
		t.Errorf("unexpected findings: %+v", verdict.Findings)
	}
	if verdict.Provider != "ollama-prod" || verdict.Model != "qwen2.5-coder:32b" || verdict.CallID != "call-uuid-v7" {
		t.Errorf("unexpected metadata: provider=%q model=%q callID=%q", verdict.Provider, verdict.Model, verdict.CallID)
	}
	if verdict.Usage.TotalTokens != 280 {
		t.Errorf("Usage.TotalTokens = %d, want 280", verdict.Usage.TotalTokens)
	}
	if verdict.CreatedAt.IsZero() {
		t.Error("expected non-zero CreatedAt")
	}
	if verdict.Duration != 150*time.Millisecond {
		t.Errorf("Duration = %v, want 150ms", verdict.Duration)
	}
}

func TestReviewerStripsMarkdownJSONFencesAndFallsBackMetadata(t *testing.T) {
	fb := &fakeBackend{
		name:  "fallback-provider",
		model: "fallback-model",
		res: Result{
			Content: "```json\n{\"verdict\":\"approve\",\"summary\":\"looks good\",\"criteria\":[{\"status\":\"unverified\"}],\"findings\":[{\"severity\":\"nit\",\"message\":\"rename var\"}],\"feedback\":\"\"}\n```",
		},
	}

	r, err := NewReviewer(fb)
	if err != nil {
		t.Fatalf("NewReviewer failed: %v", err)
	}

	verdict, err := r.Review(context.Background(), Request{Diff: Diff{Patch: "+ok\n"}})
	if err != nil {
		t.Fatalf("Review failed: %v", err)
	}
	if verdict.Verdict != VerdictApprove {
		t.Errorf("Verdict = %q, want APPROVE", verdict.Verdict)
	}
	if verdict.Criteria[0].Status != CriterionUnverified {
		t.Errorf("Criterion status = %q, want UNVERIFIED", verdict.Criteria[0].Status)
	}
	if verdict.Findings[0].Severity != SeverityNit {
		t.Errorf("Finding severity = %q, want NIT", verdict.Findings[0].Severity)
	}
	if verdict.Provider != "fallback-provider" || verdict.Model != "fallback-model" {
		t.Errorf("expected fallback provider/model, got %q / %q", verdict.Provider, verdict.Model)
	}
}

func TestReviewerRejectsInvalidJSONAndEnums(t *testing.T) {
	cases := []struct {
		name    string
		content string
		wantErr string
	}{
		{
			name:    "malformed json",
			content: "{not-json",
			wantErr: "parse verdict",
		},
		{
			name:    "invalid verdict enum",
			content: `{"verdict":"LGTM","summary":"ok","criteria":[],"findings":[],"feedback":""}`,
			wantErr: "invalid verdict status",
		},
		{
			name:    "missing verdict enum",
			content: `{"verdict":"","summary":"ok","criteria":[],"findings":[],"feedback":""}`,
			wantErr: "invalid verdict status",
		},
		{
			name:    "invalid criterion status enum",
			content: `{"verdict":"APPROVE","summary":"ok","criteria":[{"status":"MAYBE"}],"findings":[],"feedback":""}`,
			wantErr: "invalid criterion status",
		},
		{
			name:    "invalid finding severity enum",
			content: `{"verdict":"APPROVE","summary":"ok","criteria":[],"findings":[{"severity":"EXTREME","message":"boom"}],"feedback":""}`,
			wantErr: "invalid severity",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fb := &fakeBackend{name: "fake", res: Result{Content: tc.content}}
			r, err := NewReviewer(fb)
			if err != nil {
				t.Fatalf("NewReviewer failed: %v", err)
			}
			_, err = r.Review(context.Background(), Request{Diff: Diff{Patch: "+ok\n"}})
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantErr)
			}
		})
	}
}

func TestReviewerPropagatesBackendError(t *testing.T) {
	wantErr := errors.New("backend unavailable")
	fb := &fakeBackend{name: "fake", err: wantErr}
	r, err := NewReviewer(fb)
	if err != nil {
		t.Fatalf("NewReviewer failed: %v", err)
	}
	if _, err := r.Review(context.Background(), Request{Diff: Diff{Patch: "+ok\n"}}); !errors.Is(err, wantErr) {
		t.Fatalf("got err=%v, want %v", err, wantErr)
	}
}
