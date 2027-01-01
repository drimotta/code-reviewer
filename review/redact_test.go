package review

import (
	"strings"
	"testing"
)

func joinParts(sep string, parts ...string) string {
	return strings.Join(parts, sep)
}

func TestRedactSecretsAndPII(t *testing.T) {
	pemKey := strings.Join([]string{
		joinParts(" ", "-----BEGIN", "RSA", "PRIVATE", "KEY-----"),
		"MIIEowIBAAKCAQEA0Z3VS5JJcds3xfn/ygWyF8PbnGy0AHB7M3j+...",
		joinParts(" ", "-----END", "RSA", "PRIVATE", "KEY-----"),
	}, "\n")
	ecKey := strings.Join([]string{
		joinParts(" ", "-----BEGIN", "EC", "PRIVATE", "KEY-----"),
		"MHcCAQEEIJKL1234567890abcdef",
		joinParts(" ", "-----END", "EC", "PRIVATE", "KEY-----"),
	}, "\n")
	jwt := "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiIxMjM0NTY3ODkwIiwibmFtZSI6IkFsaWNlIn0.SflKxwRJSMeKKF2QT4fwpMeJf36POk6yJV_adQssw5c"

	// Assemble synthetic credential fixtures at runtime so static secret scanners
	// (such as GitHub Push Protection) do not flag test literals.
	ghClassic := joinParts("_", "ghp", "0123456789abcdefghijklmnopqrstuvwxyz")
	ghPAT := joinParts("_", "github", "pat", "11ABCDEFG", "0123456789abcdefghij")
	anthropicKey := joinParts("-", "sk", "ant", "api03", "abcdefghijklmnopqrstuvwxyz0123456789")
	openaiKey := joinParts("-", "sk", "proj", "abcdefghijklmnopqrstuvwxyz0123456789")
	geminiKey := joinParts("", "AI", "za", "SyA0123456789abcdefghijklmnopqrstuvwx")
	awsKey := joinParts("", "AK", "IA", "IOSFODNN7EXAMPLE")
	stripeLive := joinParts("_", "sk", "live", "0123456789abcdefghijklmn")
	stripePub := joinParts("_", "pk", "test", "0123456789abcdefghijklmn")

	cases := []struct {
		name   string
		input  string
		secret string
		want   string
	}{
		{
			name:   "RSA PEM private key",
			input:  "key:\n" + pemKey + "\ndone",
			secret: "MIIEowIBAAKCAQEA0Z3VS5JJcds3xfn/ygWyF8PbnGy0AHB7M3j+...",
			want:   "[REDACTED:PRIVATE_KEY]",
		},
		{
			name:   "EC PEM private key",
			input:  ecKey,
			secret: "MHcCAQEEIJKL1234567890abcdef",
			want:   "[REDACTED:PRIVATE_KEY]",
		},
		{
			name:   "Bearer token",
			input:  "Authorization: Bearer abc123def456.ghi789-jkl_012+/=",
			secret: "abc123def456.ghi789-jkl_012+/=",
			want:   "Bearer [REDACTED:TOKEN]",
		},
		{
			name:   "JWT token",
			input:  "token=" + jwt,
			secret: jwt,
			want:   "[REDACTED:JWT]",
		},
		{
			name:   "GitHub classic token",
			input:  "GH_TOKEN=" + ghClassic,
			secret: ghClassic,
			want:   "[REDACTED:GITHUB_TOKEN]",
		},
		{
			name:   "GitHub fine-grained PAT",
			input:  "pat: " + ghPAT,
			secret: ghPAT,
			want:   "[REDACTED:GITHUB_TOKEN]",
		},
		{
			name:   "Anthropic key",
			input:  "ANTHROPIC_API_KEY=" + anthropicKey,
			secret: anthropicKey,
			want:   "[REDACTED:ANTHROPIC_KEY]",
		},
		{
			name:   "OpenAI key",
			input:  "OPENAI_API_KEY=" + openaiKey,
			secret: openaiKey,
			want:   "[REDACTED:OPENAI_KEY]",
		},
		{
			name:   "Gemini key",
			input:  "GEMINI_API_KEY=" + geminiKey,
			secret: geminiKey,
			want:   "[REDACTED:GEMINI_KEY]",
		},
		{
			name:   "AWS access key ID",
			input:  "aws_key = " + awsKey,
			secret: awsKey,
			want:   "[REDACTED:AWS_ACCESS_KEY]",
		},
		{
			name:   "AWS secret access key assignment",
			input:  `aws_secret_access_key = "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"`,
			secret: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
			want:   "[REDACTED:SECRET]",
		},
		{
			name:   "Stripe live secret key",
			input:  "stripe=" + stripeLive,
			secret: stripeLive,
			want:   "[REDACTED:STRIPE_KEY]",
		},
		{
			name:   "Stripe test publishable key",
			input:  "pk=" + stripePub,
			secret: stripePub,
			want:   "[REDACTED:STRIPE_KEY]",
		},
		{
			name:   "Password quoted assignment",
			input:  `password = "s3cr3t!passw0rd"`,
			secret: "s3cr3t!passw0rd",
			want:   `password = "[REDACTED:SECRET]"`,
		},
		{
			name:   "Secret single-quoted YAML assignment",
			input:  `secret: 'my-internal-secret'`,
			secret: "my-internal-secret",
			want:   `secret: '[REDACTED:SECRET]'`,
		},
		{
			name:   "Token bare assignment",
			input:  "auth_token=supersecretvalue99",
			secret: "supersecretvalue99",
			want:   "auth_token=[REDACTED:SECRET]",
		},
		{
			name:   "Email address",
			input:  "Author: alice.smith+dev@example.org",
			secret: "alice.smith+dev@example.org",
			want:   "[REDACTED:EMAIL]",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Redact(tc.input)
			if strings.Contains(got, tc.secret) {
				t.Fatalf("Redact leaked secret %q in %q", tc.secret, got)
			}
			if !strings.Contains(got, tc.want) {
				t.Fatalf("Redact(%q) = %q, want substring %q", tc.input, got, tc.want)
			}
			// Redaction must be idempotent when re-applied to already-redacted text.
			twice := Redact(got)
			if twice != got {
				t.Fatalf("Redact is not idempotent: first=%q second=%q", got, twice)
			}
		})
	}
}

func TestRedactPreservesOrdinaryCode(t *testing.T) {
	input := strings.Join([]string{
		"+func Add(a, b int) int {",
		"+    return a + b",
		"+}",
		"+@Override",
		"+// Review comment without sensitive data.",
	}, "\n")

	if got := Redact(input); got != input {
		t.Fatalf("Redact modified ordinary code:\ngot:\n%s\nwant:\n%s", got, input)
	}
}

func TestRedactRequestCoversAllFieldsWithoutMutation(t *testing.T) {
	openaiKey := joinParts("-", "sk", "proj", "abcdefghijklmnopqrstuvwxyz0123456789")
	ghClassic := joinParts("_", "ghp", "0123456789abcdefghijklmnopqrstuvwxyz")
	awsKey := joinParts("", "AK", "IA", "IOSFODNN7EXAMPLE")
	stripeTest := joinParts("_", "sk", "test", "0123456789abcdefghijklmn")

	pre := &Diff{
		Patch: "+const api = \"" + openaiKey + "\"",
		Files: []string{"api.go"},
	}
	plan := &PlanSummary{
		Summary:       "Notify admin@example.com on failure",
		Steps:         []string{"Use Bearer tok_1234567890abcdef"},
		AffectedFiles: []string{"notify.go"},
		Risks:         []string{`password="hunter2"`},
	}
	orig := Request{
		Diff: Diff{
			Patch: "+token := \"" + ghClassic + "\"",
			Files: []string{"auth.go"},
		},
		PreRefactorDiff: pre,
		IsReReview:      true,
		Workdir:         "/tmp/repo",
		Criteria: []Criterion{
			{ID: "c1", Description: "Do not email bob@example.org", Source: "owner@example.com"},
		},
		VerificationResults: []VerificationResult{
			{Command: "curl -H 'Authorization: Bearer secretvalue123' http://localhost", Passed: true, Output: "key=" + awsKey},
		},
		Plan:              plan,
		ExtraInstructions: "Check Stripe " + stripeTest + " handling",
	}

	got := RedactRequest(orig)

	// Verify every secret across every field is redacted in the returned copy.
	checks := []struct {
		field  string
		value  string
		secret string
	}{
		{"Diff.Patch", got.Diff.Patch, ghClassic},
		{"PreRefactorDiff.Patch", got.PreRefactorDiff.Patch, openaiKey},
		{"Criteria[0].Description", got.Criteria[0].Description, "bob@example.org"},
		{"Criteria[0].Source", got.Criteria[0].Source, "owner@example.com"},
		{"VerificationResults[0].Command", got.VerificationResults[0].Command, "secretvalue123"},
		{"VerificationResults[0].Output", got.VerificationResults[0].Output, awsKey},
		{"Plan.Summary", got.Plan.Summary, "admin@example.com"},
		{"Plan.Steps[0]", got.Plan.Steps[0], "tok_1234567890abcdef"},
		{"Plan.Risks[0]", got.Plan.Risks[0], "hunter2"},
		{"ExtraInstructions", got.ExtraInstructions, stripeTest},
	}
	for _, c := range checks {
		if strings.Contains(c.value, c.secret) {
			t.Errorf("%s leaked %q: %q", c.field, c.secret, c.value)
		}
	}

	// Workdir must stay intact so AgentBackend can execute in the target directory.
	if got.Workdir != "/tmp/repo" {
		t.Errorf("Workdir = %q, want /tmp/repo", got.Workdir)
	}

	// Original caller-owned Request must remain untouched (non-mutating copy).
	if !strings.Contains(orig.Diff.Patch, ghClassic) {
		t.Error("orig.Diff.Patch was mutated")
	}
	if !strings.Contains(orig.PreRefactorDiff.Patch, openaiKey) {
		t.Error("orig.PreRefactorDiff.Patch was mutated")
	}
	if !strings.Contains(orig.Criteria[0].Description, "bob@example.org") {
		t.Error("orig.Criteria was mutated")
	}
	if !strings.Contains(orig.VerificationResults[0].Output, awsKey) {
		t.Error("orig.VerificationResults was mutated")
	}
	if !strings.Contains(orig.Plan.Summary, "admin@example.com") {
		t.Error("orig.Plan was mutated")
	}
	if !strings.Contains(orig.ExtraInstructions, stripeTest) {
		t.Error("orig.ExtraInstructions was mutated")
	}

	// Mutating copied slices/pointers must not affect original slices/pointers.
	got.Diff.Files[0] = "changed.go"
	if orig.Diff.Files[0] != "auth.go" {
		t.Error("orig.Diff.Files slice was aliased")
	}
	got.PreRefactorDiff.Files[0] = "changed.go"
	if orig.PreRefactorDiff.Files[0] != "api.go" {
		t.Error("orig.PreRefactorDiff.Files slice was aliased")
	}
	got.Plan.AffectedFiles[0] = "changed.go"
	if orig.Plan.AffectedFiles[0] != "notify.go" {
		t.Error("orig.Plan.AffectedFiles slice was aliased")
	}
}
