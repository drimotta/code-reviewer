package review

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Reviewer orchestrates request redaction, prompt construction, schema-enforced
// backend invocation, response validation, and verdict metadata assembly.
type Reviewer struct {
	backend Backend
}

// NewReviewer constructs a Reviewer backed by backend.
func NewReviewer(backend Backend) (*Reviewer, error) {
	if backend == nil {
		return nil, fmt.Errorf("reviewer requires a non-nil Backend")
	}
	return &Reviewer{backend: backend}, nil
}

// rawVerdictPayload isolates JSON decoding from Verdict metadata fields so
// model output can never spoof ID, Provider, Model, CallID, Usage, or timing.
type rawVerdictPayload struct {
	Verdict  string                `json:"verdict"`
	Summary  string                `json:"summary"`
	Criteria []rawCriterionPayload `json:"criteria"`
	Findings []rawFindingPayload   `json:"findings"`
	Feedback string                `json:"feedback"`
}

type rawCriterionPayload struct {
	ID          string `json:"id"`
	Description string `json:"description"`
	Status      string `json:"status"`
	Evidence    string `json:"evidence"`
}

type rawFindingPayload struct {
	Severity   string `json:"severity"`
	File       string `json:"file"`
	Line       int    `json:"line"`
	Title      string `json:"title"`
	Message    string `json:"message"`
	Suggestion string `json:"suggestion"`
}

// Review validates req, unconditionally redacts secrets and PII before prompt
// construction, invokes the configured Backend with ReviewVerdictSchema, and
// returns a strictly validated Verdict stamped with an RFC 9562 UUID v7 ID.
func (r *Reviewer) Review(ctx context.Context, req Request) (Verdict, error) {
	if r == nil || r.backend == nil {
		return Verdict{}, fmt.Errorf("reviewer is not initialized")
	}
	if strings.TrimSpace(req.Diff.Patch) == "" {
		return Verdict{}, fmt.Errorf("review request requires a non-empty diff patch")
	}

	started := time.Now().UTC()
	safe := RedactRequest(req)

	res, err := r.backend.Invoke(ctx, Invocation{
		SystemPrompt: BuildSystemPrompt(safe.IsReReview),
		UserPrompt:   BuildUserPrompt(safe),
		JSONSchema:   ReviewVerdictSchema(),
		Workdir:      safe.Workdir,
	})
	if err != nil {
		return Verdict{}, err
	}

	verdict, err := parseAndValidateVerdict(res.Content)
	if err != nil {
		return Verdict{}, err
	}

	id, err := uuid.NewV7()
	if err != nil {
		return Verdict{}, fmt.Errorf("generate verdict uuid v7: %w", err)
	}

	provider := res.Provider
	if provider == "" {
		provider = r.backend.Name()
	}
	model := res.Model
	if model == "" {
		model = r.backend.Model()
	}
	duration := res.Duration
	if duration <= 0 {
		duration = time.Since(started)
	}

	verdict.ID = id.String()
	verdict.Provider = provider
	verdict.Model = model
	verdict.CallID = res.CallID
	verdict.Usage = res.Usage.Normalize()
	verdict.CreatedAt = started
	verdict.Duration = duration
	return verdict, nil
}

func parseAndValidateVerdict(raw string) (Verdict, error) {
	cleaned := stripJSONFences(raw)
	if cleaned == "" {
		return Verdict{}, fmt.Errorf("parse verdict: empty response content")
	}

	var payload rawVerdictPayload
	if err := json.Unmarshal([]byte(cleaned), &payload); err != nil {
		return Verdict{}, fmt.Errorf("parse verdict json: %w", err)
	}

	status, err := ParseVerdictStatus(payload.Verdict)
	if err != nil {
		return Verdict{}, err
	}

	criteria := make([]CriterionEvaluation, 0, len(payload.Criteria))
	for i, c := range payload.Criteria {
		cs, err := ParseCriterionStatus(c.Status)
		if err != nil {
			return Verdict{}, fmt.Errorf("criteria[%d]: %w", i, err)
		}
		criteria = append(criteria, CriterionEvaluation{
			ID:          c.ID,
			Description: c.Description,
			Status:      cs,
			Evidence:    c.Evidence,
		})
	}

	findings := make([]Finding, 0, len(payload.Findings))
	for i, f := range payload.Findings {
		var sev Severity
		if strings.TrimSpace(f.Severity) != "" {
			sev, err = ParseSeverity(f.Severity)
			if err != nil {
				return Verdict{}, fmt.Errorf("findings[%d]: %w", i, err)
			}
		}
		findings = append(findings, Finding{
			Severity:   sev,
			File:       f.File,
			Line:       f.Line,
			Title:      f.Title,
			Message:    f.Message,
			Suggestion: f.Suggestion,
		})
	}

	return Verdict{
		Verdict:  status,
		Summary:  payload.Summary,
		Criteria: criteria,
		Findings: findings,
		Feedback: payload.Feedback,
	}, nil
}

// stripJSONFences removes an outer markdown code fence (```json ... ``` or
// ``` ... ```) emitted by models that wrap structured JSON output.
func stripJSONFences(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if !strings.HasPrefix(trimmed, "```") {
		return trimmed
	}
	firstNewline := strings.IndexByte(trimmed, '\n')
	if firstNewline < 0 {
		return trimmed
	}
	rest := trimmed[firstNewline+1:]
	if closing := strings.LastIndex(rest, "```"); closing >= 0 {
		return strings.TrimSpace(rest[:closing])
	}
	return strings.TrimSpace(rest)
}
