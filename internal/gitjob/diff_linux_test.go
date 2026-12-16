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

// 共有済みのファイルの一覧を作った後に、そのファイルが消えたり、ディレクトリに
// 置き換わったりしても、パッチ全体を失敗させない。使えなくなったパスを除いて
// やり直し、ほかの編集はパッチに入れる。置き換わったディレクトリの下の、
// 共有していない無視ファイルは入れない。
func TestDiffKeepingSkipsSharedFileChangedBeforeAdd(t *testing.T) {
	for _, tc := range []struct{ name, change string }{
		{"removed", `rm -f "$AVI_TEST_TARGET"`},
		{"replaced with a directory", `rm -f "$AVI_TEST_TARGET" && mkdir "$AVI_TEST_TARGET" && echo private > "$AVI_TEST_TARGET/secret.cache"`},
		// update-index は入れ子のチェックアウトを Gitlink として加えて成功する。
		{"replaced with a nested checkout", `(unset GIT_INDEX_FILE GIT_DIR GIT_WORK_TREE; rm -f "$AVI_TEST_TARGET" && "$AVI_TEST_GIT" init -q "$AVI_TEST_TARGET" && "$AVI_TEST_GIT" -C "$AVI_TEST_TARGET" -c user.name=t -c user.email=t@example.test commit -q --allow-empty -m nested)`},
	} {
		t.Run(tc.name, func(t *testing.T) {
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
			writeMirrorFile(t, workdir, "a.cache", "changed\n")
			writeMirrorFile(t, workdir, "b.cache", "kept\n")

			// 一覧を渡す update-index の直前に、一度だけ a.cache を変える。
			realGit, err := exec.LookPath("git")
			if err != nil {
				t.Fatal(err)
			}
			tools := t.TempDir()
			script := "#!/bin/sh\n" +
				"case \" $* \" in *\" --stdin \"*)\n" +
				"\tif [ ! -e \"$AVI_TEST_MARKER\" ]; then : > \"$AVI_TEST_MARKER\"; " + tc.change + "; fi;;\n" +
				"esac\n" +
				"exec '" + realGit + "' \"$@\"\n"
			if err := os.WriteFile(filepath.Join(tools, "git"), []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			marker := filepath.Join(tools, "changed")
			t.Setenv("PATH", tools+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("AVI_TEST_MARKER", marker)
			t.Setenv("AVI_TEST_TARGET", filepath.Join(workdir, "a.cache"))
			t.Setenv("AVI_TEST_GIT", realGit)

			var patch bytes.Buffer
			if err := DiffKeeping(ctx, workdir, "", commit, []string{"a.cache", "b.cache"}, &patch, &log); err != nil {
				t.Fatalf("diff: %v\n%s", err, &log)
			}
			if _, err := os.Stat(marker); err != nil {
				t.Fatalf("the shared file was not changed before the index update: %v", err)
			}
			if !strings.Contains(patch.String(), "+kept\n") || strings.Contains(patch.String(), "a.cache") || strings.Contains(patch.String(), "160000") {
				t.Fatalf("unexpected patch:\n%s", &patch)
			}
		})
	}
}
