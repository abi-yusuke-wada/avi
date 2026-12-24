package gitjob

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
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
	if !slices.Equal(refused, []string{"both"}) || !slices.Equal(result.Imported, []string{"added/new", "edited"}) || !slices.Equal(result.Removed, []string{"dir/deleted"}) {
		t.Fatalf("imported %q, removed %q, refused %q", result.Imported, result.Removed, refused)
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
// 書き換えない（インデックスから戻すと手元の編集が消えるので、作業ツリーにも
// 入れない）。ほかのプロセスが書き込み用に開いているファイルも書き換えない。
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

	result, refused := f.importHost(&baseline, ImportOptions{Writing: writing})
	if !slices.Equal(refused, []string{"open", "staged"}) {
		t.Fatalf("refused %q", refused)
	}
	// アーカイブの項目は名前の順（free、open、staged）。
	if !slices.Equal(result.Staged, []bool{false, false, true}) {
		t.Fatalf("refused for staged changes: %v", result.Staged)
	}
	checkMirrorFile(t, f.vm, "free", "host\n")
	checkMirrorFile(t, f.vm, "staged", "base\n")
	checkMirrorFile(t, f.vm, "open", "base\n")
	if got := f.vmGit("show", ":staged"); got != "VM staged" {
		t.Fatalf("staged VM version after import: %q", got)
	}
	if got := f.vmGit("show", "HEAD:free"); got != "host" {
		t.Fatalf("HEAD version after import: %q", got)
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

// HEAD やインデックスに記録できなければ、作業ツリーと HEAD を元に戻して失敗し、
// 次の取り込みでやり直せる。
func TestImportHostChangesRollsBackWhenGitFails(t *testing.T) {
	f := newMirrorFixture(t)
	writeMirrorFile(t, f.repo, "a", "base\n")
	f.start()
	baseline := f.vmGit("rev-parse", "HEAD")
	writeMirrorFile(t, f.repo, "a", "host\n")
	writeMirrorFile(t, f.repo, "new", "host\n")
	imp, err := f.mirror.PrepareImport(f.ctx, f.scratch)
	if err != nil {
		t.Fatal(err)
	}
	defer imp.Close()
	lock := filepath.Join(f.vm, ".git", "index.lock")
	if err := os.WriteFile(lock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	result, err := ImportHostChanges(f.ctx, f.vm, baseline, imp.Archive, ImportOptions{}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "restored") || result.Baseline != baseline {
		t.Fatalf("import with a locked index: baseline %s, %v", result.Baseline, err)
	}
	checkMirrorFile(t, f.vm, "a", "base\n")
	if _, err := os.Lstat(filepath.Join(f.vm, "new")); !os.IsNotExist(err) {
		t.Fatalf("new file left after the failed import: %v", err)
	}
	if head := f.vmGit("rev-parse", "HEAD"); head != baseline {
		t.Fatalf("HEAD moved to %s after the failed import", head)
	}
	if err := syscall.Unlink(lock); err != nil {
		t.Fatal(err)
	}
	_, refused := f.importHost(&baseline, ImportOptions{})
	if len(refused) != 0 {
		t.Fatalf("refused %q", refused)
	}
	if got := f.vmGit("show", "HEAD:a"); got != "host" {
		t.Fatalf("HEAD has %q", got)
	}
	if status := f.vmGit("status", "--porcelain"); status != "" {
		t.Fatalf("VM git status: %q", status)
	}
}

// 取り込んだ版は git add と同じく .gitattributes の正規化を通して記録するので、
// VM で触らなければ終了時のパッチに出ない。
func TestImportHostChangesNormalizesLikeGitAdd(t *testing.T) {
	f := newMirrorFixture(t)
	writeMirrorFile(t, f.repo, ".gitattributes", "*.txt text eol=lf\n")
	writeMirrorFile(t, f.repo, "f.txt", "base\n")
	f.start()
	baseline := f.vmGit("rev-parse", "HEAD")
	writeMirrorFile(t, f.repo, "f.txt", "host\r\nline\r\n")
	f.importHost(&baseline, ImportOptions{})
	checkMirrorFile(t, f.vm, "f.txt", "host\r\nline\r\n")
	var diff strings.Builder
	if err := Diff(f.ctx, f.vm, "", baseline, &diff, io.Discard); err != nil {
		t.Fatal(err)
	}
	if diff.Len() != 0 {
		t.Fatalf("VM patch after importing a CRLF file:\n%s", diff.String())
	}
	if status := f.vmGit("status", "--porcelain"); status != "" {
		t.Fatalf("VM git status: %q", status)
	}
	// 属性のないファイルも、core.autocrlf が有効なら同じく正規化する。
	f.vmGit("config", "core.autocrlf", "input")
	writeMirrorFile(t, f.repo, "plain.dat", "host\r\n")
	f.importHost(&baseline, ImportOptions{})
	if got := f.vmGit("cat-file", "-p", "HEAD:plain.dat"); got != "host" {
		t.Fatalf("recorded %q with core.autocrlf", got)
	}
	if status := f.vmGit("status", "--porcelain"); status != "" {
		t.Fatalf("VM git status with core.autocrlf: %q", status)
	}
}

// 同じ取り込みで .gitattributes も変わったら、書き込んだ後の属性で記録する。
func TestImportHostChangesUsesImportedAttributes(t *testing.T) {
	f := newMirrorFixture(t)
	writeMirrorFile(t, f.repo, "base", "base\n")
	f.start()
	baseline := f.vmGit("rev-parse", "HEAD")
	writeMirrorFile(t, f.repo, ".gitattributes", "*.txt text eol=lf\n")
	writeMirrorFile(t, f.repo, "f.txt", "host\r\n")
	if _, refused := f.importHost(&baseline, ImportOptions{}); len(refused) != 0 {
		t.Fatalf("refused %q", refused)
	}
	checkMirrorFile(t, f.vm, "f.txt", "host\r\n")
	if got := f.vmGit("cat-file", "-p", "HEAD:f.txt"); got != "host" {
		t.Fatalf("HEAD has %q", got)
	}
	var diff strings.Builder
	if err := Diff(f.ctx, f.vm, "", baseline, &diff, io.Discard); err != nil {
		t.Fatal(err)
	}
	if diff.Len() != 0 {
		t.Fatalf("VM patch after importing attributes with a CRLF file:\n%s", diff.String())
	}
	if status := f.vmGit("status", "--porcelain"); status != "" {
		t.Fatalf("VM git status: %q", status)
	}
}

// 取り込んだ .gitattributes で git add の結果だけが変わる、VM で触っていない
// ファイルは、終了時のパッチに入れない。VM で編集したファイルは入れる。
func TestImportHostChangesRenormalizesUntouchedFiles(t *testing.T) {
	f := newMirrorFixture(t)
	writeMirrorFile(t, f.repo, ".gitattributes", "*.txt -text\n")
	writeMirrorFile(t, f.repo, "untouched.txt", "one\r\ntwo\r\n")
	writeMirrorFile(t, f.repo, "edited.txt", "one\r\ntwo\r\n")
	f.start()
	baseline := f.vmGit("rev-parse", "HEAD")
	writeMirrorFile(t, f.vm, "edited.txt", "one\r\nVM\r\n")
	// コミットのない入れ子のリポジトリがあっても、比べられる。
	if err := os.MkdirAll(filepath.Join(f.vm, "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "init", "-q", filepath.Join(f.vm, "nested")).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	writeMirrorFile(t, f.vm, "nested/file", "nested\n")
	writeMirrorFile(t, f.repo, ".gitattributes", "*.txt text eol=lf\n")
	if _, refused := f.importHost(&baseline, ImportOptions{}); len(refused) != 0 {
		t.Fatalf("refused %q", refused)
	}
	checkMirrorFile(t, f.vm, "untouched.txt", "one\r\ntwo\r\n")
	// コミットのない入れ子のリポジトリがあると、終了時のパッチの git add --all は
	// 失敗する。パッチを作る前に片付ける。
	if err := os.RemoveAll(filepath.Join(f.vm, "nested")); err != nil {
		t.Fatal(err)
	}
	var diff strings.Builder
	if err := Diff(f.ctx, f.vm, "", baseline, &diff, io.Discard); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(diff.String(), "untouched.txt") || strings.Contains(diff.String(), ".gitattributes") || !strings.Contains(diff.String(), "b/edited.txt") || !strings.Contains(diff.String(), "+VM") {
		t.Fatalf("VM patch after importing new attributes:\n%s", diff.String())
	}
}

// 取り込んだ .gitignore のために無視対象になる VM の未追跡のファイルは、共有済みの
// ファイルとして送り続けられるよう返す。
func TestImportHostChangesReportsNewlyIgnoredFiles(t *testing.T) {
	f := newMirrorFixture(t)
	writeMirrorFile(t, f.repo, "base", "base\n")
	f.start()
	baseline := f.vmGit("rev-parse", "HEAD")
	writeMirrorFile(t, f.vm, "out.log", "VM output\n")
	writeMirrorFile(t, f.vm, "kept.txt", "VM\n")
	writeMirrorFile(t, f.repo, ".gitignore", "*.log\n")
	result, refused := f.importHost(&baseline, ImportOptions{})
	if len(refused) != 0 || !slices.Equal(result.NewlyIgnored, []string{"out.log"}) {
		t.Fatalf("refused %q, newly ignored %q", refused, result.NewlyIgnored)
	}
	var diff strings.Builder
	if err := DiffKeeping(f.ctx, f.vm, "", baseline, result.NewlyIgnored, &diff, io.Discard); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(diff.String(), "b/out.log") || !strings.Contains(diff.String(), "b/kept.txt") {
		t.Fatalf("VM patch after importing ignore rules:\n%s", diff.String())
	}
}

// グローバルな無視規則で無視していた VM のファイルは、スナップショットと同じく
// 送らないので、取り込んだ .gitignore が重ねて無視しても新たに無視したとしない。
func TestImportHostChangesHonorsGlobalIgnoreRules(t *testing.T) {
	excludes := filepath.Join(t.TempDir(), "excludes")
	if err := os.WriteFile(excludes, []byte("*.tmp\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(config, []byte("[core]\n\texcludesFile = "+excludes+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", config)
	f := newMirrorFixture(t)
	writeMirrorFile(t, f.repo, "base", "base\n")
	f.start()
	baseline := f.vmGit("rev-parse", "HEAD")
	writeMirrorFile(t, f.vm, "cache.tmp", "private\n")
	writeMirrorFile(t, f.vm, "out.tmp", "VM\n")
	writeMirrorFile(t, f.vm, "out.log", "VM\n")
	writeMirrorFile(t, f.repo, ".gitignore", "*.tmp\n*.log\n")
	result, refused := f.importHost(&baseline, ImportOptions{})
	if len(refused) != 0 || !slices.Equal(result.NewlyIgnored, []string{"out.log"}) {
		t.Fatalf("refused %q, newly ignored %q", refused, result.NewlyIgnored)
	}
}

// 書き込みの途中で期限を過ぎたら、残りのパスは書かずに、書いたパスを戻す。
func TestImportHostChangesStopsWritingAfterDeadline(t *testing.T) {
	f := newMirrorFixture(t)
	writeMirrorFile(t, f.repo, "a", "base\n")
	writeMirrorFile(t, f.repo, "b", "base\n")
	f.start()
	baseline := f.vmGit("rev-parse", "HEAD")
	writeMirrorFile(t, f.repo, "a", "host\n")
	writeMirrorFile(t, f.repo, "b", "host\n")
	imp, err := f.mirror.PrepareImport(f.ctx, f.scratch)
	if err != nil {
		t.Fatal(err)
	}
	defer imp.Close()
	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	var placed []string
	importBeforePlace = func(name, _ string) {
		placed = append(placed, name)
		cancel()
	}
	defer func() { importBeforePlace = nil }()
	_, err = ImportHostChanges(ctx, f.vm, baseline, imp.Archive, ImportOptions{}, io.Discard)
	if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "restored") || !slices.Equal(placed, []string{"a"}) {
		t.Fatalf("import: placed %q, %v", placed, err)
	}
	checkMirrorFile(t, f.vm, "a", "base\n")
	checkMirrorFile(t, f.vm, "b", "base\n")
}

// HEAD やインデックスを更新した後、Git が終わる前に期限を過ぎても、更新を途中で
// 止めない。作業ツリーだけを戻して、Git の記録と食い違わせない。
func TestImportHostChangesFinishesGitUpdateAfterDeadline(t *testing.T) {
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	for name, pattern := range map[string]string{
		"HEAD":  `*" update-ref "*" HEAD "*`,
		"index": `*" update-index -z --index-info "`,
	} {
		t.Run(name, func(t *testing.T) {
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
			// 一時インデックスではなく、VM のインデックスと HEAD を更新する Git だけ、
			// 更新した後に知らせて、終わるのを遅らせる。
			bin := t.TempDir()
			updated := filepath.Join(bin, "updated")
			script := fmt.Sprintf(`#!/bin/sh
%q "$@" || exit
[ -z "$GIT_INDEX_FILE" ] || exit 0
case " $* " in
%s) : >%q; sleep 1 ;;
esac
`, realGit, pattern, updated)
			if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			ctx, cancel := context.WithCancel(f.ctx)
			defer cancel()
			go func() {
				for ctx.Err() == nil {
					if _, err := os.Stat(updated); err == nil {
						cancel()
					}
					time.Sleep(5 * time.Millisecond)
				}
			}()
			result, err := ImportHostChanges(ctx, f.vm, baseline, imp.Archive, ImportOptions{}, io.Discard)
			if ctx.Err() == nil {
				t.Fatal("the Git update did not run")
			}
			if err != nil || !slices.Equal(result.Imported, []string{"a"}) {
				t.Fatalf("import: imported %q, %v; HEAD has %q", result.Imported, err, f.vmGit("show", "HEAD:a"))
			}
			checkMirrorFile(t, f.vm, "a", "host\n")
			if got := f.vmGit("show", "HEAD:a"); got != "host" {
				t.Fatalf("HEAD has %q", got)
			}
			if status := f.vmGit("status", "--porcelain"); status != "" {
				t.Fatalf("VM git status: %q", status)
			}
		})
	}
}

// VM のリポジトリに設定された外部のフィルターは、取り込みの間は動かさない。
func TestImportHostChangesDoesNotRunVMFilters(t *testing.T) {
	f := newMirrorFixture(t)
	writeMirrorFile(t, f.repo, ".gitattributes", "*.txt filter=agent\n")
	writeMirrorFile(t, f.repo, "f.txt", "base\n")
	f.start()
	baseline := f.vmGit("rev-parse", "HEAD")
	marker := filepath.Join(t.TempDir(), "ran")
	f.vmGit("config", "filter.agent.clean", "sh -c 'touch "+marker+"; cat'")
	f.vmGit("config", "filter.agent.required", "true")
	f.vmGit("config", "filter.my.tool.process", "sh -c 'touch "+marker+"; exit 1'")
	// -c で渡すと、最初の = で別のキーに分かれてしまう名前。
	f.vmGit("config", "filter.a=b.clean", "sh -c 'touch "+marker+"; cat'")
	f.vmGit("config", "filter.a=b.required", "true")
	// 名前が空のフィルターも、属性の「filter=」で選べる。
	f.vmGit("config", "filter..clean", "sh -c 'touch "+marker+"; cat'")
	writeMirrorFile(t, f.repo, "empty", "host\n")
	writeMirrorFile(t, f.repo, "f.txt", "host\n")
	writeMirrorFile(t, f.repo, "g.dat", "host\n")
	writeMirrorFile(t, f.repo, "h.eq", "host\n")
	writeMirrorFile(t, f.repo, ".gitattributes", "*.txt filter=agent\n*.dat filter=my.tool\n*.eq filter=a=b\nempty filter=\n")
	if _, refused := f.importHost(&baseline, ImportOptions{}); len(refused) != 0 {
		t.Fatalf("refused %q", refused)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("the VM filter ran during the import: %v", err)
	}
	if got := f.vmGit("cat-file", "-p", "HEAD:f.txt"); got != "host" {
		t.Fatalf("HEAD has %q", got)
	}
	// 終了時のパッチも同じ設定で記録するので、触っていないファイルは入らない。
	f.vmGit("config", "filter.agent.clean", "tr a-z A-Z")
	if err := os.Chtimes(filepath.Join(f.vm, "f.txt"), time.Unix(1, 0), time.Unix(1, 0)); err != nil {
		t.Fatal(err)
	}
	var diff strings.Builder
	if err := DiffKeeping(f.ctx, f.vm, "", baseline, nil, &diff, io.Discard); err != nil {
		t.Fatal(err)
	}
	if diff.String() != "" {
		t.Fatalf("VM patch after import:\n%s", diff.String())
	}
}

// ファイル名が多くても、git hash-object の引数を分けて、入力の順に ID を返す。
func TestHashObjectsSplitsArguments(t *testing.T) {
	f := newMirrorFixture(t)
	writeMirrorFile(t, f.repo, "base", "base\n")
	f.start()
	original := hashArgumentBytes
	hashArgumentBytes = 1
	defer func() { hashArgumentBytes = original }()
	var inputs []hashInput
	var want []string
	for i := range 5 {
		name := filepath.Join(t.TempDir(), "content")
		if err := os.WriteFile(name, []byte(fmt.Sprintf("content %d\n", i)), 0o600); err != nil {
			t.Fatal(err)
		}
		inputs = append(inputs, hashInput{file: name, path: fmt.Sprintf("f%d", i)})
		want = append(want, f.vmGit("hash-object", name))
	}
	got, err := hashObjects(f.ctx, f.vm, inputs, io.Discard)
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("objects %q, want %q: %v", got, want, err)
	}
}

// 引数は、合計が上限を超えないように分ける。
func TestSplitArguments(t *testing.T) {
	groups := splitArguments([]string{"aaa", "bb", "c", "dddddd", "e"}, 7)
	want := [][]string{{"aaa", "bb"}, {"c"}, {"dddddd"}, {"e"}}
	if !slices.EqualFunc(groups, want, slices.Equal[[]string]) {
		t.Fatalf("groups %q, want %q", groups, want)
	}
}

// 書き換えた VM の版を戻せなかったら、ErrImportNotRestored を返し、退けた版の
// 場所を伝える。
func TestImportHostChangesReportsUnrestoredVersions(t *testing.T) {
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
	importBeforePlace = func(name, source string) {
		// 置く前に、別のファイルが同じ名前を使う。置くことも戻すこともできない。
		os.WriteFile(filepath.Join(f.vm, name), []byte("other\n"), 0o600)
	}
	defer func() { importBeforePlace = nil }()
	_, err = ImportHostChanges(f.ctx, f.vm, baseline, imp.Archive, ImportOptions{}, io.Discard)
	if !errors.Is(err, ErrImportNotRestored) {
		t.Fatalf("import: %v", err)
	}
	kept, _ := filepath.Glob(filepath.Join(filepath.Dir(f.vm), "avi-import-*", "backup-*"))
	if len(kept) != 1 || !strings.Contains(err.Error(), filepath.Dir(filepath.Dir(kept[0]))) {
		t.Fatalf("kept %q, error %v", kept, err)
	}
	if data, err := os.ReadFile(kept[0]); err != nil || string(data) != "base\n" {
		t.Fatalf("kept VM version %q, %v", data, err)
	}
}

// 手元でディレクトリをファイルに置き換えても、VM のそのディレクトリに消さない
// 子ディレクトリ（空のものも）があれば、そのパスだけを取り込まない。ほかの
// 変更は取り込む。
func TestImportHostChangesRefusesDirectoryWithLeftoverSubdirectory(t *testing.T) {
	f := newMirrorFixture(t)
	writeMirrorFile(t, f.repo, "p/a", "base\n")
	writeMirrorFile(t, f.repo, "other", "base\n")
	f.start()
	baseline := f.vmGit("rev-parse", "HEAD")
	if err := os.Mkdir(filepath.Join(f.vm, "p", "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(f.repo, "p")); err != nil {
		t.Fatal(err)
	}
	writeMirrorFile(t, f.repo, "p", "file\n")
	writeMirrorFile(t, f.repo, "other", "host\n")
	_, refused := f.importHost(&baseline, ImportOptions{})
	if !slices.Equal(refused, []string{"p"}) {
		t.Fatalf("refused %q", refused)
	}
	checkMirrorFile(t, f.vm, "other", "host\n")
}

// ファイルをディレクトリに置き換える途中で失敗しても、取り込みが作った
// ディレクトリを片付けて、元のファイルを戻す。
func TestImportHostChangesRestoresFileReplacedByDirectory(t *testing.T) {
	f := newMirrorFixture(t)
	writeMirrorFile(t, f.repo, "f", "base\n")
	f.start()
	baseline := f.vmGit("rev-parse", "HEAD")
	if err := os.Remove(filepath.Join(f.repo, "f")); err != nil {
		t.Fatal(err)
	}
	writeMirrorFile(t, f.repo, "f/inner", "host\n")
	imp, err := f.mirror.PrepareImport(f.ctx, f.scratch)
	if err != nil {
		t.Fatal(err)
	}
	defer imp.Close()
	importBeforePlace = func(name, source string) {
		if name == "f/inner" {
			os.Remove(source)
		}
	}
	defer func() { importBeforePlace = nil }()
	if _, err := ImportHostChanges(f.ctx, f.vm, baseline, imp.Archive, ImportOptions{}, io.Discard); err == nil || !strings.Contains(err.Error(), "restored") {
		t.Fatalf("import: %v", err)
	}
	checkMirrorFile(t, f.vm, "f", "base\n")
}

// 手元で加えたファイルの名前に VM の空のディレクトリがあれば、書き込むときに
// 消す。途中で失敗したら作り直す。
func TestImportHostChangesRestoresEmptyDirectory(t *testing.T) {
	f := newMirrorFixture(t)
	writeMirrorFile(t, f.repo, "base", "base\n")
	f.start()
	baseline := f.vmGit("rev-parse", "HEAD")
	if err := os.Mkdir(filepath.Join(f.vm, "p"), 0o750); err != nil {
		t.Fatal(err)
	}
	writeMirrorFile(t, f.repo, "p", "host\n")
	writeMirrorFile(t, f.repo, "q", "host\n")
	imp, err := f.mirror.PrepareImport(f.ctx, f.scratch)
	if err != nil {
		t.Fatal(err)
	}
	defer imp.Close()
	importBeforePlace = func(name, source string) {
		if name == "q" {
			os.Remove(source)
		}
	}
	defer func() { importBeforePlace = nil }()
	if _, err := ImportHostChanges(f.ctx, f.vm, baseline, imp.Archive, ImportOptions{}, io.Discard); err == nil || !strings.Contains(err.Error(), "restored") {
		t.Fatalf("import: %v", err)
	}
	info, err := os.Lstat(filepath.Join(f.vm, "p"))
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0o750 {
		t.Fatalf("VM directory after the failed import: %v, %v", info, err)
	}
	importBeforePlace = nil
	f.importHost(&baseline, ImportOptions{})
	checkMirrorFile(t, f.vm, "p", "host\n")
}

// 差分は上限まで持ち、超えたら捨てる。
func TestLimitedBuffer(t *testing.T) {
	b := &limitedBuffer{limit: 8}
	for _, chunk := range []string{"1234", "5678", "9"} {
		if n, err := b.Write([]byte(chunk)); err != nil || n != len(chunk) {
			t.Fatalf("Write(%q) = %d, %v", chunk, n, err)
		}
	}
	if !b.overflow || b.buf.Len() != 0 {
		t.Fatalf("overflow %v, kept %d bytes", b.overflow, b.buf.Len())
	}
}

// 手元の版を VM へ送るのは、同期するパスで、無視対象なら共有済みのものだけ。
func TestImportsHostVersion(t *testing.T) {
	f := newMirrorFixture(t)
	writeMirrorFile(t, f.repo, "tracked", "base\n")
	writeMirrorFile(t, f.repo, ".gitignore", "*.log\n")
	writeMirrorFile(t, f.repo, "sub/file", "base\n")
	writeMirrorFile(t, f.repo, "kept.log", "base\n")
	f.git("add", "-f", "kept.log")
	f.start()
	writeMirrorFile(t, f.repo, "local.log", "local\n")
	writeMirrorFile(t, f.repo, "new.txt", "new\n")
	check := func(want map[string]bool) {
		t.Helper()
		for name, want := range want {
			got, err := f.mirror.ImportsHostVersion(f.ctx, name)
			if err != nil || got != want {
				t.Errorf("ImportsHostVersion(%q) = %v, %v", name, got, err)
			}
		}
	}
	// 共有していない無視対象のファイルは送らない。手元にも基準にもないパスもない。
	check(map[string]bool{"tracked": true, "new.txt": true, "kept.log": true, "local.log": false, "absent.txt": false, "secrets/token": false})
	// 追跡していた無視対象のファイルを git rm したら、削除を送る。
	f.git("rm", "--quiet", "--force", "kept.log")
	delete(f.mirror.published, "kept.log")
	check(map[string]bool{"kept.log": true})
	// 手元の入れ子のリポジトリの中は送らない。
	f.git("init", "--quiet", "--template=", "sub")
	check(map[string]bool{"sub/file": false})
}
