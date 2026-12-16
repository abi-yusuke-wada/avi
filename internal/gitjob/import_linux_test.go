package gitjob

import (
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

func (f *mirrorFixture) vmGit(args ...string) string {
	f.t.Helper()
	out, err := gitOutput(f.ctx, f.vm, io.Discard, args...)
	if err != nil {
		f.t.Fatalf("git %v: %v", args, err)
	}
	return out
}

// importHost は、手元の変更を VM に取り込み、VM の HEAD にもコミットする。
// 書き込まなかったパスを返す。
func (f *mirrorFixture) importHost(baseline *string, opts ImportOptions) (ImportResult, []string) {
	f.t.Helper()
	imp, err := f.mirror.PrepareImport(f.ctx, f.scratch)
	if err != nil || imp == nil {
		f.t.Fatalf("PrepareImport: %v, %v", imp, err)
	}
	defer imp.Close()
	result, err := ImportHostChanges(f.ctx, f.vm, *baseline, imp.Archive, opts, io.Discard)
	if err != nil {
		f.t.Fatal(err)
	}
	if len(result.Refused) != len(imp.Changes) {
		f.t.Fatalf("refused %v for %d changes", result.Refused, len(imp.Changes))
	}
	if err := ProtectImported(f.ctx, f.vm, result.Baseline, result.Records, io.Discard); err != nil {
		f.t.Fatal(err)
	}
	f.mirror.FinishImport(imp, result.Refused)
	*baseline = result.Baseline
	var refused []string
	for i, c := range imp.Changes {
		if result.Refused[i] {
			refused = append(refused, c.Path)
		}
	}
	return result, refused
}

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
	baseline := f.vmGit("rev-parse", "HEAD")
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
	want := []HostChange{{"dir/deleted", "deleted"}, {"added/new", "added"}, {"both", "edited"}, {"edited", "edited"}}
	if !slices.Equal(imp.Changes, want) {
		t.Fatalf("changes = %v, want %v", imp.Changes, want)
	}
	imp.Close()
	result, refused := f.importHost(&baseline, ImportOptions{})
	if !slices.Equal(refused, []string{"both"}) || !slices.Equal(result.Imported, []string{"dir/deleted", "added/new", "edited"}) {
		t.Fatalf("imported %q, refused %q", result.Imported, refused)
	}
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
	if got := f.vmGit("show", baseline+":edited"); got != "host" {
		t.Fatalf("baseline has %q for the imported file", got)
	}

	// 終了時のパッチは、VM で変えた both だけ。
	var diff strings.Builder
	if err := Diff(f.ctx, f.vm, "", baseline, &diff, io.Discard); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(diff.String(), "diff --git a/both b/both") || strings.Contains(diff.String(), "edited") || strings.Contains(diff.String(), "added/new") || strings.Contains(diff.String(), "dir/deleted") {
		t.Fatalf("VM patch after import:\n%s", diff.String())
	}
	// エージェントの git status にも、取り込んだパスは出ない。git gc も基準を消さない。
	if status := f.vmGit("status", "--porcelain"); status != " M both" {
		t.Fatalf("VM git status after import: %q", status)
	}
	if ref := f.vmGit("rev-parse", "refs/avi/baseline"); ref != baseline {
		t.Fatalf("refs/avi/baseline = %s, want %s", ref, baseline)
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
	writeMirrorFile(t, f.repo, "linked/target", "target\n")
	writeMirrorFile(t, f.repo, "nested/file", "base\n")
	if err := os.Symlink("linked", filepath.Join(f.repo, "alias")); err != nil {
		t.Fatal(err)
	}
	f.start()
	baseline := f.vmGit("rev-parse", "HEAD")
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
	// 手元でシンボリックリンクをディレクトリに置き換えた。
	if err := os.Remove(filepath.Join(f.repo, "alias")); err != nil {
		t.Fatal(err)
	}
	writeMirrorFile(t, f.repo, "alias/child", "child\n")
	writeMirrorFile(t, f.repo, "nested/file", "host\n")
	if _, err := gitOutput(f.ctx, filepath.Join(f.vm, "nested"), io.Discard, "init", "--quiet", "--template="); err != nil {
		t.Fatal(err)
	}

	_, refused := f.importHost(&baseline, ImportOptions{})
	if !slices.Equal(refused, []string{"nested/file"}) {
		t.Fatalf("refused %q", refused)
	}
	if info, err := os.Stat(filepath.Join(f.vm, "tool")); err != nil || info.Mode().Perm() != 0o711 {
		t.Fatalf("executable bits were not imported: %v, %v", info, err)
	}
	if target, err := os.Readlink(filepath.Join(f.vm, "link")); err != nil || target != "tool" {
		t.Fatalf("symlink in the VM: %q, %v", target, err)
	}
	checkMirrorFile(t, f.vm, "swap/inner", "dir\n")
	checkMirrorFile(t, f.vm, "folded", "file\n")
	checkMirrorFile(t, f.vm, "alias/child", "child\n")
	if info, err := os.Lstat(filepath.Join(f.vm, "alias")); err != nil || !info.IsDir() {
		t.Fatalf("alias in the VM: %v, %v", info, err)
	}
	checkMirrorFile(t, f.vm, "nested/file", "base\n")
	var diff strings.Builder
	if err := Diff(f.ctx, f.vm, "", baseline, &diff, io.Discard); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"tool", "link", "swap", "folded", "alias"} {
		if strings.Contains(diff.String(), name) {
			t.Fatalf("VM patch after import mentions %q:\n%s", name, diff.String())
		}
	}
	// 実行権限まで同じなので、次の反映で VM の変更には見えない。残るのは、
	// 入れ子のリポジトリのために取り込めなかったファイルだけ。
	if err := os.RemoveAll(filepath.Join(f.vm, "nested", ".git")); err != nil {
		t.Fatal(err)
	}
	f.apply()
	again, err := f.mirror.PrepareImport(f.ctx, f.scratch)
	if err != nil || again == nil || !slices.Equal(again.Changes, []HostChange{{"nested/file", "edited"}}) {
		t.Fatalf("second import: %v, %v", again, err)
	}
	again.Close()
}

// エージェントがステージした変更のあるパスは、作業ツリーが記録と同じでも
// 書き換えず、インデックスも変えない。ほかのプロセスが書き込み用に開いている
// ファイルも書き換えない。
func TestImportHostChangesKeepsStagedAndOpenVMFiles(t *testing.T) {
	f := newMirrorFixture(t)
	writeMirrorFile(t, f.repo, "staged", "base\n")
	writeMirrorFile(t, f.repo, "open", "base\n")
	writeMirrorFile(t, f.repo, "free", "base\n")
	f.start()
	baseline := f.vmGit("rev-parse", "HEAD")
	writeMirrorFile(t, f.vm, "staged", "VM staged\n")
	f.vmGit("add", "staged")
	writeMirrorFile(t, f.vm, "staged", "base\n")
	for _, name := range []string{"staged", "open", "free"} {
		writeMirrorFile(t, f.repo, name, "host\n")
	}
	open, err := os.Stat(filepath.Join(f.vm, "open"))
	if err != nil {
		t.Fatal(err)
	}
	writing := func(info fs.FileInfo) bool { return os.SameFile(info, open) }

	_, refused := f.importHost(&baseline, ImportOptions{Writing: writing})
	if !slices.Equal(refused, []string{"open", "staged"}) {
		t.Fatalf("refused %q", refused)
	}
	checkMirrorFile(t, f.vm, "free", "host\n")
	checkMirrorFile(t, f.vm, "open", "base\n")
	if got := f.vmGit("diff", "--cached", "--name-only"); got != "staged" {
		t.Fatalf("staged VM changes after import: %q", got)
	}
	if got := f.vmGit("show", ":staged"); got != "VM staged" {
		t.Fatalf("staged VM version after import: %q", got)
	}
}

// 確かめた後に VM の版が変わったら、書き込んだパスを VM の版に戻し、何も
// 取り込まなかったものとして失敗する。
func TestImportHostChangesRestoresVMVersionsOnFailure(t *testing.T) {
	f := newMirrorFixture(t)
	writeMirrorFile(t, f.repo, "a", "base\n")
	writeMirrorFile(t, f.repo, "b", "base\n")
	writeMirrorFile(t, f.repo, "gone", "base\n")
	f.start()
	baseline := f.vmGit("rev-parse", "HEAD")
	writeMirrorFile(t, f.repo, "a", "host\n")
	writeMirrorFile(t, f.repo, "b", "host\n")
	writeMirrorFile(t, f.repo, "new/file", "host\n")
	if err := os.Remove(filepath.Join(f.repo, "gone")); err != nil {
		t.Fatal(err)
	}
	imp, err := f.mirror.PrepareImport(f.ctx, f.scratch)
	if err != nil {
		t.Fatal(err)
	}
	defer imp.Close()
	importBeforeApply = func() { writeMirrorFile(t, f.vm, "new/file", "VM\n") }
	defer func() { importBeforeApply = nil }()
	result, err := ImportHostChanges(f.ctx, f.vm, baseline, imp.Archive, ImportOptions{}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "restored") || result.Baseline != baseline {
		t.Fatalf("import: baseline %s, %v", result.Baseline, err)
	}
	checkMirrorFile(t, f.vm, "a", "base\n")
	checkMirrorFile(t, f.vm, "b", "base\n")
	checkMirrorFile(t, f.vm, "gone", "base\n")
	checkMirrorFile(t, f.vm, "new/file", "VM\n")
	if leftovers, _ := filepath.Glob(filepath.Join(filepath.Dir(f.vm), "avi-import-*")); len(leftovers) != 0 {
		t.Fatalf("import directories left behind: %q", leftovers)
	}
	if status := f.vmGit("status", "--porcelain"); status != "?? new/" {
		t.Fatalf("VM git status after the failed import: %q", status)
	}
}

// 差分が上限を超えたら、取り込みはしたうえで差分だけを返さない。
func TestImportHostChangesOmitsLargePatch(t *testing.T) {
	f := newMirrorFixture(t)
	writeMirrorFile(t, f.repo, "a", "base\n")
	f.start()
	baseline := f.vmGit("rev-parse", "HEAD")
	writeMirrorFile(t, f.repo, "a", strings.Repeat("host\n", 100))
	result, refused := f.importHost(&baseline, ImportOptions{PatchLimit: 64})
	if len(refused) != 0 || !result.PatchOmitted || result.Patch != nil {
		t.Fatalf("refused %q, omitted %v, patch %d bytes", refused, result.PatchOmitted, len(result.Patch))
	}
	checkMirrorFile(t, f.vm, "a", strings.Repeat("host\n", 100))
}

// HEAD やインデックスを更新できなければ、HEAD を戻して失敗を返し、同じ版で
// やり直せる。
func TestProtectImportedRetriesAfterFailure(t *testing.T) {
	f := newMirrorFixture(t)
	writeMirrorFile(t, f.repo, "a", "base\n")
	f.start()
	baseline := f.vmGit("rev-parse", "HEAD")
	writeMirrorFile(t, f.repo, "a", "host\n")
	imp, err := f.mirror.PrepareImport(f.ctx, f.scratch)
	if err != nil {
		t.Fatal(err)
	}
	defer imp.Close()
	result, err := ImportHostChanges(f.ctx, f.vm, baseline, imp.Archive, ImportOptions{}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	lock := filepath.Join(f.vm, ".git", "index.lock")
	if err := os.WriteFile(lock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ProtectImported(f.ctx, f.vm, result.Baseline, result.Records, io.Discard); err == nil {
		t.Fatal("ProtectImported succeeded with a locked index")
	}
	if head := f.vmGit("rev-parse", "HEAD"); head != baseline {
		t.Fatalf("HEAD moved to %s after the failed index update", head)
	}
	if err := syscall.Unlink(lock); err != nil {
		t.Fatal(err)
	}
	if err := ProtectImported(f.ctx, f.vm, result.Baseline, result.Records, io.Discard); err != nil {
		t.Fatal(err)
	}
	if got := f.vmGit("show", "HEAD:a"); got != "host" {
		t.Fatalf("HEAD has %q", got)
	}
	if status := f.vmGit("status", "--porcelain"); status != "" {
		t.Fatalf("VM git status: %q", status)
	}
}
