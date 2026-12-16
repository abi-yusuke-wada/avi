package gitjob

import (
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// 手元だけで変えたパスは VM に書き込み、手元と VM で一致した版として記録する。
// VM 側も変えていたパスは書き込まない。取り込んだ版は VM の基準と HEAD に
// 入るので、終了時のパッチにも、VM の git status にも出ない。
func TestImportHostChanges(t *testing.T) {
	f := newMirrorFixture(t)
	writeMirrorFile(t, f.repo, "edited", "base\n")
	writeMirrorFile(t, f.repo, "both", "base\n")
	writeMirrorFile(t, f.repo, "dir/deleted", "base\n")
	writeMirrorFile(t, f.repo, "secrets/token", "do not send\n")
	f.start()
	baseline, err := gitOutput(f.ctx, f.vm, io.Discard, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	writeMirrorFile(t, f.repo, "edited", "host\n")
	writeMirrorFile(t, f.repo, "added/new", "host\n")
	writeMirrorFile(t, f.repo, "both", "host\n")
	writeMirrorFile(t, f.repo, "secrets/token", "changed secret\n")
	if err := os.RemoveAll(filepath.Join(f.repo, "dir")); err != nil {
		t.Fatal(err)
	}
	writeMirrorFile(t, f.vm, "both", "VM\n")

	imp, err := f.mirror.PrepareImport(f.ctx, f.scratch)
	if err != nil {
		t.Fatal(err)
	}
	defer imp.Close()
	want := []HostChange{{"dir/deleted", "deleted"}, {"added/new", "added"}, {"both", "edited"}, {"edited", "edited"}}
	if !slices.Equal(imp.Changes, want) {
		t.Fatalf("changes = %v, want %v", imp.Changes, want)
	}
	result, err := ImportHostChanges(f.ctx, f.vm, baseline, imp.Archive, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(result.Refused, []string{"both"}) || !slices.Equal(result.Imported, []string{"dir/deleted", "added/new", "edited"}) {
		t.Fatalf("imported %q, refused %q", result.Imported, result.Refused)
	}
	f.mirror.FinishImport(imp, result.Refused)
	checkMirrorFile(t, f.vm, "edited", "host\n")
	checkMirrorFile(t, f.vm, "added/new", "host\n")
	checkMirrorFile(t, f.vm, "both", "VM\n")
	if _, err := os.Lstat(filepath.Join(f.vm, "dir")); !os.IsNotExist(err) {
		t.Fatalf("deleted file's directory is still in the VM: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(f.vm, "secrets")); !os.IsNotExist(err) {
		t.Fatalf("an excluded host path reached the VM: %v", err)
	}
	patch := string(result.Patch)
	for _, line := range []string{"diff --git a/edited b/edited", "+host", "diff --git a/dir/deleted b/dir/deleted", "diff --git a/added/new b/added/new"} {
		if !strings.Contains(patch, line) {
			t.Fatalf("import patch lacks %q:\n%s", line, patch)
		}
	}
	if strings.Contains(patch, "both") || strings.Contains(patch, "secret") {
		t.Fatalf("import patch contains paths that were not imported:\n%s", patch)
	}

	// 終了時のパッチは、VM で変えた both だけ。
	var diff strings.Builder
	if err := Diff(f.ctx, f.vm, "", result.Baseline, &diff, io.Discard); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(diff.String(), "diff --git a/both b/both") || strings.Contains(diff.String(), "edited") || strings.Contains(diff.String(), "added/new") || strings.Contains(diff.String(), "dir/deleted") {
		t.Fatalf("VM patch after import:\n%s", diff.String())
	}
	// エージェントの git status にも、取り込んだパスは出ない。
	status, err := gitOutput(f.ctx, f.vm, io.Discard, "status", "--porcelain")
	if err != nil {
		t.Fatal(err)
	}
	if status != " M both" {
		t.Fatalf("VM git status after import: %q", status)
	}
	// 次の反映では、VM が変えた both だけが競合になり、取り込んだパスは動かない。
	f.apply("both")
	checkMirrorFile(t, f.repo, "edited", "host\n")
	checkMirrorFile(t, f.repo, "added/new", "host\n")
	again, err := f.mirror.PrepareImport(f.ctx, f.scratch)
	if err != nil || again != nil {
		t.Fatalf("second import: %v, %v", again, err)
	}
}

// 実行権限だけの変更、シンボリックリンク、ファイルとディレクトリの入れ替えも
// 取り込む。VM で入れ子のリポジトリになったパスの下には書き込まない。
func TestImportHostChangesHandlesTypesAndNestedCheckouts(t *testing.T) {
	f := newMirrorFixture(t)
	writeMirrorFile(t, f.repo, "tool", "#!/bin/sh\n")
	writeMirrorFile(t, f.repo, "swap", "file\n")
	writeMirrorFile(t, f.repo, "folded/inner", "dir\n")
	writeMirrorFile(t, f.repo, "nested/file", "base\n")
	f.start()
	baseline, err := gitOutput(f.ctx, f.vm, io.Discard, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(f.repo, "tool"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("tool", filepath.Join(f.repo, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(f.repo, "swap")); err != nil {
		t.Fatal(err)
	}
	writeMirrorFile(t, f.repo, "swap/inner", "dir\n")
	if err := os.RemoveAll(filepath.Join(f.repo, "folded")); err != nil {
		t.Fatal(err)
	}
	writeMirrorFile(t, f.repo, "folded", "file\n")
	writeMirrorFile(t, f.repo, "nested/file", "host\n")
	if _, err := gitOutput(f.ctx, filepath.Join(f.vm, "nested"), io.Discard, "init", "--quiet", "--template="); err != nil {
		t.Fatal(err)
	}

	imp, err := f.mirror.PrepareImport(f.ctx, f.scratch)
	if err != nil {
		t.Fatal(err)
	}
	defer imp.Close()
	result, err := ImportHostChanges(f.ctx, f.vm, baseline, imp.Archive, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(result.Refused, []string{"nested/file"}) {
		t.Fatalf("imported %q, refused %q", result.Imported, result.Refused)
	}
	f.mirror.FinishImport(imp, result.Refused)
	if info, err := os.Stat(filepath.Join(f.vm, "tool")); err != nil || info.Mode().Perm()&0o100 == 0 {
		t.Fatalf("executable bit was not imported: %v, %v", info, err)
	}
	if target, err := os.Readlink(filepath.Join(f.vm, "link")); err != nil || target != "tool" {
		t.Fatalf("symlink in the VM: %q, %v", target, err)
	}
	checkMirrorFile(t, f.vm, "swap/inner", "dir\n")
	checkMirrorFile(t, f.vm, "folded", "file\n")
	checkMirrorFile(t, f.vm, "nested/file", "base\n")
	var diff strings.Builder
	if err := Diff(f.ctx, f.vm, "", result.Baseline, &diff, io.Discard); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(diff.String(), "tool") || strings.Contains(diff.String(), "link") || strings.Contains(diff.String(), "swap") || strings.Contains(diff.String(), "folded") {
		t.Fatalf("VM patch after import:\n%s", diff.String())
	}
}
