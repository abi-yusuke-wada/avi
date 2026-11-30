package gitjob

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckoutAndDiff(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	source := filepath.Join(root, "source")
	if err := os.Mkdir(source, 0o700); err != nil {
		t.Fatal(err)
	}
	git := func(dir string, args ...string) string {
		t.Helper()
		var log bytes.Buffer
		output, err := gitOutput(ctx, dir, &log, args...)
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, &log)
		}
		return output
	}
	write := func(dir, name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	commit := func(dir, message string) {
		t.Helper()
		git(dir, "-c", "user.name=Avi test", "-c", "user.email=avi@example.test", "commit", "-m", message)
	}
	git(source, "init", "--quiet", "--template=")
	write(source, ".gitignore", "ignored\n")
	write(source, "old.txt", "old\n")
	git(source, "add", "--all")
	commit(source, "initial")

	// Fetch the exact commit even if it is reachable only from a detached
	// HEAD in a linked worktree.
	sourceWorktree := filepath.Join(root, "source worktree")
	git(source, "worktree", "add", "--detach", sourceWorktree)
	write(sourceWorktree, "old.txt", "base\n")
	git(sourceWorktree, "add", "old.txt")
	commit(sourceWorktree, "detached base")
	base := git(sourceWorktree, "rev-parse", "HEAD")
	write(sourceWorktree, "old.txt", "uncommitted source edit\n")
	write(sourceWorktree, "source-only.txt", "untracked source file\n")
	before := git(sourceWorktree, "status", "--porcelain=v1")

	var log bytes.Buffer
	workdir := filepath.Join(root, "checkout")
	gitDir := filepath.Join(root, "checkout.git")
	resolved, err := Checkout(ctx, sourceWorktree, "HEAD", workdir, gitDir, &log)
	if err != nil {
		t.Fatalf("checkout: %v\n%s", err, &log)
	}
	if got := git(workdir, "rev-parse", "HEAD"); resolved != base || got != base {
		t.Fatalf("checkout resolved %s and checked out %s, want %s", resolved, got, base)
	}
	if status := git(workdir, "status", "--porcelain=v1"); status != "" {
		t.Fatalf("checkout is dirty: %s", status)
	}
	if err := os.Remove(filepath.Join(workdir, "old.txt")); err != nil {
		t.Fatal(err)
	}
	write(workdir, "new.txt", "staged content\n")
	git(workdir, "add", "new.txt")
	write(workdir, "new.txt", "final content\n")
	write(workdir, "new.bin", "\x00\x01\x02")
	write(workdir, "ignored", "ignore this\n")

	var patch bytes.Buffer
	if err := Diff(ctx, workdir, gitDir, resolved, &patch, &log); err != nil {
		t.Fatalf("diff: %v\n%s", err, &log)
	}
	for _, expected := range []string{"deleted file mode", "-base\n", "+final content\n", "GIT binary patch"} {
		if !strings.Contains(patch.String(), expected) {
			t.Errorf("patch missing %q:\n%s", expected, &patch)
		}
	}
	for _, unexpected := range []string{"ignored", "staged content", "source-only"} {
		if strings.Contains(patch.String(), unexpected) {
			t.Errorf("patch contains %q:\n%s", unexpected, &patch)
		}
	}
	if staged := git(workdir, "show", ":new.txt"); staged != "staged content" {
		t.Errorf("checkout index changed: %q", staged)
	}
	if after := git(sourceWorktree, "status", "--porcelain=v1"); after != before {
		t.Errorf("source status changed from %q to %q", before, after)
	}
}

// An agent can replace the checkout's .git, but Diff runs on the host with
// the Git directory Avi created outside the checkout.
func TestDiffIgnoresAgentGitConfiguration(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	source := filepath.Join(root, "source")
	if err := os.Mkdir(source, 0o700); err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	for _, args := range [][]string{
		{"init", "--quiet", "--template="},
		{"commit", "--quiet", "--allow-empty", "-m", "base"},
	} {
		args = append([]string{"-c", "user.name=Avi test", "-c", "user.email=avi@example.test"}, args...)
		if _, err := gitOutput(ctx, source, &log, args...); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, &log)
		}
	}
	workdir, gitDir := filepath.Join(root, "checkout"), filepath.Join(root, "checkout.git")
	commit, err := Checkout(ctx, source, "HEAD", workdir, gitDir, &log)
	if err != nil {
		t.Fatalf("checkout: %v\n%s", err, &log)
	}
	if info, err := os.Lstat(filepath.Join(workdir, ".git")); err != nil || info.IsDir() {
		t.Fatalf("checkout .git should be a file pointing outside the checkout: %v, %v", info, err)
	}
	marker := filepath.Join(root, "filter-ran")
	if err := os.Remove(filepath.Join(workdir, ".git")); err != nil {
		t.Fatal(err)
	}
	if _, err := gitOutput(ctx, workdir, &log, "init", "--quiet", "--template="); err != nil {
		t.Fatal(err)
	}
	config := "[filter \"agent\"]\n\tclean = touch " + marker + "; cat\n"
	if err := os.WriteFile(filepath.Join(workdir, ".git", "config"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workdir, ".gitattributes"), []byte("* filter=agent\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workdir, "new.txt"), []byte("agent edit\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var patch bytes.Buffer
	if err := Diff(ctx, workdir, gitDir, commit, &patch, &log); err != nil {
		t.Fatalf("diff: %v\n%s", err, &log)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("Diff ran a filter from the agent's Git configuration: %v", err)
	}
	if !strings.Contains(patch.String(), "+agent edit\n") || strings.Contains(patch.String(), "a/.git/") {
		t.Fatalf("unexpected patch:\n%s", &patch)
	}
}
