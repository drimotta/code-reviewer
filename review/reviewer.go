package review

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

// ReviewerOption configures optional Reviewer behavior.
type ReviewerOption func(*Reviewer)

// WithStrictConsistency controls deterministic verification and criteria
// consistency enforcement. When enabled (the default), an APPROVE verdict is
// deterministically downgraded to REQUEST_CHANGES with a BLOCKER finding if any
// VerificationResult failed or any evaluated Criterion has status FAIL.
func WithStrictConsistency(enabled bool) ReviewerOption {
	return func(r *Reviewer) {
		r.strictConsistency = enabled
	}
}

// Reviewer orchestrates request redaction, prompt construction, schema-enforced
// backend invocation, response validation, deterministic consistency checks,
// and verdict metadata assembly.
type Reviewer struct {
	backend           Backend
	strictConsistency bool
}

// NewReviewer constructs a Reviewer backed by backend with deterministic
// verification and criteria consistency enforcement enabled by default.
func NewReviewer(backend Backend, opts ...ReviewerOption) (*Reviewer, error) {
	if backend == nil {
		return nil, fmt.Errorf("reviewer requires a non-nil Backend")
	}
	r := &Reviewer{
		backend:           backend,
		strictConsistency: true,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(r)
		}
	}
	return r, nil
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

	if r.strictConsistency {
		// Pass the redacted request copy so any verification command cited in a
		// synthesized BLOCKER finding cannot re-introduce raw secrets.
		enforceConsistency(safe, &verdict)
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

// enforceConsistency deterministically downgrades an APPROVE verdict to
// REQUEST_CHANGES and appends a SeverityBlocker finding whenever verification
// evidence reports a failure or any evaluated acceptance criterion failed.
func enforceConsistency(req Request, v *Verdict) {
	if v == nil || v.Verdict != VerdictApprove {
		return
	}

	var failedVerifications []string
	for _, vr := range req.VerificationResults {
		if !vr.Passed {
			label := strings.TrimSpace(vr.Command)
			if label == "" {
				label = fmt.Sprintf("exit %d", vr.ExitCode)
			}
			failedVerifications = append(failedVerifications, label)
		}
	}

	var failedCriteria []string
	for _, c := range v.Criteria {
		if c.Status == CriterionFail {
			label := strings.TrimSpace(c.ID)
			if label == "" {
				label = strings.TrimSpace(c.Description)
			}
			if label == "" {
				label = "unnamed criterion"
			}
			failedCriteria = append(failedCriteria, label)
		}
	}

	if len(failedVerifications) == 0 && len(failedCriteria) == 0 {
		return
	}

	var reasons []string
	if len(failedVerifications) > 0 {
		reasons = append(reasons, fmt.Sprintf("failed verification command(s): %s", strings.Join(failedVerifications, ", ")))
	}
	if len(failedCriteria) > 0 {
		reasons = append(reasons, fmt.Sprintf("failed acceptance criterion/criteria: %s", strings.Join(failedCriteria, ", ")))
	}

	msg := fmt.Sprintf("Overrode model verdict APPROVE to REQUEST_CHANGES due to %s.", strings.Join(reasons, "; "))
	v.Verdict = VerdictRequestChanges
	v.Findings = append(v.Findings, Finding{
		Severity:   SeverityBlocker,
		Title:      "Deterministic consistency override",
		Message:    msg,
		Suggestion: "Resolve all failing verification checks and unmet acceptance criteria before requesting re-review.",
	})
	if strings.TrimSpace(v.Feedback) == "" {
		v.Feedback = msg
	}
}

func parseAndValidateVerdict(raw string) (Verdict, error) {
	cleaned := extractVerdictJSON(raw)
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
	if strings.TrimSpace(payload.Summary) == "" {
		return Verdict{}, fmt.Errorf("parse verdict: summary must not be empty")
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

// extractVerdictJSON extracts the JSON verdict object from model output that
// may wrap a fenced ```json / ``` block or an unfenced {...} object in leading
// and/or trailing conversational prose.
//
// Balanced brace scanning tracks JSON string literals and backslash escapes so
// braces or triple backticks inside string values do not truncate extraction.
func extractVerdictJSON(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if strings.HasPrefix(trimmed, "{") && json.Valid([]byte(trimmed)) {
		return trimmed
	}

	if fenced, ok := extractFromFences(trimmed); ok {
		return fenced
	}
	if obj, ok := extractBalancedJSONObject(trimmed); ok {
		return obj
	}
	return trimmed
}

func extractFromFences(s string) (string, bool) {
	var fallback string
	offset := 0
	for offset < len(s) {
		idx := strings.Index(s[offset:], "```")
		if idx < 0 {
			break
		}
		fencePos := offset + idx
		// Require opening fence to sit at line start (ignoring leading spaces/tabs)
		// so backticks embedded inside prose lines are not mistaken for fences.
		if !isLineStart(s, fencePos) {
			offset = fencePos + 3
			continue
		}
		afterTicks := fencePos + 3
		nlRel := strings.IndexByte(s[afterTicks:], '\n')
		if nlRel < 0 {
			break
		}
		lang := strings.ToLower(strings.TrimSpace(s[afterTicks : afterTicks+nlRel]))
		bodyStart := afterTicks + nlRel + 1

		// Scan from bodyStart with the balanced JSON scanner rather than slicing at
		// the first closing ``` so literal ``` inside JSON string values stay intact.
		if obj, ok := extractBalancedJSONObject(s[bodyStart:]); ok {
			if strings.HasPrefix(lang, "json") && hasVerdictKey(obj) {
				return obj, true
			}
			if fallback == "" || (!hasVerdictKey(fallback) && hasVerdictKey(obj)) {
				fallback = obj
			}
		}
		offset = bodyStart
	}
	if fallback != "" {
		return fallback, true
	}
	return "", false
}

func isLineStart(s string, pos int) bool {
	for i := pos - 1; i >= 0; i-- {
		if s[i] == '\n' {
			return true
		}
		if s[i] != ' ' && s[i] != '\t' && s[i] != '\r' {
			return false
		}
	}
	return true
}

func extractBalancedJSONObject(s string) (string, bool) {
	var firstValid string
	for start := 0; start < len(s); start++ {
		if s[start] != '{' {
			continue
		}
		depth := 0
		inString := false
		escaped := false
		for i := start; i < len(s); i++ {
			c := s[i]
			if inString {
				if escaped {
					escaped = false
					continue
				}
				if c == '\\' {
					escaped = true
				} else if c == '"' {
					inString = false
				}
				continue
			}
			switch c {
			case '"':
				inString = true
			case '{':
				depth++
			case '}':
				depth--
				if depth == 0 {
					cand := s[start : i+1]
					if json.Valid([]byte(cand)) {
						if hasVerdictKey(cand) {
							return cand, true
						}
						if firstValid == "" {
							firstValid = cand
						}
						start = i
					}
					goto nextStart
				}
			}
		}
	nextStart:
	}
	if firstValid != "" {
		return firstValid, true
	}
	return "", false
}

func hasVerdictKey(rawJSON string) bool {
	var probe map[string]json.RawMessage
	if err := json.Unmarshal([]byte(rawJSON), &probe); err != nil {
		return false
	}
	_, ok := probe["verdict"]
	return ok
}
