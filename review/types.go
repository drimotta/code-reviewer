// Package review provides a standalone, schema-enforced code review library
// backed by softwares.drimotta.dev/llm-connector.
//
// It intentionally has zero dependencies on CLI, MCP, or git-diff helper
// packages so callers can embed structured LLM reviews directly into any Go
// workflow. Every Request is unconditionally redacted before prompt rendering.
package review

import (
	"fmt"
	"strings"
	"time"

	"softwares.drimotta.dev/llm-connector/meter"
)

// VerdictStatus represents the overall decision returned by a code review.
type VerdictStatus string

const (
	// VerdictApprove indicates the diff satisfies all requirements with no
	// blocking defects.
	VerdictApprove VerdictStatus = "APPROVE"
	// VerdictRequestChanges indicates concrete issues must be addressed before
	// approval.
	VerdictRequestChanges VerdictStatus = "REQUEST_CHANGES"
	// VerdictBlocked indicates the review cannot approve the change due to a
	// critical defect, missing verification, or unresolvable blocker.
	VerdictBlocked VerdictStatus = "BLOCKED"
)

// Valid reports whether s is one of the canonical VerdictStatus values.
func (s VerdictStatus) Valid() bool {
	switch s {
	case VerdictApprove, VerdictRequestChanges, VerdictBlocked:
		return true
	default:
		return false
	}
}

// ParseVerdictStatus trims and uppercases raw and validates that it matches a
// canonical VerdictStatus.
//
// Strict parsing prevents silent drift when a model emits unexpected labels
// such as "LGTM" or "PASS" instead of schema-defined enum values.
func ParseVerdictStatus(raw string) (VerdictStatus, error) {
	v := VerdictStatus(strings.ToUpper(strings.TrimSpace(raw)))
	if !v.Valid() {
		return "", fmt.Errorf("invalid verdict status %q (expected APPROVE, REQUEST_CHANGES, or BLOCKED)", raw)
	}
	return v, nil
}

// CriterionStatus represents the evaluation outcome for a single acceptance
// criterion.
type CriterionStatus string

const (
	// CriterionPass indicates the diff demonstrably satisfies the criterion.
	CriterionPass CriterionStatus = "PASS"
	// CriterionFail indicates the diff contradicts or fails to satisfy the
	// criterion.
	CriterionFail CriterionStatus = "FAIL"
	// CriterionUnverified indicates the available diff and verification output
	// are insufficient to confirm the criterion.
	CriterionUnverified CriterionStatus = "UNVERIFIED"
)

// Valid reports whether s is one of the canonical CriterionStatus values.
func (s CriterionStatus) Valid() bool {
	switch s {
	case CriterionPass, CriterionFail, CriterionUnverified:
		return true
	default:
		return false
	}
}

// ParseCriterionStatus trims and uppercases raw and validates that it matches
// a canonical CriterionStatus.
func ParseCriterionStatus(raw string) (CriterionStatus, error) {
	v := CriterionStatus(strings.ToUpper(strings.TrimSpace(raw)))
	if !v.Valid() {
		return "", fmt.Errorf("invalid criterion status %q (expected PASS, FAIL, or UNVERIFIED)", raw)
	}
	return v, nil
}

// Severity classifies the impact of an individual review Finding.
type Severity string

const (
	// SeverityBlocker denotes a deterministic policy or verification failure
	// that unconditionally blocks approval.
	SeverityBlocker Severity = "BLOCKER"
	// SeverityCritical denotes a security, correctness, or data-loss defect
	// that blocks merging.
	SeverityCritical Severity = "CRITICAL"
	// SeverityHigh denotes a significant bug or architectural violation.
	SeverityHigh Severity = "HIGH"
	// SeverityMedium denotes a moderate defect, edge case, or maintainability
	// concern.
	SeverityMedium Severity = "MEDIUM"
	// SeverityLow denotes a minor improvement or small risk.
	SeverityLow Severity = "LOW"
	// SeverityNit denotes a non-blocking stylistic or clarity suggestion.
	SeverityNit Severity = "NIT"
)

// Valid reports whether s is one of the canonical Severity values.
func (s Severity) Valid() bool {
	switch s {
	case SeverityBlocker, SeverityCritical, SeverityHigh, SeverityMedium, SeverityLow, SeverityNit:
		return true
	default:
		return false
	}
}

// ParseSeverity trims and uppercases raw and validates that it matches a
// canonical Severity.
func ParseSeverity(raw string) (Severity, error) {
	v := Severity(strings.ToUpper(strings.TrimSpace(raw)))
	if !v.Valid() {
		return "", fmt.Errorf("invalid severity %q (expected BLOCKER, CRITICAL, HIGH, MEDIUM, LOW, or NIT)", raw)
	}
	return v, nil
}

// Criterion identifies a requirement or acceptance check the reviewer must
// evaluate against the submitted diff.
type Criterion struct {
	ID          string `json:"id,omitempty"`
	Description string `json:"description"`
	Source      string `json:"source,omitempty"`
}

// Diff captures the unified diff content and optional git metadata submitted
// for review.
type Diff struct {
	Patch     string   `json:"patch"`
	BaseRef   string   `json:"base_ref,omitempty"`
	HeadRef   string   `json:"head_ref,omitempty"`
	Files     []string `json:"files,omitempty"`
	Truncated bool     `json:"truncated,omitempty"`
}

// VerificationResult records the outcome of a test, vet, lint, or build command
// supplied as review evidence.
type VerificationResult struct {
	Command  string        `json:"command"`
	ExitCode int           `json:"exit_code"`
	Passed   bool          `json:"passed"`
	Output   string        `json:"output,omitempty"`
	Duration time.Duration `json:"duration_ns,omitempty"`
}

// PlanSummary provides high-level task intent so the reviewer can evaluate
// scope and design alignment without coupling to a specific planning tool.
type PlanSummary struct {
	Summary       string   `json:"summary"`
	Steps         []string `json:"steps,omitempty"`
	AffectedFiles []string `json:"affected_files,omitempty"`
	Risks         []string `json:"risks,omitempty"`
}

// Request bundles all inputs needed to perform a code review.
//
// When IsReReview is true, PreRefactorDiff supplies the baseline diff prior to
// refactoring so the reviewer can verify regressions were avoided and prior
// concerns were addressed.
type Request struct {
	Diff                Diff                 `json:"diff"`
	PreRefactorDiff     *Diff                `json:"pre_refactor_diff,omitempty"`
	IsReReview          bool                 `json:"is_re_review,omitempty"`
	Workdir             string               `json:"workdir,omitempty"`
	Criteria            []Criterion          `json:"criteria,omitempty"`
	VerificationResults []VerificationResult `json:"verification_results,omitempty"`
	Plan                *PlanSummary         `json:"plan,omitempty"`
	ExtraInstructions   string               `json:"extra_instructions,omitempty"`
}

// Finding represents a single actionable issue or observation produced by the
// reviewer.
type Finding struct {
	Severity   Severity `json:"severity,omitempty"`
	File       string   `json:"file,omitempty"`
	Line       int      `json:"line,omitempty"`
	Title      string   `json:"title,omitempty"`
	Message    string   `json:"message"`
	Suggestion string   `json:"suggestion,omitempty"`
}

// CriterionEvaluation records the reviewer's verdict and evidence for a single
// Criterion.
type CriterionEvaluation struct {
	ID          string          `json:"id,omitempty"`
	Description string          `json:"description,omitempty"`
	Status      CriterionStatus `json:"status"`
	Evidence    string          `json:"evidence,omitempty"`
}

// Verdict is the structured, auditable output returned by Reviewer.Review.
//
// ID is always an RFC 9562 UUID v7 generated locally for the review verdict,
// while CallID correlates to the underlying llm-connector meter.CallEvent.
// Duration uses the duration_ns JSON key to align with llm-connector's
// meter.CallEvent convention.
type Verdict struct {
	ID        string                `json:"id"`
	Verdict   VerdictStatus         `json:"verdict"`
	Summary   string                `json:"summary"`
	Criteria  []CriterionEvaluation `json:"criteria,omitempty"`
	Findings  []Finding             `json:"findings,omitempty"`
	Feedback  string                `json:"feedback,omitempty"`
	Provider  string                `json:"provider,omitempty"`
	Model     string                `json:"model,omitempty"`
	CallID    string                `json:"call_id,omitempty"`
	Usage     meter.Usage           `json:"usage"`
	CreatedAt time.Time             `json:"created_at"`
	Duration  time.Duration         `json:"duration_ns"`
}
