package review

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestNoContiguousSecretPrefixesInRepo enforces that no Go source or test file
// in this module embeds contiguous GitHub Push Protection secret prefixes.
// Test fixtures must assemble synthetic credentials at runtime via helper
// concatenation so pushes are never blocked by secret scanners.
func TestNoContiguousSecretPrefixesInRepo(t *testing.T) {
	// Assemble forbidden prefixes dynamically so this self-scan test itself
	// obeys the invariant without needing any exclusion list.
	forbidden := []struct {
		label  string
		prefix string
	}{
		{label: "Stripe live key prefix", prefix: strings.Join([]string{"sk", "live", ""}, "_")},
		{label: "GitHub classic token prefix", prefix: "gh" + "p_"},
		{label: "AWS access key prefix", prefix: "AK" + "IA"},
		{label: "Slack bot token prefix", prefix: "xo" + "xb-"},
		{label: "RSA PEM header", prefix: strings.Join([]string{"-----BEGIN", "RSA", "PRIVATE", "KEY-----"}, " ")},
	}

	repoRoot, err := filepath.Abs("..")
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}

	scanned := 0
	err = filepath.WalkDir(repoRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			if d.Name() == ".git" || d.Name() == "bin" {
				return filepath.SkipDir
			}
			return nil
		}
		if filepath.Ext(path) != ".go" {
			return nil
		}

		raw, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		scanned++
		content := string(raw)
		rel, _ := filepath.Rel(repoRoot, path)
		for _, item := range forbidden {
			if strings.Contains(content, item.prefix) {
				t.Errorf("%s contains contiguous forbidden secret prefix (%s); construct synthetic test tokens at runtime via helper concatenation", rel, item.label)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk repo root %q: %v", repoRoot, err)
	}
	if scanned == 0 {
		t.Fatalf("expected to scan Go files under %q, scanned 0", repoRoot)
	}
}
