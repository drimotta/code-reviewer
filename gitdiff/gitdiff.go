// Package gitdiff collects unified diffs and repository metadata using only
// the Go standard library and the local git binary.
//
// It is intentionally separate from package review so library consumers can
// supply pre-collected diffs without pulling subprocess execution into core
// review logic.
package gitdiff

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"
)

// DefaultMaxBytes caps collected unified diffs at 256 KiB when Options.MaxBytes
// is zero or negative.
const DefaultMaxBytes = 256 * 1024

// Options selects which git diff mode to collect and how large the resulting
// patch may be.
type Options struct {
	// Repo is the path to the git repository or any directory within it.
	// Empty defaults to the current working directory.
	Repo string
	// Base selects the starting commit/ref for a commit-range diff (base..head).
	Base string
	// Head selects the ending commit/ref for a commit-range diff. When Base is
	// set and Head is empty, Head defaults to "HEAD".
	Head string
	// Staged restricts collection to changes staged in the git index. It cannot
	// be combined with Base or Head.
	Staged bool
	// MaxBytes bounds the returned Patch byte length. Values <= 0 use
	// DefaultMaxBytes.
	MaxBytes int
}

// Result holds the collected unified diff, resolved ref metadata, sorted list
// of touched files, and whether Patch was truncated to satisfy MaxBytes.
type Result struct {
	Patch     string
	BaseRef   string
	HeadRef   string
	BaseSHA   string
	Files     []string
	Truncated bool
}

// Collect gathers a unified diff from the git repository specified in opts.
//
// Modes:
//   - Staged: diffs HEAD against the index (staged changes only).
//   - Range (Base or Head set): diffs base..head without working-tree changes.
//   - Working tree (default): diffs HEAD against the working tree (both staged
//     and unstaged tracked changes) and appends synthesized diffs for untracked,
//     non-ignored files.
//
// Files always contains the complete deduplicated, sorted list of changed paths
// even when Patch is truncated at Options.MaxBytes.
func Collect(ctx context.Context, opts Options) (Result, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	base := strings.TrimSpace(opts.Base)
	head := strings.TrimSpace(opts.Head)
	if opts.Staged && (base != "" || head != "") {
		return Result{}, fmt.Errorf("cannot combine staged mode with base/head refs")
	}

	maxBytes := opts.MaxBytes
	if maxBytes <= 0 {
		maxBytes = DefaultMaxBytes
	}

	repo := strings.TrimSpace(opts.Repo)
	if repo == "" {
		repo = "."
	}

	root, err := gitToplevel(ctx, repo)
	if err != nil {
		return Result{}, err
	}

	var res Result
	switch {
	case opts.Staged:
		res, err = collectStaged(ctx, root)
	case base != "" || head != "":
		if base == "" {
			base = "HEAD"
		}
		if head == "" {
			head = "HEAD"
		}
		res, err = collectRange(ctx, root, base, head)
	default:
		res, err = collectWorktree(ctx, root)
	}
	if err != nil {
		return Result{}, err
	}

	res.Files = dedupeAndSort(res.Files)
	if len(res.Patch) > maxBytes {
		res.Patch = truncateUTF8(res.Patch, maxBytes)
		res.Truncated = true
	}
	return res, nil
}

func collectStaged(ctx context.Context, root string) (Result, error) {
	sha := tryResolveCommitSHA(ctx, root, "HEAD")
	patch, err := gitOutput(ctx, root, "diff", "--no-ext-diff", "--no-color", "--cached")
	if err != nil {
		return Result{}, fmt.Errorf("collect staged diff: %w", err)
	}
	files, err := gitNullList(ctx, root, "diff", "--no-ext-diff", "--name-only", "-z", "--cached")
	if err != nil {
		return Result{}, fmt.Errorf("list staged files: %w", err)
	}
	return Result{
		Patch:   patch,
		BaseRef: "HEAD",
		HeadRef: "INDEX",
		BaseSHA: sha,
		Files:   files,
	}, nil
}

func collectRange(ctx context.Context, root, base, head string) (Result, error) {
	sha, err := resolveCommitSHA(ctx, root, base)
	if err != nil {
		return Result{}, fmt.Errorf("resolve base ref %q: %w", base, err)
	}
	if _, err := resolveCommitSHA(ctx, root, head); err != nil {
		return Result{}, fmt.Errorf("resolve head ref %q: %w", head, err)
	}
	rangeSpec := base + ".." + head
	patch, err := gitOutput(ctx, root, "diff", "--no-ext-diff", "--no-color", rangeSpec)
	if err != nil {
		return Result{}, fmt.Errorf("collect diff %s: %w", rangeSpec, err)
	}
	files, err := gitNullList(ctx, root, "diff", "--no-ext-diff", "--name-only", "-z", rangeSpec)
	if err != nil {
		return Result{}, fmt.Errorf("list files for %s: %w", rangeSpec, err)
	}
	return Result{
		Patch:   patch,
		BaseRef: base,
		HeadRef: head,
		BaseSHA: sha,
		Files:   files,
	}, nil
}

func collectWorktree(ctx context.Context, root string) (Result, error) {
	sha := tryResolveCommitSHA(ctx, root, "HEAD")

	var buf strings.Builder
	var files []string

	if sha != "" {
		patch, err := gitOutput(ctx, root, "diff", "--no-ext-diff", "--no-color", "HEAD")
		if err != nil {
			return Result{}, fmt.Errorf("collect working tree diff: %w", err)
		}
		buf.WriteString(patch)
		tracked, err := gitNullList(ctx, root, "diff", "--no-ext-diff", "--name-only", "-z", "HEAD")
		if err != nil {
			return Result{}, fmt.Errorf("list working tree files: %w", err)
		}
		files = append(files, tracked...)
	} else {
		// Unborn repository (no commits yet): combine staged and unstaged diffs.
		cached, err := gitOutput(ctx, root, "diff", "--no-ext-diff", "--no-color", "--cached")
		if err != nil {
			return Result{}, fmt.Errorf("collect staged diff: %w", err)
		}
		buf.WriteString(cached)
		cachedFiles, err := gitNullList(ctx, root, "diff", "--no-ext-diff", "--name-only", "-z", "--cached")
		if err != nil {
			return Result{}, fmt.Errorf("list staged files: %w", err)
		}
		files = append(files, cachedFiles...)

		unstaged, err := gitOutput(ctx, root, "diff", "--no-ext-diff", "--no-color")
		if err != nil {
			return Result{}, fmt.Errorf("collect unstaged diff: %w", err)
		}
		appendWithNewline(&buf, unstaged)
		unstagedFiles, err := gitNullList(ctx, root, "diff", "--no-ext-diff", "--name-only", "-z")
		if err != nil {
			return Result{}, fmt.Errorf("list unstaged files: %w", err)
		}
		files = append(files, unstagedFiles...)
	}

	untracked, err := gitNullList(ctx, root, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return Result{}, fmt.Errorf("list untracked files: %w", err)
	}
	for _, rel := range untracked {
		files = append(files, rel)
		diff, err := gitUntrackedDiff(ctx, root, rel)
		if err != nil {
			return Result{}, fmt.Errorf("diff untracked file %q: %w", rel, err)
		}
		appendWithNewline(&buf, diff)
	}

	return Result{
		Patch:   buf.String(),
		BaseRef: "HEAD",
		HeadRef: "WORKTREE",
		BaseSHA: sha,
		Files:   files,
	}, nil
}

// gitToplevel validates that repo is inside a git working tree and returns the
// absolute repository root so downstream commands operate on root-relative paths.
func gitToplevel(ctx context.Context, repo string) (string, error) {
	out, err := gitOutput(ctx, repo, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", fmt.Errorf("%q is not a git repository: %w", repo, err)
	}
	root := strings.TrimSpace(out)
	if root == "" {
		return "", fmt.Errorf("%q is not a git repository", repo)
	}
	return filepath.Clean(root), nil
}

func resolveCommitSHA(ctx context.Context, root, ref string) (string, error) {
	out, err := gitOutput(ctx, root, "rev-parse", "--verify", ref+"^{commit}")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

func tryResolveCommitSHA(ctx context.Context, root, ref string) string {
	sha, err := resolveCommitSHA(ctx, root, ref)
	if err != nil {
		return ""
	}
	return sha
}

// gitUntrackedDiff synthesizes a unified diff against /dev/null.
// git diff --no-index exits with status 1 whenever differences exist, so exit
// code 1 is treated as a successful diff rather than an error.
func gitUntrackedDiff(ctx context.Context, root, rel string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", "diff", "--no-index", "--no-ext-diff", "--no-color", "--", "/dev/null", rel)
	cmd.Dir = root
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
			return stdout.String(), nil
		}
		return "", fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}

func gitOutput(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return "", fmt.Errorf("%w: %s", err, msg)
		}
		return "", err
	}
	return stdout.String(), nil
}

// gitNullList runs a -z git listing command so filenames containing spaces or
// quotes are split unambiguously on NUL bytes.
func gitNullList(ctx context.Context, dir string, args ...string) ([]string, error) {
	raw, err := gitOutput(ctx, dir, args...)
	if err != nil {
		return nil, err
	}
	if raw == "" {
		return nil, nil
	}
	parts := strings.Split(raw, "\x00")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p != "" {
			out = append(out, filepath.ToSlash(p))
		}
	}
	return out, nil
}

func appendWithNewline(buf *strings.Builder, chunk string) {
	if chunk == "" {
		return
	}
	if buf.Len() > 0 && !strings.HasSuffix(buf.String(), "\n") {
		buf.WriteByte('\n')
	}
	buf.WriteString(chunk)
}

func dedupeAndSort(files []string) []string {
	if len(files) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(files))
	out := make([]string, 0, len(files))
	for _, f := range files {
		if f == "" {
			continue
		}
		if _, ok := seen[f]; ok {
			continue
		}
		seen[f] = struct{}{}
		out = append(out, f)
	}
	sort.Strings(out)
	return out
}

// truncateUTF8 shortens s to at most maxBytes without splitting a multi-byte
// UTF-8 rune.
func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	end := maxBytes
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end]
}
