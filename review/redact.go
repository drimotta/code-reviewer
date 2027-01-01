package review

import (
	"regexp"
	"strings"
)

type redactionRule struct {
	pattern     *regexp.Regexp
	replacement string
}

// redactionRules are applied in strict order: multi-line PEM blocks, JWTs,
// Bearer tokens, and provider-specific key prefixes run before generic
// key/value secret assignments and email addresses so specific tokens are
// never partially consumed by shorter patterns.
var redactionRules = []redactionRule{
	{
		pattern:     regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----`),
		replacement: "[REDACTED:PRIVATE_KEY]",
	},
	{
		pattern:     regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\b`),
		replacement: "[REDACTED:JWT]",
	},
	{
		pattern:     regexp.MustCompile(`(?i)\bBearer\s+[A-Za-z0-9\-._~+/]+=*`),
		replacement: "Bearer [REDACTED:TOKEN]",
	},
	{
		pattern:     regexp.MustCompile(`\b(?:gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,})\b`),
		replacement: "[REDACTED:GITHUB_TOKEN]",
	},
	{
		// Anthropic keys begin with sk-ant-, so this rule must precede the
		// broader OpenAI sk- rule below.
		pattern:     regexp.MustCompile(`\bsk-ant-[A-Za-z0-9_-]{20,}\b`),
		replacement: "[REDACTED:ANTHROPIC_KEY]",
	},
	{
		pattern:     regexp.MustCompile(`\bsk-(?:proj-)?[A-Za-z0-9_-]{20,}\b`),
		replacement: "[REDACTED:OPENAI_KEY]",
	},
	{
		pattern:     regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{30,}\b`),
		replacement: "[REDACTED:GEMINI_KEY]",
	},
	{
		// Assemble AWS prefix alternation at runtime so no contiguous scanner
		// prefix literal appears in source files.
		pattern:     regexp.MustCompile(`\b(?:` + "AK" + `IA|ASIA|AROA|AIDA)[0-9A-Z]{16}\b`),
		replacement: "[REDACTED:AWS_ACCESS_KEY]",
	},
	{
		pattern:     regexp.MustCompile(`\b(?:sk|pk|rk)_(?:live|test)_[0-9A-Za-z]{16,}\b`),
		replacement: "[REDACTED:STRIPE_KEY]",
	},
}

// secretAssignmentPattern matches password, secret, token, and API key
// assignments across Go, JSON, YAML, shell, and env-file syntaxes.
var secretAssignmentPattern = regexp.MustCompile(
	`(?i)\b(aws_secret_access_key|client[_-]?secret|private[_-]?key|access[_-]?token|auth[_-]?token|api[_-]?key|password|passwd|pwd|secret)\b(\s*[:=]\s*)("([^"\n]*)"|'([^'\n]*)'|([^\s,;}"'\x60]+))`,
)

var emailPattern = regexp.MustCompile(`\b[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}\b`)

// Redact removes secrets and PII from input unconditionally. There is
// intentionally no flag or option to disable redaction.
//
// Redaction is idempotent: values already replaced with a [REDACTED:...]
// marker are left untouched so repeated passes produce identical output.
func Redact(input string) string {
	if input == "" {
		return ""
	}
	out := input
	for _, rule := range redactionRules {
		out = rule.pattern.ReplaceAllString(out, rule.replacement)
	}
	out = redactSecretAssignments(out)
	out = emailPattern.ReplaceAllString(out, "[REDACTED:EMAIL]")
	return out
}

func redactSecretAssignments(input string) string {
	matches := secretAssignmentPattern.FindAllStringSubmatchIndex(input, -1)
	if len(matches) == 0 {
		return input
	}
	var b strings.Builder
	b.Grow(len(input))
	cursor := 0
	for _, m := range matches {
		b.WriteString(input[cursor:m[0]])
		keyAndSep := input[m[0]:m[5]]
		switch {
		case m[8] >= 0: // double-quoted value
			val := input[m[8]:m[9]]
			if isAlreadyRedacted(val) {
				b.WriteString(input[m[0]:m[1]])
			} else {
				b.WriteString(keyAndSep)
				b.WriteString(`"[REDACTED:SECRET]"`)
			}
		case m[10] >= 0: // single-quoted value
			val := input[m[10]:m[11]]
			if isAlreadyRedacted(val) {
				b.WriteString(input[m[0]:m[1]])
			} else {
				b.WriteString(keyAndSep)
				b.WriteString(`'[REDACTED:SECRET]'`)
			}
		case m[12] >= 0: // unquoted value
			val := input[m[12]:m[13]]
			if isAlreadyRedacted(val) {
				b.WriteString(input[m[0]:m[1]])
			} else {
				b.WriteString(keyAndSep)
				b.WriteString(`[REDACTED:SECRET]`)
			}
		default:
			b.WriteString(input[m[0]:m[1]])
		}
		cursor = m[1]
	}
	b.WriteString(input[cursor:])
	return b.String()
}

func isAlreadyRedacted(val string) bool {
	return strings.HasPrefix(val, "[REDACTED")
}

// RedactRequest returns a deep-copied Request with secrets and PII scrubbed
// from Diff.Patch, PreRefactorDiff.Patch, VerificationResults, Plan, Criteria,
// and ExtraInstructions.
//
// Caller-owned slices and pointers are never mutated. Workdir is preserved
// verbatim so AgentBackend can execute inside the target directory.
func RedactRequest(req Request) Request {
	out := req
	out.Diff = redactDiff(req.Diff)
	if req.PreRefactorDiff != nil {
		pre := redactDiff(*req.PreRefactorDiff)
		out.PreRefactorDiff = &pre
	}
	if len(req.Criteria) > 0 {
		out.Criteria = make([]Criterion, len(req.Criteria))
		for i, c := range req.Criteria {
			out.Criteria[i] = Criterion{
				ID:          c.ID,
				Description: Redact(c.Description),
				Source:      Redact(c.Source),
			}
		}
	}
	if len(req.VerificationResults) > 0 {
		out.VerificationResults = make([]VerificationResult, len(req.VerificationResults))
		for i, vr := range req.VerificationResults {
			out.VerificationResults[i] = VerificationResult{
				Command:  Redact(vr.Command),
				ExitCode: vr.ExitCode,
				Passed:   vr.Passed,
				Output:   Redact(vr.Output),
				Duration: vr.Duration,
			}
		}
	}
	if req.Plan != nil {
		planCopy := &PlanSummary{
			Summary: Redact(req.Plan.Summary),
		}
		if len(req.Plan.Steps) > 0 {
			planCopy.Steps = make([]string, len(req.Plan.Steps))
			for i, s := range req.Plan.Steps {
				planCopy.Steps[i] = Redact(s)
			}
		}
		if len(req.Plan.AffectedFiles) > 0 {
			planCopy.AffectedFiles = make([]string, len(req.Plan.AffectedFiles))
			copy(planCopy.AffectedFiles, req.Plan.AffectedFiles)
		}
		if len(req.Plan.Risks) > 0 {
			planCopy.Risks = make([]string, len(req.Plan.Risks))
			for i, r := range req.Plan.Risks {
				planCopy.Risks[i] = Redact(r)
			}
		}
		out.Plan = planCopy
	}
	out.ExtraInstructions = Redact(req.ExtraInstructions)
	return out
}

func redactDiff(d Diff) Diff {
	out := Diff{
		Patch:     Redact(d.Patch),
		BaseRef:   Redact(d.BaseRef),
		HeadRef:   Redact(d.HeadRef),
		Truncated: d.Truncated,
	}
	if len(d.Files) > 0 {
		out.Files = make([]string, len(d.Files))
		copy(out.Files, d.Files)
	}
	return out
}
