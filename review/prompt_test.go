package review

import (
	"strings"
	"testing"
)

func TestReviewVerdictSchemaStructure(t *testing.T) {
	schema := ReviewVerdictSchema()
	if schema["type"] != "object" {
		t.Fatalf("schema.type = %v, want object", schema["type"])
	}

	props, ok := schema["properties"].(map[string]any)
	if !ok {
		t.Fatalf("schema.properties has unexpected type %T", schema["properties"])
	}
	for _, key := range []string{"verdict", "summary", "criteria", "findings", "feedback"} {
		if _, exists := props[key]; !exists {
			t.Errorf("schema.properties missing %q", key)
		}
	}

	verdictProp := props["verdict"].(map[string]any)
	enums, ok := verdictProp["enum"].([]string)
	if !ok || len(enums) != 3 {
		t.Fatalf("verdict enum = %#v, want [APPROVE REQUEST_CHANGES BLOCKED]", verdictProp["enum"])
	}

	criteriaProp := props["criteria"].(map[string]any)
	criteriaItem := criteriaProp["items"].(map[string]any)
	criteriaProps := criteriaItem["properties"].(map[string]any)
	statusProp := criteriaProps["status"].(map[string]any)
	statusEnums, ok := statusProp["enum"].([]string)
	if !ok || len(statusEnums) != 3 {
		t.Fatalf("criteria.status enum = %#v, want [PASS FAIL UNVERIFIED]", statusProp["enum"])
	}

	findingsProp := props["findings"].(map[string]any)
	findingItem := findingsProp["items"].(map[string]any)
	findingProps := findingItem["properties"].(map[string]any)
	sevProp := findingProps["severity"].(map[string]any)
	sevEnums, ok := sevProp["enum"].([]string)
	if !ok || len(sevEnums) != 6 {
		t.Fatalf("findings.severity enum = %#v, want 6 severity values including BLOCKER", sevProp["enum"])
	}

	// Mutating the returned map must not affect subsequent calls.
	schema["type"] = "mutated"
	if got := ReviewVerdictSchema()["type"]; got != "object" {
		t.Fatalf("ReviewVerdictSchema returned shared mutable state: got %v", got)
	}
}

func TestBuildSystemPromptInitialVsReReview(t *testing.T) {
	initial := BuildSystemPrompt(false)
	reReview := BuildSystemPrompt(true)

	for _, want := range []string{"APPROVE", "REQUEST_CHANGES", "BLOCKED", "PASS", "FAIL", "UNVERIFIED", "JSON"} {
		if !strings.Contains(initial, want) {
			t.Errorf("initial system prompt missing %q", want)
		}
	}
	if !strings.Contains(strings.ToLower(reReview), "re-review") {
		t.Errorf("re-review system prompt should mention re-review")
	}
	if !strings.Contains(strings.ToLower(reReview), "refactor") {
		t.Errorf("re-review system prompt should mention refactoring")
	}
	if initial == reReview {
		t.Fatalf("expected distinct system prompts for initial review and re-review")
	}
}

func TestBuildUserPromptIncludesSectionsAndRedacts(t *testing.T) {
	openaiKey := strings.Join([]string{"sk", "proj", "abcdefghijklmnopqrstuvwxyz0123456789"}, "-")
	ghClassic := strings.Join([]string{"ghp", "0123456789abcdefghijklmnopqrstuvwxyz"}, "_")
	stripeLive := strings.Join([]string{"sk", "live", "0123456789abcdefghijklmn"}, "_")

	req := Request{
		Diff: Diff{
			BaseRef: "main",
			HeadRef: "feat/auth",
			Files:   []string{"auth.go"},
			Patch:   "+const k = \"" + openaiKey + "\"\n",
		},
		PreRefactorDiff: &Diff{
			Patch: "+const old = \"" + ghClassic + "\"\n",
		},
		IsReReview: true,
		Plan: &PlanSummary{
			Summary:       "Harden token parsing for alice@example.com",
			Steps:         []string{"Validate tokens"},
			AffectedFiles: []string{"auth.go"},
			Risks:         []string{`password="hunter2"`},
		},
		Criteria: []Criterion{
			{ID: "c1", Description: "No secrets leaked to bob@example.org", Source: "prompt"},
		},
		VerificationResults: []VerificationResult{
			{Command: "go test ./...", ExitCode: 0, Passed: true, Output: "ok Bearer tok_secretvalue12345"},
		},
		ExtraInstructions: "Focus on Stripe " + stripeLive,
	}

	prompt := BuildUserPrompt(req)

	for _, leaked := range []string{
		openaiKey,
		ghClassic,
		"alice@example.com",
		"bob@example.org",
		"hunter2",
		"tok_secretvalue12345",
		stripeLive,
	} {
		if strings.Contains(prompt, leaked) {
			t.Errorf("BuildUserPrompt leaked secret %q", leaked)
		}
	}

	for _, want := range []string{
		"Re-Review",
		"Plan Summary",
		"Acceptance Criteria",
		"Verification Results",
		"Extra Instructions",
		"Pre-Refactor Diff",
		"Diff Under Review",
		"main",
		"feat/auth",
		"auth.go",
		"c1",
		"go test ./...",
		"[REDACTED:OPENAI_KEY]",
		"[REDACTED:GITHUB_TOKEN]",
		"[REDACTED:EMAIL]",
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("BuildUserPrompt missing %q", want)
		}
	}
}
