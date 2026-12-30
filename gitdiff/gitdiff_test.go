package gitdiff

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=Test User",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test User",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func initTestRepo(t *testing.T) (repo string, headSHA string) {
	t.Helper()
	repo = t.TempDir()
	runGit(t, repo, "init", "-b", "main")
	writeFile(t, filepath.Join(repo, "app.go"), "package main\n\nfunc main() {}\n")
	writeFile(t, filepath.Join(repo, "README.md"), "# demo\n")
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-m", "initial commit")
	headSHA = runGit(t, repo, "rev-parse", "HEAD")
	return repo, headSHA
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func TestCollectWorkingTreeIncludesStagedUnstagedAndUntracked(t *testing.T) {
	repo, headSHA := initTestRepo(t)

	// Unstaged modification.
	writeFile(t, filepath.Join(repo, "app.go"), "package main\n\nfunc main() { println(\"hi\") }\n")
	// Staged modification.
	writeFile(t, filepath.Join(repo, "README.md"), "# demo updated\n")
	runGit(t, repo, "add", "README.md")
	// Untracked file inside a nested directory.
	writeFile(t, filepath.Join(repo, "pkg", "helper.go"), "package pkg\n\nfunc Helper() int { return 42 }\n")
	// Ignored file must be excluded.
	writeFile(t, filepath.Join(repo, ".gitignore"), "*.log\n")
	runGit(t, repo, "add", ".gitignore")
	writeFile(t, filepath.Join(repo, "debug.log"), "secret noise\n")

	res, err := Collect(context.Background(), Options{Repo: repo})
	if err != nil {
		t.Fatalf("Collect failed: %v", err)
	}
	if res.BaseSHA != headSHA {
		t.Errorf("BaseSHA = %q, want %q", res.BaseSHA, headSHA)
	}
	if res.BaseRef != "HEAD" {
		t.Errorf("BaseRef = %q, want HEAD", res.BaseRef)
	}
	if res.HeadRef != "WORKTREE" {
		t.Errorf("HeadRef = %q, want WORKTREE", res.HeadRef)
	}
	if res.Truncated {
		t.Errorf("expected Truncated=false")
	}

	wantFiles := []string{".gitignore", "README.md", "app.go", "pkg/helper.go"}
	if !reflect.DeepEqual(res.Files, wantFiles) {
		t.Errorf("Files = %v, want %v", res.Files, wantFiles)
	}
	for _, needle := range []string{
		`println("hi")`,
		"# demo updated",
		"func Helper() int { return 42 }",
		"pkg/helper.go",
	} {
		if !strings.Contains(res.Patch, needle) {
			t.Errorf("patch missing %q:\n%s", needle, res.Patch)
		}
	}
	if strings.Contains(res.Patch, "secret noise") {
		t.Errorf("patch should exclude gitignored file content:\n%s", res.Patch)
	}
}

func TestCollectStagedOnly(t *testing.T) {
	repo, headSHA := initTestRepo(t)

	writeFile(t, filepath.Join(repo, "README.md"), "# staged change\n")
	runGit(t, repo, "add", "README.md")
	// Unstaged and untracked changes must NOT appear.
	writeFile(t, filepath.Join(repo, "app.go"), "package main\n// unstaged\n")
	writeFile(t, filepath.Join(repo, "untracked.txt"), "ignore me\n")

	res, err := Collect(context.Background(), Options{Repo: repo, Staged: true})
	if err != nil {
		t.Fatalf("Collect staged failed: %v", err)
	}
	if res.BaseSHA != headSHA {
		t.Errorf("BaseSHA = %q, want %q", res.BaseSHA, headSHA)
	}
	if res.BaseRef != "HEAD" || res.HeadRef != "INDEX" {
		t.Errorf("refs = (%q, %q), want (HEAD, INDEX)", res.BaseRef, res.HeadRef)
	}
	if !reflect.DeepEqual(res.Files, []string{"README.md"}) {
		t.Errorf("Files = %v, want [README.md]", res.Files)
	}
	if !strings.Contains(res.Patch, "# staged change") {
		t.Errorf("patch missing staged change:\n%s", res.Patch)
	}
	if strings.Contains(res.Patch, "unstaged") || strings.Contains(res.Patch, "ignore me") {
		t.Errorf("staged patch leaked unstaged/untracked content:\n%s", res.Patch)
	}
}

func TestCollectCommitRange(t *testing.T) {
	repo, baseSHA := initTestRepo(t)

	writeFile(t, filepath.Join(repo, "app.go"), "package main\n\nfunc main() { println(1) }\n")
	writeFile(t, filepath.Join(repo, "new.go"), "package main\n\nvar X = 1\n")
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-m", "second commit")
	headSHA := runGit(t, repo, "rev-parse", "HEAD")

	// Uncommitted change should be ignored in range mode.
	writeFile(t, filepath.Join(repo, "README.md"), "# dirty\n")

	res, err := Collect(context.Background(), Options{Repo: repo, Base: baseSHA, Head: headSHA})
	if err != nil {
		t.Fatalf("Collect range failed: %v", err)
	}
	if res.BaseSHA != baseSHA {
		t.Errorf("BaseSHA = %q, want %q", res.BaseSHA, baseSHA)
	}
	if res.BaseRef != baseSHA || res.HeadRef != headSHA {
		t.Errorf("refs = (%q, %q), want (%q, %q)", res.BaseRef, res.HeadRef, baseSHA, headSHA)
	}
	wantFiles := []string{"app.go", "new.go"}
	if !reflect.DeepEqual(res.Files, wantFiles) {
		t.Errorf("Files = %v, want %v", res.Files, wantFiles)
	}
	if !strings.Contains(res.Patch, "println(1)") || !strings.Contains(res.Patch, "var X = 1") {
		t.Errorf("range patch missing expected changes:\n%s", res.Patch)
	}
	if strings.Contains(res.Patch, "# dirty") {
		t.Errorf("range patch should ignore dirty working tree:\n%s", res.Patch)
	}
}

func TestCollectTruncatesAtMaxBytesAndKeepsFullFileList(t *testing.T) {
	repo, _ := initTestRepo(t)
	writeFile(t, filepath.Join(repo, "big.txt"), strings.Repeat("abcdefghij\n", 100))
	writeFile(t, filepath.Join(repo, "small.txt"), "hi\n")

	res, err := Collect(context.Background(), Options{Repo: repo, MaxBytes: 120})
	if err != nil {
		t.Fatalf("Collect with MaxBytes failed: %v", err)
	}
	if !res.Truncated {
		t.Fatalf("expected Truncated=true")
	}
	if len(res.Patch) > 120 {
		t.Fatalf("len(Patch) = %d, want <= 120", len(res.Patch))
	}
	wantFiles := []string{"big.txt", "small.txt"}
	if !reflect.DeepEqual(res.Files, wantFiles) {
		t.Errorf("Files = %v, want %v", res.Files, wantFiles)
	}
}

func TestCollectRejectsNonGitDirectory(t *testing.T) {
	dir := t.TempDir()
	_, err := Collect(context.Background(), Options{Repo: dir})
	if err == nil {
		t.Fatal("expected error for non-git directory, got nil")
	}
	if !strings.Contains(strings.ToLower(err.Error()), "git") {
		t.Errorf("expected error mentioning git, got %q", err.Error())
	}
}

func TestCollectRejectsStagedWithRefs(t *testing.T) {
	repo, _ := initTestRepo(t)
	_, err := Collect(context.Background(), Options{Repo: repo, Staged: true, Base: "HEAD"})
	if err == nil {
		t.Fatal("expected error when combining Staged with Base")
	}
}

func TestCollectCleanRepoReturnsEmptyPatch(t *testing.T) {
	repo, headSHA := initTestRepo(t)
	res, err := Collect(context.Background(), Options{Repo: repo})
	if err != nil {
		t.Fatalf("Collect on clean repo failed: %v", err)
	}
	if res.BaseSHA != headSHA {
		t.Errorf("BaseSHA = %q, want %q", res.BaseSHA, headSHA)
	}
	if res.Patch != "" || len(res.Files) != 0 || res.Truncated {
		t.Errorf("expected empty clean result, got %+v", res)
	}
}
