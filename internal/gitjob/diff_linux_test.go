package gitjob

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// 共有済みのファイルの一覧を作った後に、そのファイルが消えても、パッチ全体を
// 失敗させない。消えたパスを除いてやり直し、ほかの編集はパッチに入れる。
func TestDiffKeepingSkipsSharedFileRemovedBeforeAdd(t *testing.T) {
	ctx := context.Background()
	workdir := t.TempDir()
	var log bytes.Buffer
	git := func(args ...string) string {
		t.Helper()
		output, err := gitOutput(ctx, workdir, &log, args...)
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, &log)
		}
		return output
	}
	writeMirrorFile(t, workdir, ".gitignore", "*.cache\n")
	git("init", "--quiet", "--template=")
	git("add", ".gitignore")
	git("-c", "user.name=Avi test", "-c", "user.email=avi@example.test", "commit", "--quiet", "-m", "base")
	commit := git("rev-parse", "HEAD")
	writeMirrorFile(t, workdir, "a.cache", "removed\n")
	writeMirrorFile(t, workdir, "b.cache", "kept\n")

	// 一覧を渡す git add の直前に、一度だけ a.cache を消す。
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	tools := t.TempDir()
	script := "#!/bin/sh\n" +
		"case \" $* \" in *\" --pathspec-file-nul \"*)\n" +
		"\tif [ ! -e \"$AVI_TEST_MARKER\" ]; then : > \"$AVI_TEST_MARKER\"; rm -f \"$AVI_TEST_REMOVE\"; fi;;\n" +
		"esac\n" +
		"exec '" + realGit + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(tools, "git"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(tools, "removed")
	t.Setenv("PATH", tools+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("AVI_TEST_MARKER", marker)
	t.Setenv("AVI_TEST_REMOVE", filepath.Join(workdir, "a.cache"))

	var patch bytes.Buffer
	if err := DiffKeeping(ctx, workdir, "", commit, []string{"a.cache", "b.cache"}, &patch, &log); err != nil {
		t.Fatalf("diff: %v\n%s", err, &log)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("the shared file was not removed before git add: %v", err)
	}
	if !strings.Contains(patch.String(), "+kept\n") || strings.Contains(patch.String(), "a.cache") {
		t.Fatalf("unexpected patch:\n%s", &patch)
	}
}
