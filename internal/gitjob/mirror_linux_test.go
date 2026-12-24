package gitjob

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

type mirrorFixture struct {
	t                           *testing.T
	ctx                         context.Context
	repo, vm, scratch, baseline string
	mirror                      *Mirror
	sequence                    int
}

func newMirrorFixture(t *testing.T) *mirrorFixture {
	t.Helper()
	f := &mirrorFixture{t: t, ctx: context.Background(), repo: t.TempDir(), scratch: t.TempDir()}
	f.vm = filepath.Join(f.scratch, "guest")
	f.baseline = filepath.Join(f.scratch, "initial.tar")
	f.git("init", "--quiet", "--template=")
	return f
}

func (f *mirrorFixture) git(args ...string) string {
	f.t.Helper()
	out, err := gitOutput(f.ctx, f.repo, io.Discard, args...)
	if err != nil {
		f.t.Fatalf("git %v: %v", args, err)
	}
	return out
}

func (f *mirrorFixture) start() {
	f.t.Helper()
	if err := Snapshot(f.ctx, f.repo, f.baseline, io.Discard); err != nil {
		f.t.Fatal(err)
	}
	if _, err := RestoreSnapshot(f.ctx, f.baseline, f.vm, io.Discard); err != nil {
		f.t.Fatal(err)
	}
	var err error
	f.mirror, err = NewMirror(f.ctx, f.repo, f.baseline, io.Discard)
	if err != nil {
		f.t.Fatal(err)
	}
	// テストごとのディレクトリより上にある .envrc は見ない。
	f.mirror.DirenvSearchStop = filepath.Dir(filepath.Dir(f.git("rev-parse", "--show-toplevel")))
}

func (f *mirrorFixture) snapshot() string {
	f.t.Helper()
	f.sequence++
	archive := filepath.Join(f.scratch, fmt.Sprintf("guest-%d.tar", f.sequence))
	if err := Snapshot(f.ctx, f.vm, archive, io.Discard); err != nil {
		f.t.Fatal(err)
	}
	return archive
}

func (f *mirrorFixture) apply(want ...string) string {
	f.t.Helper()
	archive := f.snapshot()
	conflicts, _, err := f.mirror.Apply(f.ctx, archive)
	if err != nil || !slices.Equal(conflicts, want) {
		f.t.Fatalf("Apply: conflicts %q, wanted %q, err %v", conflicts, want, err)
	}
	return archive
}

func writeMirrorFile(t *testing.T, root, name, content string) {
	t.Helper()
	target := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}

func checkMirrorFile(t *testing.T, root, name, want string) {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(root, name))
	if err != nil || string(got) != want {
		t.Fatalf("%s = %q, %v; want %q", name, got, err, want)
	}
}

func TestMirrorPublishesWorktreeAndPreservesIndex(t *testing.T) {
	f := newMirrorFixture(t)
	writeMirrorFile(t, f.repo, "dir/f", "staged")
	if err := os.Chmod(filepath.Join(f.repo, "dir/f"), 0644); err != nil {
		t.Fatal(err)
	}
	writeMirrorFile(t, f.repo, "remove", "old")
	f.git("add", "--", "dir/f", "remove")
	writeMirrorFile(t, f.repo, "dir/f", "changed before session")
	f.start()
	writeMirrorFile(t, f.vm, "dir/f", "binary\x00content")
	if err := os.Chmod(filepath.Join(f.vm, "dir/f"), 0700); err != nil {
		t.Fatal(err)
	}
	writeMirrorFile(t, f.vm, "new/nested", "new")
	if err := os.Symlink("../dir/f", filepath.Join(f.vm, "new/link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(f.vm, "remove")); err != nil {
		t.Fatal(err)
	}
	f.apply()
	checkMirrorFile(t, f.repo, "dir/f", "binary\x00content")
	checkMirrorFile(t, f.repo, "new/nested", "new")
	if target, err := os.Readlink(filepath.Join(f.repo, "new/link")); err != nil || target != "../dir/f" {
		t.Fatalf("symlink: %s, %v", target, err)
	}
	if mode, err := os.Stat(filepath.Join(f.repo, "dir/f")); err != nil || mode.Mode().Perm() != 0744 {
		t.Fatalf("host mode: %v, %v", mode, err)
	}
	if _, err := os.Stat(filepath.Join(f.repo, "remove")); !os.IsNotExist(err) {
		t.Fatalf("file removal: %v", err)
	}
	if got := f.git("show", ":dir/f"); got != "staged" {
		t.Fatalf("index overwritten: %q", got)
	}
	if got := f.git("ls-files"); got != "dir/f\nremove" {
		t.Fatalf("index paths: %q", got)
	}
	writeMirrorFile(t, f.repo, "dir/f", "editor change after sync")
	f.git("add", "--", "dir/f")
	writeMirrorFile(t, f.vm, "new/nested", "newer")
	f.apply()
	checkMirrorFile(t, f.repo, "dir/f", "editor change after sync")
	if got := f.git("show", ":dir/f"); got != "editor change after sync" {
		t.Fatalf("concurrent git add lost: %q", got)
	}
}

func TestMirrorConflictDecisionAppliesOnlyToReviewedVersions(t *testing.T) {
	f := newMirrorFixture(t)
	writeMirrorFile(t, f.repo, "a", "base")
	writeMirrorFile(t, f.repo, "b", "base")
	f.start()
	if err := os.Remove(filepath.Join(f.repo, "a")); err != nil {
		t.Fatal(err)
	}
	writeMirrorFile(t, f.repo, "b", "mine")
	writeMirrorFile(t, f.vm, "a", "guest")
	writeMirrorFile(t, f.vm, "b", "guest")
	writeMirrorFile(t, f.vm, "c", "safe")
	f.apply("a", "b")
	archive := f.apply("a", "b")
	if _, err := os.Stat(filepath.Join(f.repo, "a")); !os.IsNotExist(err) {
		t.Fatalf("host deletion overwritten: %v", err)
	}
	checkMirrorFile(t, f.repo, "c", "safe")
	writeMirrorFile(t, f.repo, "b", "new edit since conflict")
	if _, _, err := f.mirror.Resolve(f.ctx, archive, "b", false); err == nil {
		t.Fatal("stale host decision accepted")
	}
	checkMirrorFile(t, f.repo, "b", "new edit since conflict")
	writeMirrorFile(t, f.vm, "b", "guest also edited since review")
	archive = f.snapshot()
	if _, _, err := f.mirror.Resolve(f.ctx, archive, "b", false); err == nil {
		t.Fatal("stale guest decision accepted")
	}
	if pending, _, err := f.mirror.Resolve(f.ctx, archive, "a", true); err != nil || !slices.Equal(pending, []string{"b"}) {
		t.Fatalf("keep host: %v %v", pending, err)
	}
	if pending, _, err := f.mirror.Resolve(f.ctx, archive, "b", false); err != nil || len(pending) != 0 {
		t.Fatalf("accept VM: %v %v", pending, err)
	}
	f.apply()
	checkMirrorFile(t, f.repo, "b", "guest also edited since review")
	if _, err := os.Stat(filepath.Join(f.repo, "a")); !os.IsNotExist(err) {
		t.Fatalf("host deletion resurrected: %v", err)
	}
	if _, _, err := f.mirror.Resolve(f.ctx, archive, "c", false); err == nil {
		t.Fatal("accepted decision on nonconflicting path")
	}
}

func TestMirrorLeavesRedirectedIgnoredAndNestedPathsAlone(t *testing.T) {
	f := newMirrorFixture(t)
	f.start()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(f.repo, "redirect")); err != nil {
		t.Fatal(err)
	}
	writeMirrorFile(t, f.repo, ".gitignore", "ignored\n")
	writeMirrorFile(t, f.repo, "nested/.git", "gitdir: somewhere")
	for _, name := range []string{"ignored", "nested/file", "redirect/file", "safe"} {
		writeMirrorFile(t, f.vm, name, "guest")
	}
	f.apply("ignored", "nested/file", "redirect/file")
	checkMirrorFile(t, f.repo, "safe", "guest")
	if _, err := os.Stat(filepath.Join(outside, "file")); !os.IsNotExist(err) {
		t.Fatalf("wrote through symlink: %v", err)
	}
}

// 古い inode のハッシュを取っている間に、エディターが新しい内容をリネームで
// 置いて保存する。競合の確認は、そのディレクトリの項目の変化に気づかなければ
// ならない。
func TestHostVersionDetectsAtomicEditorSave(t *testing.T) {
	root := t.TempDir()
	writeMirrorFile(t, root, "source", "before")
	writeMirrorFile(t, root, "replacement", "after")
	path := filepath.Join(root, "source")
	ctx := &onFirstRead{Context: context.Background(), run: func() {
		if err := os.Rename(filepath.Join(root, "replacement"), path); err != nil {
			t.Fatal(err)
		}
	}}
	if _, _, err := hostVersion(ctx, path); !errors.Is(err, errHostChanged) {
		t.Fatalf("expected concurrent edit, got %v", err)
	}
	checkMirrorFile(t, root, "source", "after")
}

type onFirstRead struct {
	context.Context
	run func()
}

func (c *onFirstRead) Err() error {
	if c.run != nil {
		action := c.run
		c.run = nil
		action()
	}
	return c.Context.Err()
}

func TestMirrorFileDirectoryReplacements(t *testing.T) {
	f := newMirrorFixture(t)
	writeMirrorFile(t, f.repo, "a", "one")
	writeMirrorFile(t, f.repo, "b/d/c", "two")
	f.start()
	if err := os.Remove(filepath.Join(f.vm, "a")); err != nil {
		t.Fatal(err)
	}
	writeMirrorFile(t, f.vm, "a/sub/f", "dir")
	if err := os.RemoveAll(filepath.Join(f.vm, "b")); err != nil {
		t.Fatal(err)
	}
	writeMirrorFile(t, f.vm, "b", "file")
	f.apply()
	checkMirrorFile(t, f.repo, "b", "file")
	checkMirrorFile(t, f.repo, "a/sub/f", "dir")
}

func TestMirrorConvergedDirectoryReplacement(t *testing.T) {
	f := newMirrorFixture(t)
	writeMirrorFile(t, f.repo, "b/d/c", "old")
	writeMirrorFile(t, f.repo, "b/d/check.nix", "old")
	f.start()
	for _, dir := range []string{f.repo, f.vm} {
		if err := os.RemoveAll(filepath.Join(dir, "b")); err != nil {
			t.Fatal(err)
		}
		writeMirrorFile(t, dir, "b", "replacement")
	}
	f.apply()
	f.apply()
	checkMirrorFile(t, f.repo, "b", "replacement")
}

func TestMirrorConvergedFileToDirectoryReplacement(t *testing.T) {
	f := newMirrorFixture(t)
	writeMirrorFile(t, f.repo, "a", "old")
	f.start()
	for _, dir := range []string{f.repo, f.vm} {
		if err := os.Remove(filepath.Join(dir, "a")); err != nil {
			t.Fatal(err)
		}
		writeMirrorFile(t, dir, "a/b", "same")
	}
	f.apply()
	f.apply()
	checkMirrorFile(t, f.repo, "a/b", "same")
}

func TestMirrorHoldsPathsUnderNewGitlink(t *testing.T) {
	f := newMirrorFixture(t)
	writeMirrorFile(t, f.repo, "module/previous", "shared")
	f.start()
	// セッションの開始後に、ホストで module を Gitlink としてステージする。
	f.git("update-index", "--add", "--cacheinfo", "160000,"+strings.Repeat("1", 40)+",module")
	writeMirrorFile(t, f.vm, "module/previous", "VM")
	writeMirrorFile(t, f.vm, "z.txt", "later")
	f.apply("module/previous")
	checkMirrorFile(t, f.repo, "module/previous", "shared")
	checkMirrorFile(t, f.repo, "z.txt", "later")
}

// makeVMNestedRepositories は、VM の作業ツリーで module を Gitlink に置き換え、
// clone を入れ子のリポジトリとして作る。VM の同期用スナップショットを返す。
func (f *mirrorFixture) makeVMNestedRepositories() string {
	f.t.Helper()
	vmGit := func(args ...string) string {
		f.t.Helper()
		out, err := gitOutput(f.ctx, f.vm, io.Discard, args...)
		if err != nil {
			f.t.Fatalf("git %v: %v", args, err)
		}
		return out
	}
	baseline := vmGit("rev-parse", "HEAD")
	vmGit("rm", "--quiet", "-r", "--cached", "module")
	vmGit("update-index", "--add", "--cacheinfo", "160000,"+strings.Repeat("1", 40)+",module")
	writeMirrorFile(f.t, f.vm, "module/previous", "VM")
	if err := os.Mkdir(filepath.Join(f.vm, "module", ".git"), 0o755); err != nil {
		f.t.Fatal(err)
	}
	writeMirrorFile(f.t, f.vm, "clone/file", "nested")
	if _, err := gitOutput(f.ctx, filepath.Join(f.vm, "clone"), io.Discard, "init", "--quiet", "--template="); err != nil {
		f.t.Fatal(err)
	}
	f.sequence++
	archive := filepath.Join(f.scratch, fmt.Sprintf("guest-%d.tar", f.sequence))
	manifest, err := SnapshotKeeping(f.ctx, f.vm, archive, baseline, io.Discard, nil)
	if err != nil {
		f.t.Fatal(err)
	}
	// 保留したパスの下にあった前回のパスは、次の回にも引き継ぐ。
	if !slices.Contains(manifest, "module/previous") {
		f.t.Fatalf("manifest dropped a path under the held submodule: %q", manifest)
	}
	held, err := HeldPaths(archive)
	if err != nil || !slices.Equal(held, []string{"clone", "module"}) {
		f.t.Fatalf("held paths = %q, %v", held, err)
	}
	return archive
}

// VM の中のサブモジュールや入れ子のリポジトリは、そのパスだけを保留し、ほかの
// 変更は反映する。保留したパスの下にある手元のファイルは、消さずに残す。
func TestMirrorReflectsAroundVMNestedRepositories(t *testing.T) {
	f := newMirrorFixture(t)
	writeMirrorFile(t, f.repo, "module/previous", "shared")
	writeMirrorFile(t, f.repo, "notes.txt", "base")
	f.start()
	writeMirrorFile(t, f.vm, "notes.txt", "VM")
	archive := f.makeVMNestedRepositories()
	if pending, _, err := f.mirror.Apply(f.ctx, archive); err != nil || len(pending) != 0 {
		t.Fatalf("pending = %q, error = %v", pending, err)
	}
	checkMirrorFile(t, f.repo, "notes.txt", "VM")
	checkMirrorFile(t, f.repo, "module/previous", "shared")
	if _, err := os.Lstat(filepath.Join(f.repo, "clone")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("nested repository reached the host: %v", err)
	}
}

// 保留したパスの下にある競合は、保留したまま示す。VM の版はないので、VM の版を
// 選ぶ解決は受け付けない。手元の版を選べば、VM の版を受け入れたとは記録せずに
// 競合を外し、後続のコマンドを進められる。
func TestMirrorKeepsConflictUnderVMNestedRepository(t *testing.T) {
	f := newMirrorFixture(t)
	writeMirrorFile(t, f.repo, "module/previous", "base")
	f.start()
	writeMirrorFile(t, f.repo, "module/previous", "host")
	writeMirrorFile(t, f.vm, "module/previous", "VM edit")
	f.apply("module/previous")
	archive := f.makeVMNestedRepositories()
	if pending, _, err := f.mirror.Apply(f.ctx, archive); err != nil || !slices.Equal(pending, []string{"module/previous"}) {
		t.Fatalf("pending = %q, error = %v", pending, err)
	}
	var review strings.Builder
	if err := f.mirror.WriteConflictDiff(f.ctx, archive, &review); err != nil || !strings.Contains(review.String(), "submodule or nested repository") {
		t.Fatalf("review = %q, error = %v", review.String(), err)
	}
	if _, _, err := f.mirror.Resolve(f.ctx, archive, "module/previous", false); err == nil || !strings.Contains(err.Error(), "submodule or nested repository") {
		t.Fatalf("resolving to a held VM version: %v", err)
	}
	checkMirrorFile(t, f.repo, "module/previous", "host")
	base := f.mirror.base["module/previous"]
	// VM はこのパスへの取り込みを断るので、VM の版が残ることを伝える。
	if pending, notice, err := f.mirror.Resolve(f.ctx, archive, "module/previous", true); err != nil || len(pending) != 0 || f.mirror.HasConflicts() || !strings.Contains(notice, "VM keeps its version") {
		t.Fatalf("keeping the host version under a held path: pending = %q, notice = %q, error = %v", pending, notice, err)
	}
	if f.mirror.base["module/previous"] != base {
		t.Fatal("recorded the held VM version as accepted")
	}
	checkMirrorFile(t, f.repo, "module/previous", "host")
	if pending, _, err := f.mirror.Apply(f.ctx, archive); err != nil || len(pending) != 0 {
		t.Fatalf("next reflection after keeping the host version: pending = %q, error = %v", pending, err)
	}
}

// 保留の印は、保留したパスの下の項目と一緒には受け付けない。ホストのスナップ
// ショットとして読むときは、印そのものを受け付けない。
func TestReadMirrorSnapshotValidatesHeldPaths(t *testing.T) {
	write := func(t *testing.T, headers ...*tar.Header) *os.File {
		t.Helper()
		f, err := os.Create(filepath.Join(t.TempDir(), "snapshot.tar"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { f.Close() })
		w := tar.NewWriter(f)
		for _, h := range headers {
			if err := w.WriteHeader(h); err != nil {
				t.Fatal(err)
			}
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		return f
	}
	ctx := context.Background()
	f := write(t, heldHeader("module"), &tar.Header{Name: "module/file", Typeflag: tar.TypeReg, Mode: 0o600})
	if _, _, err := readMirrorSnapshot(ctx, f, nil); err == nil {
		t.Fatal("accepted a file under a held path")
	}
	f = write(t, heldHeader("module"))
	if _, held, err := readMirrorSnapshot(ctx, f, nil); err != nil || !slices.Equal(held, []string{"module"}) {
		t.Fatalf("held = %q, error = %v", held, err)
	}
	if _, err := readMirrorArchive(ctx, f, nil); err == nil {
		t.Fatal("accepted a held path in a host snapshot")
	}
}

func TestMirrorKeepsPublishedHostVersionInVerification(t *testing.T) {
	f := newMirrorFixture(t)
	writeMirrorFile(t, f.repo, "cache.txt", "shared")
	f.start()
	// 公開済みの未追跡ファイルが、後からホストで無視対象になる。
	writeMirrorFile(t, f.repo, ".gitignore", "cache.txt\n")
	writeMirrorFile(t, f.repo, "cache.txt", "host")
	writeMirrorFile(t, f.vm, "cache.txt", "VM")
	archive := f.apply("cache.txt")
	if _, _, err := f.mirror.Resolve(f.ctx, archive, "cache.txt", true); err != nil {
		t.Fatal(err)
	}
	verified := filepath.Join(f.scratch, "verify.tar")
	if _, err := f.mirror.SnapshotWorktree(f.ctx, verified); err != nil {
		t.Fatal(err)
	}
	r, err := os.Open(verified)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	entries, err := readMirrorArchive(f.ctx, r, nil)
	if err != nil {
		t.Fatal(err)
	}
	if entries["cache.txt"].version.digest != sha256.Sum256([]byte("host")) {
		t.Fatalf("verification omits the kept host version: %v", entries)
	}
}

func requireExchange(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	writeMirrorFile(t, dir, "a", "a")
	writeMirrorFile(t, dir, "b", "b")
	if err := exchangePaths(filepath.Join(dir, "a"), filepath.Join(dir, "b")); err != nil {
		t.Skipf("file exchange unavailable: %v", err)
	}
}

func TestRollbackRestoresNewerEditorSave(t *testing.T) {
	requireExchange(t)
	dir := t.TempDir()
	// 最初の交換で取り出したホストの版 "save one" と、その後の確認を過ぎてから
	// 表示パスに保存された "save two"。VM 版は表示パスから外れている。
	writeMirrorFile(t, dir, "held/version", "save one")
	writeMirrorFile(t, dir, "work", "save two")
	writeMirrorFile(t, dir, "staged", "VM")
	saved, dest := filepath.Join(dir, "held", "version"), filepath.Join(dir, "work")
	staged, err := os.Lstat(filepath.Join(dir, "staged"))
	if err != nil {
		t.Fatal(err)
	}
	first, err := os.Lstat(saved)
	if err != nil {
		t.Fatal(err)
	}
	err = rollbackExchange(context.Background(), saved, dest, func(string) string { return saved }, staged, first, sha256.Sum256([]byte("VM")), errHostChanged)
	if !errors.Is(err, errHostChanged) || !strings.Contains(err.Error(), "retained at") {
		t.Fatalf("rollback: %v", err)
	}
	checkMirrorFile(t, dir, "work", "save two")
	checkMirrorFile(t, dir, "held/version", "save one")
}

func TestMirrorDeletionUnderSymlinkStillConflicts(t *testing.T) {
	f := newMirrorFixture(t)
	writeMirrorFile(t, f.repo, "b/d/c", "old")
	f.start()
	for _, dir := range []string{f.repo, f.vm} {
		if err := os.RemoveAll(filepath.Join(dir, "b")); err != nil {
			t.Fatal(err)
		}
	}
	outside := t.TempDir()
	writeMirrorFile(t, outside, "d/c", "keep")
	if err := os.Symlink(outside, filepath.Join(f.repo, "b")); err != nil {
		t.Fatal(err)
	}
	f.apply("b/d/c")
	checkMirrorFile(t, outside, "d/c", "keep")
}

func TestMirrorExcludesActualGitDirectories(t *testing.T) {
	f := newMirrorFixture(t)
	common := filepath.Join(f.repo, "shared")
	if err := os.Rename(filepath.Join(f.repo, ".git"), common); err != nil {
		t.Fatal(err)
	}
	head, err := os.ReadFile(filepath.Join(common, "HEAD"))
	if err != nil {
		t.Fatal(err)
	}
	worktreeGit := filepath.Join(f.repo, "worktree-data")
	writeMirrorFile(t, f.repo, ".git", "gitdir: "+worktreeGit+"\n")
	writeMirrorFile(t, worktreeGit, "HEAD", string(head))
	writeMirrorFile(t, worktreeGit, "commondir", "../shared\n")
	for _, dir := range []string{worktreeGit, common} {
		writeMirrorFile(t, dir, "avi-test-marker", "host only")
	}
	f.start()
	for _, dir := range []string{"worktree-data", "shared"} {
		if _, err := os.Lstat(filepath.Join(f.vm, dir)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s included in VM checkout: %v", dir, err)
		}
		writeMirrorFile(t, f.vm, dir+"/avi-test-marker", "VM")
		writeMirrorFile(t, f.vm, dir+"/avi-test-add", "VM")
	}
	writeMirrorFile(t, f.vm, "shared-project/regular", "wanted")
	f.apply()
	for _, dir := range []string{worktreeGit, common} {
		checkMirrorFile(t, dir, "avi-test-marker", "host only")
		if _, err := os.Lstat(filepath.Join(dir, "avi-test-add")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("changed Git directory %q: %v", dir, err)
		}
	}
	checkMirrorFile(t, f.repo, "shared-project/regular", "wanted")
}

func checkedPublishFile(t *testing.T, dest string) *checkedHostFile {
	t.Helper()
	ctx := context.Background()
	expected, mode, err := hostVersion(ctx, dest)
	if err != nil {
		t.Fatal(err)
	}
	checked, err := pinHostVersion(ctx, dest, expected, mode)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { checked.file.Close() })
	return checked
}

func TestPublishPreservesSaveAfterFinalCheck(t *testing.T) {
	for _, action := range []string{"replace", "delete"} {
		t.Run(action, func(t *testing.T) {
			dir := t.TempDir()
			dest := filepath.Join(dir, "work")
			writeMirrorFile(t, dir, "work", "before")
			checked := checkedPublishFile(t, dest)
			var staged string
			if action == "replace" {
				staged = filepath.Join(dir, "staged")
				writeMirrorFile(t, dir, "staged", "VM")
			}
			writeMirrorFile(t, dir, "editor", "after check")
			if err := os.Rename(filepath.Join(dir, "editor"), dest); err != nil {
				t.Fatal(err)
			}
			if err := publishExisting(context.Background(), dest, dir, checked, staged, sha256.Sum256([]byte("VM")), nil, io.Discard); !errors.Is(err, errHostChanged) {
				t.Fatalf("expected conflict, got %v", err)
			}
			checkMirrorFile(t, dir, "work", "after check")
		})
	}
}

func TestPublishRetainsBothConcurrentSaves(t *testing.T) {
	for _, action := range []string{"replace", "delete"} {
		t.Run(action, func(t *testing.T) {
			f := newMirrorFixture(t)
			dir := f.repo
			dest := filepath.Join(dir, "work")
			writeMirrorFile(t, dir, "work", "before")
			checked := checkedPublishFile(t, dest)
			writeMirrorFile(t, dir, "new", "save one")
			if err := os.Rename(filepath.Join(dir, "new"), dest); err != nil {
				t.Fatal(err)
			}
			ctx := &onFirstRead{Context: context.Background(), run: func() {
				writeMirrorFile(t, dir, "work", "save two")
			}}
			var staged string
			if action == "replace" {
				staged = filepath.Join(f.scratch, "staged")
				writeMirrorFile(t, f.scratch, "staged", "VM")
			}
			err := publishExisting(ctx, dest, dir, checked, staged, sha256.Sum256([]byte("VM")), nil, io.Discard)
			held, globErr := filepath.Glob(filepath.Join(dir, ".avi-held-*", "version"))
			// 退避先を伝えつつ、競合として保留できるように errHostChanged を包む。
			if !errors.Is(err, errHostChanged) || globErr != nil || len(held) != 1 || !strings.Contains(err.Error(), held[0]) {
				t.Fatalf("expected retained save and its recovery path: %v, files %v, glob error %v", err, held, globErr)
			}
			checkMirrorFile(t, filepath.Dir(held[0]), "version", "save one")
			checkMirrorFile(t, dir, "work", "save two")
			f.start()
			rescue := filepath.Base(filepath.Dir(held[0]))
			if _, err := os.Lstat(filepath.Join(f.vm, rescue)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("recovery reached VM: %v", err)
			}
			writeMirrorFile(t, f.vm, rescue+"/version", "VM")
			f.apply()
			checkMirrorFile(t, filepath.Dir(held[0]), "version", "save one")
		})
	}
}

// VM の版を公開した後の後始末に失敗しても、公開の失敗にはしない。退避先を
// 知らせる通知として返し、呼び出し側が公開した版を記録できるようにする。
func TestPublishReportsCleanupFailureAsNotice(t *testing.T) {
	for _, tc := range []struct {
		name string
		// 公開を確かめた後、退避先の後始末の前に呼ぶ。
		prepare func(t *testing.T, checked *checkedHostFile, saved string) io.Writer
		want    string
	}{
		{"log without leases", func(t *testing.T, checked *checkedHostFile, saved string) io.Writer {
			checked.keepBackup = true
			return &failingAfterWrites{}
		}, "recording this in the session log failed"},
		{"recovery link removal", func(t *testing.T, checked *checkedHostFile, saved string) io.Writer {
			if checked.keepBackup {
				t.Skip("file leases unavailable")
			}
			// 退避先を空でないディレクトリにして、削除を失敗させる。
			if err := os.Remove(saved); err != nil {
				t.Fatal(err)
			}
			writeMirrorFile(t, saved, "keep", "x")
			return io.Discard
		}, "remains at"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			dest := filepath.Join(dir, "work")
			writeMirrorFile(t, dir, "work", "before")
			checked := checkedPublishFile(t, dest)
			writeMirrorFile(t, dir, "staged", "VM")
			log := &switchingWriter{}
			confirm := func() error {
				held, err := filepath.Glob(filepath.Join(dir, ".avi-held-*", "version"))
				if err != nil || len(held) != 1 {
					t.Fatalf("recovery slot: %v, %v", held, err)
				}
				log.w = tc.prepare(t, checked, held[0])
				return nil
			}
			err := publishExisting(context.Background(), dest, dir, checked, filepath.Join(dir, "staged"), sha256.Sum256([]byte("VM")), confirm, log)
			var notice *publishedNotice
			if !errors.As(err, &notice) || !strings.Contains(notice.Error(), tc.want) || !strings.Contains(notice.Error(), ".avi-held-") {
				t.Fatalf("expected a notice with the recovery path: %v", err)
			}
			checkMirrorFile(t, dir, "work", "VM")
		})
	}
}

// 新しいファイルを公開した直後に利用者が消したら、VM の版を反映済みとせず、
// 削除を残したまま競合として保留する。
func TestMirrorHoldsNewFileRemovedAfterPublication(t *testing.T) {
	f := newMirrorFixture(t)
	writeMirrorFile(t, f.repo, "a", "a")
	f.start()
	writeMirrorFile(t, f.vm, "new", "VM")
	archive := f.snapshot()
	removed := false
	t.Cleanup(func() { linkNewFile = os.Link })
	linkNewFile = func(staged, dest string) error {
		err := os.Link(staged, dest)
		if err == nil && !removed {
			removed = true
			err = os.Remove(dest)
		}
		return err
	}
	pending, _, err := f.mirror.Apply(f.ctx, archive)
	if !removed || err != nil || !slices.Equal(pending, []string{"new"}) {
		t.Fatalf("removed = %v, pending = %v, error = %v", removed, pending, err)
	}
	if _, ok := f.mirror.base["new"]; ok {
		t.Fatal("recorded the VM version of a file the user removed")
	}
	if _, err := os.Lstat(filepath.Join(f.repo, "new")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the user's removal was lost: %v", err)
	}
}

// errAfter は、n 回目以降の Err で取り消しを返す。
type errAfter struct {
	context.Context
	calls, n int
}

func (c *errAfter) Err() error {
	c.calls++
	if c.calls >= c.n {
		return context.Canceled
	}
	return c.Context.Err()
}

// 単独の CR の次を読めなかったら、表示しないファイルとして扱わず、エラーを返す。
// 末尾の単独の CR は、これまでどおり表示しない。
func TestReviewTextReportsReadFailureAfterCR(t *testing.T) {
	name := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(name, []byte("x\r"), 0o600); err != nil {
		t.Fatal(err)
	}
	if text, err := reviewText(context.Background(), name); text || err != nil {
		t.Fatalf("trailing CR: text = %v, error = %v", text, err)
	}
	// 最初の読み込みで全体を読み、CR の次を確かめる読み込みで失敗させる。
	if text, err := reviewText(&errAfter{Context: context.Background(), n: 2}, name); !errors.Is(err, context.Canceled) {
		t.Fatalf("read failure after CR: text = %v, error = %v", text, err)
	}
}

// switchingWriter は、テストの途中で書き込み先を差し替える。
type switchingWriter struct{ w io.Writer }

func (s *switchingWriter) Write(data []byte) (int, error) {
	if s.w == nil {
		return len(data), nil
	}
	return s.w.Write(data)
}

func TestPublishKeepsConcurrentRemoval(t *testing.T) {
	// 交換できない環境では、公開先を先に取り出すので、この競合を再現できない。
	// 削除の失敗でスキップすると、交換できるのに公開先が消える回帰を見逃す。
	requireExchange(t)
	dir := t.TempDir()
	dest := filepath.Join(dir, "work")
	writeMirrorFile(t, dir, "work", "before")
	checked := checkedPublishFile(t, dest)
	writeMirrorFile(t, dir, "staged", "VM")
	ctx := &onFirstRead{Context: context.Background(), run: func() {
		if err := os.Remove(dest); err != nil {
			t.Fatal(err)
		}
	}}
	// 公開名が消えたので、VM の版を反映済みとはせず保留させる。取り出したホストの
	// 版は退避先に残し、その場所を知らせる。
	err := publishExisting(ctx, dest, dir, checked, filepath.Join(dir, "staged"), sha256.Sum256([]byte("VM")), nil, io.Discard)
	held, globErr := filepath.Glob(filepath.Join(dir, ".avi-held-*", "version"))
	if !errors.Is(err, errHostChanged) || globErr != nil || len(held) != 1 || !strings.Contains(err.Error(), held[0]) {
		t.Fatalf("expected a held removal with the recovery path: %v, %v, %v", err, held, globErr)
	}
	checkMirrorFile(t, filepath.Dir(held[0]), "version", "before")
	if _, err := os.Lstat(dest); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("concurrent deletion was lost: %v", err)
	}
}

func TestMirrorRetainsWritesThroughOpenDescriptor(t *testing.T) {
	f := newMirrorFixture(t)
	writeMirrorFile(t, f.repo, "open", "base")
	f.start()
	fd, err := os.OpenFile(filepath.Join(f.repo, "open"), os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer fd.Close()
	writeMirrorFile(t, f.vm, "open", "VM")
	pending, _, err := f.mirror.Apply(f.ctx, f.snapshot())
	if err != nil {
		t.Fatal(err)
	}
	if _, err = fd.WriteString(" edited later"); err != nil {
		t.Fatal(err)
	}
	if slices.Equal(pending, []string{"open"}) {
		checkMirrorFile(t, f.repo, "open", "base edited later")
	} else {
		// リースのないファイルシステムでは、VM のファイルを公開し、書き込む側の
		// ために、古い inode をホストだけの退避先のディレクトリに残す。
		held, err := filepath.Glob(filepath.Join(f.repo, ".avi-held-*", "version"))
		if len(pending) != 0 || err != nil || len(held) != 1 {
			t.Fatalf("open writer not preserved: pending=%v held=%v err=%v", pending, held, err)
		}
		checkMirrorFile(t, filepath.Dir(held[0]), "version", "base edited later")
	}
}

func TestMirrorRejectsTruncatedSnapshotBeforeDeletingHostFiles(t *testing.T) {
	f := newMirrorFixture(t)
	writeMirrorFile(t, f.repo, "existing", "keep")
	f.start()
	if err := os.Remove(filepath.Join(f.vm, "existing")); err != nil {
		t.Fatal(err)
	}
	writeMirrorFile(t, f.vm, "zeros", string(make([]byte, 2048)))
	archive := f.snapshot()
	info, err := os.Stat(archive)
	if err != nil {
		t.Fatal(err)
	}
	// 切り詰めた後は、0 で埋まった最後の項目が終端のように見える。
	if err := os.Truncate(archive, info.Size()-1024); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.mirror.Apply(f.ctx, archive); err == nil {
		t.Fatal("accepted truncated snapshot")
	}
	checkMirrorFile(t, f.repo, "existing", "keep")
	if _, err := os.Stat(filepath.Join(f.repo, "zeros")); !os.IsNotExist(err) {
		t.Fatalf("partial addition: %v", err)
	}
}

func TestMirrorHoldsHostExecutedFilesForReview(t *testing.T) {
	f := newMirrorFixture(t)
	writeMirrorFile(t, f.repo, "nix/flake.nix", "{ }")
	writeMirrorFile(t, f.repo, "main.go", "package main")
	f.start()
	writeMirrorFile(t, f.vm, "nix/flake.nix", "{ shellHook = \"run on host\"; }")
	writeMirrorFile(t, f.vm, ".claude/settings.json", "{}")
	writeMirrorFile(t, f.vm, "main.go", "package main // edited")
	archive := f.apply(".claude/settings.json", "nix/flake.nix")
	checkMirrorFile(t, f.repo, "main.go", "package main // edited")
	checkMirrorFile(t, f.repo, "nix/flake.nix", "{ }")
	if _, err := os.Lstat(filepath.Join(f.repo, ".claude")); !os.IsNotExist(err) {
		t.Fatalf("unreviewed agent settings reached the host: %v", err)
	}
	want := `"nix/flake.nix" (worktree: unchanged, VM: edited; host tools may run this file, so the user must review the VM version)`
	if got := f.mirror.DescribeConflict("nix/flake.nix"); got != want {
		t.Fatalf("description %q, want %q", got, want)
	}
	if pending, _, err := f.mirror.Resolve(f.ctx, archive, "nix/flake.nix", false); err != nil || !slices.Equal(pending, []string{".claude/settings.json"}) {
		t.Fatalf("accept VM: %v %v", pending, err)
	}
	checkMirrorFile(t, f.repo, "nix/flake.nix", "{ shellHook = \"run on host\"; }")
	if _, _, err := f.mirror.Resolve(f.ctx, archive, ".claude/settings.json", true); err != nil {
		t.Fatal(err)
	}
	f.apply()
	if _, err := os.Lstat(filepath.Join(f.repo, ".claude")); !os.IsNotExist(err) {
		t.Fatalf("kept host version was replaced: %v", err)
	}
	writeMirrorFile(t, f.vm, ".claude/settings.json", "{\"hooks\": {}}")
	f.apply(".claude/settings.json")
}

func TestRequiresHostReview(t *testing.T) {
	for name, want := range map[string]bool{
		".envrc": true, "sub/.envrc.local": true, "flake.nix": true, "nix/vm-guest.nix": true, "flake.lock": true,
		".claude/settings.json": true, ".vscode/tasks.json": true, ".husky/pre-commit": true, ".mcp.json": true,
		".vscode": true, "sub/.claude": true, ".githooks": true,
		"main.go": false, "Makefile": false, "docs/claude.md": false, "nixos.txt": false,
	} {
		if got := RequiresHostReview(name); got != want {
			t.Errorf("RequiresHostReview(%q) = %t, want %t", name, got, want)
		}
	}
}

func TestConflictDiffUsesReviewedVersions(t *testing.T) {
	f := newMirrorFixture(t)
	writeMirrorFile(t, f.repo, "edit.nix", "baseline\n")
	writeMirrorFile(t, f.repo, "delete.nix", "old\n")
	f.start()
	writeMirrorFile(t, f.repo, "edit.nix", "editor save\n")
	writeMirrorFile(t, f.vm, "edit.nix", "VM revision\n")
	writeMirrorFile(t, f.vm, "add.nix", "new\n")
	if err := os.Remove(filepath.Join(f.vm, "delete.nix")); err != nil {
		t.Fatal(err)
	}
	after := f.apply("add.nix", "delete.nix", "edit.nix")
	var diff strings.Builder
	if err := f.mirror.WriteConflictDiff(f.ctx, after, &diff); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"add.nix"`, "+new\n", `"delete.nix"`, "-old\n", `"edit.nix"`, "-editor save\n", "+VM revision\n"} {
		if !strings.Contains(diff.String(), want) {
			t.Fatalf("missing %q from review:\n%s", want, diff.String())
		}
	}
	checkMirrorFile(t, f.repo, "edit.nix", "editor save\n")
	checkMirrorFile(t, f.repo, "delete.nix", "old\n")
	if _, err := os.Stat(filepath.Join(f.repo, "add.nix")); !os.IsNotExist(err) {
		t.Fatalf("addition reached the host: %v", err)
	}
	writeMirrorFile(t, f.vm, "edit.nix", "later VM revision\n")
	if err := f.mirror.WriteConflictDiff(f.ctx, f.snapshot(), io.Discard); err == nil {
		t.Fatal("produced review for unobserved VM content")
	}
	writeMirrorFile(t, f.repo, "edit.nix", "later host save\n")
	if err := f.mirror.WriteConflictDiff(f.ctx, after, io.Discard); err == nil {
		t.Fatal("produced review for unobserved host content")
	}
}

// git diff --no-index は、出力を書き終えてから差分ありの 1 で終わる。その後に
// 出力先への書き込みが失敗しても、不完全な差分を成功として返してはいけない。
func TestConflictDiffReportsWriteFailure(t *testing.T) {
	f := newMirrorFixture(t)
	writeMirrorFile(t, f.repo, "edit.nix", "baseline\n")
	f.start()
	writeMirrorFile(t, f.repo, "edit.nix", "editor save\n")
	writeMirrorFile(t, f.vm, "edit.nix", "VM revision\n")
	after := f.apply("edit.nix")
	// 見出しは書けるが、差分の本文で容量が尽きる。
	w := &failingAfterWrites{allowed: 1}
	if err := f.mirror.WriteConflictDiff(f.ctx, after, w); !errors.Is(err, errDiskFull) {
		t.Fatalf("write failure while saving the diff: %v", err)
	}
}

var errDiskFull = errors.New("test disk full")

type failingAfterWrites struct{ allowed int }

func (w *failingAfterWrites) Write(data []byte) (int, error) {
	if w.allowed == 0 {
		return 0, errDiskFull
	}
	w.allowed--
	return len(data), nil
}

func TestConflictDiffOmitsBinaryAndUnavailableContents(t *testing.T) {
	f := newMirrorFixture(t)
	f.start()
	writeMirrorFile(t, f.repo, ".gitignore", "cache\n")
	writeMirrorFile(t, f.repo, "cache", "private host cache")
	writeMirrorFile(t, f.vm, "cache", "guest copy")
	writeMirrorFile(t, f.vm, "data.nix", "binary content\x00")
	after := f.apply("cache", "data.nix")
	var review strings.Builder
	if err := f.mirror.WriteConflictDiff(f.ctx, after, &review); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"unavailable", "Binary", "SHA-256"} {
		if !strings.Contains(review.String(), want) {
			t.Fatalf("missing %q from review: %s", want, review.String())
		}
	}
	for _, unwanted := range []string{"private host cache", "guest copy", "binary content", "\x00"} {
		if strings.Contains(review.String(), unwanted) {
			t.Fatalf("unexpected file contents %q in review", unwanted)
		}
	}
}

func TestConflictDiffQuotesSymlinkTargets(t *testing.T) {
	f := newMirrorFixture(t)
	const oldTarget = "old\tname"
	const newTarget = "new\n\"name"
	if err := os.Symlink(oldTarget, filepath.Join(f.repo, "link.nix")); err != nil {
		t.Fatal(err)
	}
	writeMirrorFile(t, f.repo, ".envrc", "script.sh")
	f.start()
	for name, target := range map[string]string{"link.nix": newTarget, ".envrc": "script.sh"} {
		path := filepath.Join(f.vm, name)
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, path); err != nil {
			t.Fatal(err)
		}
	}
	archive := f.apply(".envrc", "link.nix")
	var diff strings.Builder
	if err := f.mirror.WriteConflictDiff(f.ctx, archive, &diff); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{oldTarget, newTarget, "script.sh"} {
		if !strings.Contains(diff.String(), "symbolic link to "+strconv.Quote(target)) {
			t.Fatalf("missing link target %q in %s", target, &diff)
		}
	}
	if strings.Contains(diff.String(), oldTarget) || strings.Contains(diff.String(), newTarget) {
		t.Fatalf("unescaped link target in %s", &diff)
	}
}

// 交換を使えないときの巻き戻しは、公開先を直接消さない。取り出した版が
// エディターの保存なら戻し、書き込み中かもしれない VM 版は残す。
func TestRollbackLinkKeepsEditorVersions(t *testing.T) {
	setup := func(t *testing.T) (dir, dest string, held func(string) string, rollback func() error) {
		dir = t.TempDir()
		if err := os.Mkdir(filepath.Join(dir, "held"), 0700); err != nil {
			t.Fatal(err)
		}
		writeMirrorFile(t, dir, "held/version", "host")
		writeMirrorFile(t, dir, "work", "VM")
		dest = filepath.Join(dir, "work")
		staged, err := os.Lstat(dest)
		if err != nil {
			t.Fatal(err)
		}
		held = func(file string) string { return filepath.Join(dir, "held", file) }
		rollback = func() error {
			return rollbackLink(context.Background(), held("vm"), held("version"), dest, held, staged, sha256.Sum256([]byte("VM")), errHostChanged)
		}
		return dir, dest, held, rollback
	}
	t.Run("newer save renamed into place", func(t *testing.T) {
		dir, dest, held, rollback := setup(t)
		writeMirrorFile(t, dir, "new", "editor")
		if err := os.Rename(filepath.Join(dir, "new"), dest); err != nil {
			t.Fatal(err)
		}
		err := rollback()
		var kept *retainedError
		if !errors.Is(err, errHostChanged) || !errors.As(err, &kept) || !strings.Contains(err.Error(), held("version")) {
			t.Fatalf("rollback: %v", err)
		}
		checkMirrorFile(t, dir, "work", "editor")
		checkMirrorFile(t, dir, "held/version", "host")
		if _, err := os.Lstat(held("vm")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("restored save also remains in the recovery directory: %v", err)
		}
	})
	t.Run("VM version open for writing", func(t *testing.T) {
		dir, dest, held, rollback := setup(t)
		writer, err := os.OpenFile(dest, os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer writer.Close()
		err = rollback()
		if !errors.Is(err, errHostChanged) || !strings.Contains(err.Error(), held("vm")) {
			t.Fatalf("rollback: %v", err)
		}
		checkMirrorFile(t, dir, "work", "host")
		// 巻き戻しの後に書き込まれた内容も、退避先から取り出せる。
		if _, err := writer.WriteString("editor"); err != nil {
			t.Fatal(err)
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		checkMirrorFile(t, dir, "held/vm", "editor")
	})
	t.Run("unchanged VM version", func(t *testing.T) {
		dir, _, held, rollback := setup(t)
		requireLease(t, dir)
		if err := rollback(); err != errHostChanged {
			t.Fatalf("rollback: %v", err)
		}
		checkMirrorFile(t, dir, "work", "host")
		for _, file := range []string{"vm", "version"} {
			if _, err := os.Lstat(held(file)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("%s remains after a clean rollback: %v", file, err)
			}
		}
	})
}

// requireLease は、dir のファイルシステムで読み取りリースを取れなければテストを飛ばす。
func requireLease(t *testing.T, dir string) {
	t.Helper()
	if !leaseAvailable(t, dir) {
		t.Skip("file leases unavailable")
	}
}

// leaseAvailable は、dir のファイルシステムで読み取りリースを取れるかを返す。
func leaseAvailable(t *testing.T, dir string) bool {
	t.Helper()
	writeMirrorFile(t, dir, ".lease-probe", "probe")
	probe := filepath.Join(dir, ".lease-probe")
	defer os.Remove(probe)
	f, err := os.Open(probe)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	return readLease(f) == nil
}

// 公開中に親ディレクトリが移動したら、退避先は移動後の場所で伝える。
func TestPublishReportsHeldFileAfterParentMoves(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "dir"), 0700); err != nil {
		t.Fatal(err)
	}
	writeMirrorFile(t, root, "dir/work", "before")
	writeMirrorFile(t, root, "staged", "VM")
	parent, err := os.Open(filepath.Join(root, "dir"))
	if err != nil {
		t.Fatal(err)
	}
	defer parent.Close()
	dest := fmt.Sprintf("/proc/self/fd/%d/work", parent.Fd())
	checked := checkedPublishFile(t, dest)
	confirm := func() error {
		if err := os.Rename(filepath.Join(root, "dir"), filepath.Join(root, "moved")); err != nil {
			t.Fatal(err)
		}
		// 移動先で、エディターが保存し直す。
		writeMirrorFile(t, root, "moved/new", "editor")
		if err := os.Rename(filepath.Join(root, "moved", "new"), filepath.Join(root, "moved", "work")); err != nil {
			t.Fatal(err)
		}
		return errHostChanged
	}
	err = publishExisting(context.Background(), dest, filepath.Join(root, "dir"), checked, filepath.Join(root, "staged"), sha256.Sum256([]byte("VM")), confirm, io.Discard)
	held, globErr := filepath.Glob(filepath.Join(root, "moved", ".avi-held-*", "version"))
	if !errors.Is(err, errHostChanged) || globErr != nil || len(held) != 1 || !strings.Contains(err.Error(), held[0]) {
		t.Fatalf("expected the moved recovery path: %v, files %v, glob error %v", err, held, globErr)
	}
	checkMirrorFile(t, filepath.Dir(held[0]), "version", "before")
	checkMirrorFile(t, root, "moved/work", "editor")
}

// ホストで Gitlink としてステージされたパスそのものにも、VM のファイルを置かない。
func TestMirrorHoldsNewGitlinkPath(t *testing.T) {
	f := newMirrorFixture(t)
	f.start()
	f.git("update-index", "--add", "--cacheinfo", "160000,"+strings.Repeat("1", 40)+",module")
	writeMirrorFile(t, f.vm, "module", "VM")
	writeMirrorFile(t, f.vm, "z.txt", "later")
	f.apply("module")
	if _, err := os.Lstat(filepath.Join(f.repo, "module")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("VM file placed at a submodule path: %v", err)
	}
	checkMirrorFile(t, f.repo, "z.txt", "later")
}

// ステージへのコピー中に無視対象になったパスは、公開せずに保留する。ホストの
// 版を選んでも、共有していたファイルは検証に含める。
func TestMirrorRechecksIgnoreBeforePublishing(t *testing.T) {
	f := newMirrorFixture(t)
	writeMirrorFile(t, f.repo, "cache.txt", "shared")
	f.start()
	writeMirrorFile(t, f.vm, "cache.txt", "VM")
	archive := f.snapshot()
	ignored := false
	ctx := publicationContext{f.ctx, func() {
		staged, err := filepath.Glob(filepath.Join(f.repo, ".avi-sync-*"))
		if err != nil {
			t.Fatal(err)
		}
		if ignored || len(staged) == 0 {
			return
		}
		ignored = true
		writeMirrorFile(t, f.repo, ".git/info/exclude", "cache.txt\n")
	}}
	pending, _, err := f.mirror.Apply(ctx, archive)
	if !ignored || err != nil || !slices.Equal(pending, []string{"cache.txt"}) {
		t.Fatalf("ignored = %v, pending = %v, error = %v", ignored, pending, err)
	}
	checkMirrorFile(t, f.repo, "cache.txt", "shared")
	// VM の版を選んでも反映できないので、実行できる解決方法を案内する。
	if description := f.mirror.DescribeConflict("cache.txt"); !strings.Contains(description, "keep the host version") {
		t.Fatalf("conflict description lacks a usable resolution: %s", description)
	}
	if _, _, err := f.mirror.Resolve(f.ctx, archive, "cache.txt", true); err != nil {
		t.Fatal(err)
	}
	verified := filepath.Join(f.scratch, "verify.tar")
	if _, err := f.mirror.SnapshotWorktree(f.ctx, verified); err != nil {
		t.Fatal(err)
	}
	r, err := os.Open(verified)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	entries, err := readMirrorArchive(f.ctx, r, nil)
	if err != nil {
		t.Fatal(err)
	}
	if entries["cache.txt"].version.digest != sha256.Sum256([]byte("shared")) {
		t.Fatalf("verification omits the kept host version: %v", entries)
	}
}

// 保護するディレクトリの名前そのものに置くシンボリックリンクも、確認の対象にする。
func TestMirrorHoldsProtectedDirectoryNames(t *testing.T) {
	f := newMirrorFixture(t)
	writeMirrorFile(t, f.repo, "tools/settings.json", "{}\n")
	f.start()
	if err := os.Symlink("tools", filepath.Join(f.vm, ".vscode")); err != nil {
		t.Fatal(err)
	}
	f.apply(".vscode")
	if _, err := os.Lstat(filepath.Join(f.repo, ".vscode")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unreviewed .vscode appeared on host: %v", err)
	}
}

// 保護対象のファイルを、ホストと VM の両方で同じディレクトリに置き換えたら、
// 競合にせず、一致したものとして扱う。
func TestMirrorConvergedProtectedFileToDirectory(t *testing.T) {
	f := newMirrorFixture(t)
	writeMirrorFile(t, f.repo, "config.nix", "old\n")
	f.start()
	for _, dir := range []string{f.repo, f.vm} {
		if err := os.Remove(filepath.Join(dir, "config.nix")); err != nil {
			t.Fatal(err)
		}
		writeMirrorFile(t, dir, "config.nix/child", "same\n")
	}
	f.apply()
	checkMirrorFile(t, f.repo, "config.nix/child", "same\n")
}

// 巻き戻しで表示パスを取り出したら、最初のホストの版ではなく、さらに新しい保存
// だった。その保存を表示パスに戻し、前の保存は退避先に残す。
func TestRestoreNewerSaveKeepsNewestSave(t *testing.T) {
	dir := t.TempDir()
	writeMirrorFile(t, dir, "held/version", "save two")
	writeMirrorFile(t, dir, "first", "save one")
	first, err := os.Lstat(filepath.Join(dir, "first"))
	if err != nil {
		t.Fatal(err)
	}
	writeMirrorFile(t, dir, "work", "save three")
	held := func(file string) string { return filepath.Join(dir, "held", file) }
	err = restoreNewerSave(held("version"), filepath.Join(dir, "work"), held, first, errHostChanged)
	var kept *retainedError
	if !errors.Is(err, errHostChanged) || !errors.As(err, &kept) || !strings.Contains(err.Error(), held("version")) {
		t.Fatalf("restore: %v", err)
	}
	checkMirrorFile(t, dir, "work", "save three")
	checkMirrorFile(t, dir, "held/version", "save two")
	if _, err := os.Lstat(held("earlier")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("restored save also remains in the recovery directory: %v", err)
	}
}

// 空になった親ディレクトリは、削除に使った親とその祖先だけを片付ける。利用者が
// 親を移して同じ名前に作った別の空のディレクトリは残す。
func TestPruneEmptyParentsOnlyRemovesPinnedParents(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"a/b", "x/y"} {
		if err := os.MkdirAll(filepath.Join(dir, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	root, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	pinned, err := os.Open(filepath.Join(dir, "a", "b"))
	if err != nil {
		t.Fatal(err)
	}
	defer pinned.Close()
	pruneEmptyParents(root, "a/b/file", pinned)
	if _, err := os.Lstat(filepath.Join(dir, "a")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("emptied parents remain: %v", err)
	}

	moved, err := os.Open(filepath.Join(dir, "x", "y"))
	if err != nil {
		t.Fatal(err)
	}
	defer moved.Close()
	if err := os.Rename(filepath.Join(dir, "x", "y"), filepath.Join(dir, "moved")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "x", "y"), 0o755); err != nil {
		t.Fatal(err)
	}
	pruneEmptyParents(root, "x/y/file", moved)
	if info, err := os.Lstat(filepath.Join(dir, "x", "y")); err != nil || !info.IsDir() {
		t.Fatalf("removed the user's replacement directory: %v", err)
	}
}

// 巻き戻しで表示パスから取り出したのが最初のホストの版なら、新しい保存を表示
// パスに戻し、最初の版は退避先の version に移して、その場所を知らせる。
func TestRestoreNewerSaveReportsWhereEarlierVersionStays(t *testing.T) {
	dir := t.TempDir()
	writeMirrorFile(t, dir, "held/version", "save two")
	writeMirrorFile(t, dir, "work", "save one")
	first, err := os.Lstat(filepath.Join(dir, "work"))
	if err != nil {
		t.Fatal(err)
	}
	held := func(file string) string { return filepath.Join(dir, "held", file) }
	err = restoreNewerSave(held("version"), filepath.Join(dir, "work"), held, first, errHostChanged)
	var kept *retainedError
	if !errors.Is(err, errHostChanged) || !errors.As(err, &kept) || !strings.Contains(err.Error(), held("version")) {
		t.Fatalf("restore: %v", err)
	}
	checkMirrorFile(t, dir, "work", "save two")
	checkMirrorFile(t, dir, "held/version", "save one")
	if _, err := os.Lstat(held("earlier")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the earlier version also remains under another name: %v", err)
	}
}

// 検証用のスナップショットを作っている間に、ホストでディレクトリが Gitlink と
// してステージされたら、その配下のファイルは VM に送らない。
func TestSnapshotWorktreeRechecksNewGitlink(t *testing.T) {
	f := newMirrorFixture(t)
	f.start()
	writeMirrorFile(t, f.vm, "module/file", "shared\n")
	f.apply()
	staged := false
	ctx := &onFirstRead{Context: f.ctx, run: func() {
		f.git("update-index", "--add", "--cacheinfo", "160000,"+strings.Repeat("1", 40)+",module")
		staged = true
	}}
	archive := filepath.Join(f.scratch, "verify.tar")
	if _, err := f.mirror.SnapshotWorktree(ctx, archive); err != nil || !staged {
		t.Fatalf("staged = %v, error = %v", staged, err)
	}
	r, err := os.Open(archive)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	entries, err := readMirrorArchive(f.ctx, r, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := entries["module/file"]; ok {
		t.Fatalf("verification snapshot includes a path inside a new submodule: %v", entries)
	}
}

// 共有したファイルの有無を権限のために確かめられなければ、ないものとして扱わず
// エラーにする。パッチから黙って抜けると、VM の編集を回収できなくなる。
func TestWorktreeEntryReportsUnreadableParent(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permissions")
	}
	dir := t.TempDir()
	writeMirrorFile(t, dir, "locked/note", "shared")
	locked := filepath.Join(dir, "locked")
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0o700) })
	root, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if present, err := worktreeEntry(root, "locked/note"); err == nil {
		t.Fatalf("unreadable shared file reported as present = %v without an error", present)
	}
	if present, err := worktreeEntry(root, "missing/note"); err != nil || present {
		t.Fatalf("missing file: present = %v, error = %v", present, err)
	}
}

// ホストの版を選んだファイルの有無を権限のために確かめられなければ、ないものとして
// 扱わずエラーにする。共有の記録が消えると、そのファイルが検証から外れる。
func TestHostEntryExistsReportsUnreadableParent(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permissions")
	}
	dir := t.TempDir()
	writeMirrorFile(t, dir, "locked/note", "shared")
	locked := filepath.Join(dir, "locked")
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0o700) })
	root, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if exists, err := hostEntryExists(root, "locked/note"); err == nil {
		t.Fatalf("unreadable file reported as present = %v without an error", exists)
	}
	if exists, err := hostEntryExists(root, "missing/note"); err != nil || exists {
		t.Fatalf("missing file: present = %v, error = %v", exists, err)
	}
}

// 検証用のスナップショットを作っている間に、親ディレクトリが入れ子のチェック
// アウトになったら、その中のファイルは VM に送らない。
func TestSnapshotWorktreeRechecksNestedCheckout(t *testing.T) {
	f := newMirrorFixture(t)
	writeMirrorFile(t, f.repo, "module/note", "shared\n")
	writeMirrorFile(t, f.repo, "z", "z\n")
	f.start()
	archive := filepath.Join(f.scratch, "verify.tar")
	created := false
	ctx := publicationContext{f.ctx, func() {
		// module/note を書き終え、z をコピーしているところで入れ子のチェックアウトにする。
		if info, err := os.Stat(archive); !created && err == nil && info.Size() >= 1024 {
			created = true
			if _, err := gitOutput(f.ctx, filepath.Join(f.repo, "module"), io.Discard, "init", "--quiet", "--template="); err != nil {
				t.Fatal(err)
			}
		}
	}}
	if _, err := f.mirror.SnapshotWorktree(ctx, archive); err != nil || !created {
		t.Fatalf("created = %v, error = %v", created, err)
	}
	entries := readVerificationArchive(t, f, archive)
	if _, ok := entries["module/note"]; ok {
		t.Fatalf("verification snapshot includes a file in a new nested checkout: %v", entries)
	}
	if _, ok := entries["z"]; !ok {
		t.Fatalf("verification snapshot lost an ordinary file: %v", entries)
	}
}

// 検証用のスナップショットは、コピーし終えたファイルがその後に保存し直されたら、
// 作り直して新しい版を入れる。
func TestSnapshotWorktreeRecopiesFileSavedAfterCopy(t *testing.T) {
	f := newMirrorFixture(t)
	writeMirrorFile(t, f.repo, "a", "a=0")
	writeMirrorFile(t, f.repo, "z", "z=0")
	f.start()
	archive := filepath.Join(f.scratch, "verify.tar")
	saved := false
	ctx := publicationContext{f.ctx, func() {
		// a を書き終え、z をコピーしているところで a を保存し直す。
		if info, err := os.Stat(archive); !saved && err == nil && info.Size() >= 1024 {
			saved = true
			writeMirrorFile(t, f.repo, "a", "a=1")
		}
	}}
	if _, err := f.mirror.SnapshotWorktree(ctx, archive); err != nil || !saved {
		t.Fatalf("saved = %v, error = %v", saved, err)
	}
	if got := readVerificationArchive(t, f, archive)["a"]; got.version.digest != sha256.Sum256([]byte("a=1")) {
		t.Fatalf("verification snapshot kept an earlier save of a")
	}
}

// 検証用のスナップショットを作っている間に、作業ツリーのファイルが増えたら、
// 作り直してそのファイルも入れる。増えたファイルを含まない2つのスナップショットを
// 比べると、変わった作業ツリーに古い検証結果を当てはめてしまう。
func TestSnapshotWorktreeRechecksAddedFile(t *testing.T) {
	f := newMirrorFixture(t)
	writeMirrorFile(t, f.repo, "a", "a")
	writeMirrorFile(t, f.repo, "z", "z")
	f.start()
	archive := filepath.Join(f.scratch, "verify.tar")
	added := false
	ctx := publicationContext{f.ctx, func() {
		// a を書き終え、z をコピーしているところでファイルを加える。
		if info, err := os.Stat(archive); !added && err == nil && info.Size() >= 1024 {
			added = true
			writeMirrorFile(t, f.repo, "new_test.go", "package a\n")
		}
	}}
	if _, err := f.mirror.SnapshotWorktree(ctx, archive); err != nil || !added {
		t.Fatalf("added = %v, error = %v", added, err)
	}
	if _, ok := readVerificationArchive(t, f, archive)["new_test.go"]; !ok {
		t.Fatal("verification snapshot missed a file added during the copy")
	}
}

// 検証用スナップショットに入れなかった追跡済みのファイルが、列挙し直している
// 間に戻ったら、そのファイルなしで検証させず、スナップショットを作り直す。
func TestSnapshotWorktreeRechecksRestoredTrackedFile(t *testing.T) {
	f := newMirrorFixture(t)
	writeMirrorFile(t, f.repo, "settings.json", "{}\n")
	writeMirrorFile(t, f.repo, "z", "z")
	f.git("add", "settings.json", "z")
	f.start()
	if err := os.Remove(filepath.Join(f.repo, "settings.json")); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(f.scratch, "verify.tar")
	// tar を書き始めた後の ls-files、つまり列挙し直すときに、一度だけ戻す。
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	tools := t.TempDir()
	script := "#!/bin/sh\n" +
		"case \" $* \" in *\" ls-files \"*)\n" +
		"\tif [ -s \"$AVI_TEST_ARCHIVE\" ] && [ ! -e \"$AVI_TEST_MARKER\" ]; then : > \"$AVI_TEST_MARKER\"; printf '{}\\n' > \"$AVI_TEST_TARGET\"; fi;;\n" +
		"esac\n" +
		"exec '" + realGit + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(tools, "git"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(tools, "restored")
	t.Setenv("PATH", tools+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("AVI_TEST_ARCHIVE", archive)
	t.Setenv("AVI_TEST_MARKER", marker)
	t.Setenv("AVI_TEST_TARGET", filepath.Join(f.repo, "settings.json"))
	if _, err := f.mirror.SnapshotWorktree(f.ctx, archive); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("the tracked file was not restored during the recheck: %v", err)
	}
	if _, ok := readVerificationArchive(t, f, archive)["settings.json"]; !ok {
		t.Fatal("verification snapshot missed a tracked file restored during the recheck")
	}
}

// セッション中に Git の管理ディレクトリを作業ツリーの中の別の名前へ移しても、
// その中身を検証用スナップショットに入れず、VM が作ったフックも反映しない。
func TestMirrorExcludesMovedGitDirectory(t *testing.T) {
	f := newMirrorFixture(t)
	writeMirrorFile(t, f.repo, "a", "a")
	f.start()
	if err := os.Mkdir(filepath.Join(f.repo, "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(f.repo, ".git"), filepath.Join(f.repo, "x", "gitdir")); err != nil {
		t.Fatal(err)
	}
	writeMirrorFile(t, f.repo, ".git", "gitdir: x/gitdir\n")
	writeMirrorFile(t, f.vm, "x/gitdir/hooks/post-checkout", "#!/bin/sh\n")
	f.apply()
	if _, err := os.Lstat(filepath.Join(f.repo, "x", "gitdir", "hooks", "post-checkout")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("VM hook reached the moved Git directory: %v", err)
	}
	archive := filepath.Join(f.scratch, "verify.tar")
	if _, err := f.mirror.SnapshotWorktree(f.ctx, archive); err != nil {
		t.Fatal(err)
	}
	entries := readVerificationArchive(t, f, archive)
	if _, ok := entries["a"]; !ok {
		t.Fatalf("verification snapshot lost a: %v", entries)
	}
	for name := range entries {
		if strings.HasPrefix(name, "x/") {
			t.Fatalf("verification snapshot includes the moved Git directory: %q", name)
		}
	}
}

// 同期の途中で Git の管理ディレクトリが作業ツリーの中へ移されても、VM が作った
// フックをその中へ公開しない。
func TestMirrorRechecksGitDirectoryBeforePublishing(t *testing.T) {
	f := newMirrorFixture(t)
	writeMirrorFile(t, f.repo, "a", "a")
	f.start()
	writeMirrorFile(t, f.vm, "a", "VM")
	writeMirrorFile(t, f.vm, "y/hooks/post-checkout", "#!/bin/sh\n")
	archive := f.snapshot()
	moved := false
	ctx := publicationContext{f.ctx, func() {
		// a を公開している間に、利用者が管理ディレクトリを y へ移す。
		staged, err := filepath.Glob(filepath.Join(f.repo, ".avi-held-*"))
		if err != nil {
			t.Fatal(err)
		}
		if moved || len(staged) == 0 {
			return
		}
		moved = true
		if err := os.Rename(filepath.Join(f.repo, ".git"), filepath.Join(f.repo, "y")); err != nil {
			t.Fatal(err)
		}
		writeMirrorFile(t, f.repo, ".git", "gitdir: y\n")
	}}
	pending, _, err := f.mirror.Apply(ctx, archive)
	if !moved || err != nil || !slices.Equal(pending, []string{"y/hooks/post-checkout"}) {
		t.Fatalf("moved = %v, pending = %v, error = %v", moved, pending, err)
	}
	checkMirrorFile(t, f.repo, "a", "VM")
	if _, err := os.Lstat(filepath.Join(f.repo, "y", "hooks", "post-checkout")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("VM hook reached the moved Git directory: %v", err)
	}
}

// セッション中にホストの Git の管理ディレクトリが共有済みのパスへ移されたら、
// その下のパスを VM 側の削除として扱わず、競合にもしない。除外したパスに VM が
// 作ったファイルは反映せず、反映しなかった版として知らせる。
func TestMirrorReportsVMFilesUnderNewExclusions(t *testing.T) {
	f := newMirrorFixture(t)
	writeMirrorFile(t, f.repo, "admin/note", "shared")
	writeMirrorFile(t, f.repo, "a", "a")
	f.start()
	if err := os.RemoveAll(filepath.Join(f.repo, "admin")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(f.repo, ".git"), filepath.Join(f.repo, "admin")); err != nil {
		t.Fatal(err)
	}
	writeMirrorFile(t, f.repo, ".git", "gitdir: admin\n")
	writeMirrorFile(t, f.vm, "a", "VM")
	pending, notice, err := f.mirror.Apply(f.ctx, f.snapshot())
	if err != nil || len(pending) != 0 || notice != "" || len(f.mirror.Unreflected()) != 0 {
		t.Fatalf("pending = %q, notice = %q, unreflected = %q, error = %v", pending, notice, f.mirror.Unreflected(), err)
	}
	checkMirrorFile(t, f.repo, "a", "VM")

	writeMirrorFile(t, f.vm, "admin/new", "VM only")
	pending, notice, err = f.mirror.Apply(f.ctx, f.snapshot())
	if err != nil || len(pending) != 0 || !strings.Contains(notice, `"admin/new"`) || !slices.Equal(f.mirror.Unreflected(), []string{"admin/new"}) {
		t.Fatalf("pending = %q, notice = %q, unreflected = %q, error = %v", pending, notice, f.mirror.Unreflected(), err)
	}
	if _, err := os.Lstat(filepath.Join(f.repo, "admin", "new")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("VM file reached the Git directory: %v", err)
	}
}

// 検証用スナップショットを書いている間に Git の管理ディレクトリが作業ツリーの
// 中へ移されても、その中身を VM に送らない。
func TestSnapshotWorktreeRechecksGitDirectory(t *testing.T) {
	f := newMirrorFixture(t)
	writeMirrorFile(t, f.repo, "a", "a")
	writeMirrorFile(t, f.repo, "z", "z")
	f.start()
	archive := filepath.Join(f.scratch, "verify.tar")
	moved := false
	ctx := publicationContext{f.ctx, func() {
		// a を書き終え、z をコピーしているところで移す。
		if info, err := os.Stat(archive); moved || err != nil || info.Size() < 1024 {
			return
		}
		moved = true
		if err := os.Rename(filepath.Join(f.repo, ".git"), filepath.Join(f.repo, "admin")); err != nil {
			t.Fatal(err)
		}
		writeMirrorFile(t, f.repo, ".git", "gitdir: admin\n")
	}}
	if _, err := f.mirror.SnapshotWorktree(ctx, archive); err != nil || !moved {
		t.Fatalf("moved = %v, error = %v", moved, err)
	}
	entries := readVerificationArchive(t, f, archive)
	if _, ok := entries["z"]; !ok {
		t.Fatalf("verification snapshot lost z: %v", entries)
	}
	for name := range entries {
		if strings.HasPrefix(name, "admin/") {
			t.Fatalf("verification snapshot includes the moved Git directory: %q", name)
		}
	}
}

// コピーの間だけ入れ子のチェックアウトに見えたために省いたファイルは、
// 境界がなくなっていれば、スナップショットを作り直して入れる。
func TestSnapshotWorktreeRechecksTemporaryNestedBoundary(t *testing.T) {
	f := newMirrorFixture(t)
	writeMirrorFile(t, f.repo, "a", "a")
	writeMirrorFile(t, f.repo, "nested/old", "old")
	writeMirrorFile(t, f.repo, "z", "z")
	f.git("add", "a", "nested/old", "z")
	f.start()
	boundary := filepath.Join(f.repo, "nested", ".git")
	if err := os.Mkdir(boundary, 0o755); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(f.scratch, "verify.tar")
	removed := false
	ctx := publicationContext{f.ctx, func() {
		// nested/old を省いた後、z をコピーしているところで境界を消す。
		if info, err := os.Stat(archive); !removed && err == nil && info.Size() >= 1024 {
			removed = true
			if err := os.Remove(boundary); err != nil {
				t.Fatal(err)
			}
		}
	}}
	if _, err := f.mirror.SnapshotWorktree(ctx, archive); err != nil || !removed {
		t.Fatalf("removed = %v, error = %v", removed, err)
	}
	if _, ok := readVerificationArchive(t, f, archive)["nested/old"]; !ok {
		t.Fatal("verification snapshot missed a file omitted for a temporary nested checkout")
	}
}

// 列挙した後に無視対象になった未共有のファイルは、VM に送らない。共有済みの
// ファイルは、無視対象になっても従来どおり送る。
func TestSnapshotWorktreeRechecksNewIgnoreRule(t *testing.T) {
	f := newMirrorFixture(t)
	writeMirrorFile(t, f.repo, "shared-cache", "shared")
	f.start()
	writeMirrorFile(t, f.repo, "local-cache", "private")
	writeMirrorFile(t, f.repo, "z", "z")
	archive := filepath.Join(f.scratch, "verify.tar")
	ignored := false
	ctx := publicationContext{f.ctx, func() {
		if info, err := os.Stat(archive); !ignored && err == nil && info.Size() >= 1024 {
			ignored = true
			writeMirrorFile(t, f.repo, ".git/info/exclude", "*-cache\n")
		}
	}}
	if _, err := f.mirror.SnapshotWorktree(ctx, archive); err != nil || !ignored {
		t.Fatalf("ignored = %v, error = %v", ignored, err)
	}
	entries := readVerificationArchive(t, f, archive)
	if _, ok := entries["local-cache"]; ok {
		t.Fatal("verification snapshot sent a file ignored during the copy")
	}
	for _, name := range []string{"shared-cache", "z"} {
		if _, ok := entries[name]; !ok {
			t.Fatalf("verification snapshot lost %q: %v", name, entries)
		}
	}
}

func readVerificationArchive(t *testing.T, f *mirrorFixture, archive string) map[string]mirrorEntry {
	t.Helper()
	r, err := os.Open(archive)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	entries, err := readMirrorArchive(f.ctx, r, nil)
	if err != nil {
		t.Fatal(err)
	}
	return entries
}

// リースを取った後に、エディターが旧ファイルを書き込み用に開こうとすると、その
// open はリースが外れるまで待つ。公開の後も、その保存を退避先から取り出せる。
func TestPublishKeepsHostVersionForWaitingWriter(t *testing.T) {
	dir := t.TempDir()
	requireLease(t, dir)
	dest := filepath.Join(dir, "work")
	writeMirrorFile(t, dir, "work", "before")
	checked := checkedPublishFile(t, dest)
	writeMirrorFile(t, dir, "staged", "VM")
	opened := make(chan *os.File, 1)
	go func() {
		f, err := os.OpenFile(dest, os.O_WRONLY, 0)
		if err != nil {
			f = nil
		}
		opened <- f
	}()
	for deadline := time.Now().Add(5 * time.Second); !leaseBreakPending(checked.file); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the editor's open did not wait for the lease")
		}
	}
	err := publishExisting(context.Background(), dest, dir, checked, filepath.Join(dir, "staged"), sha256.Sum256([]byte("VM")), nil, io.Discard)
	held, globErr := filepath.Glob(filepath.Join(dir, ".avi-held-*", "version"))
	var notice *publishedNotice
	if !errors.As(err, &notice) || globErr != nil || len(held) != 1 || !strings.Contains(err.Error(), held[0]) {
		t.Fatalf("publish: %v, kept %v (%v)", err, held, globErr)
	}
	checkMirrorFile(t, dir, "work", "VM")
	// リースを外すと、待っていたエディターの open が続き、旧ファイルに保存する。
	checked.file.Close()
	writer := <-opened
	if writer == nil {
		t.Fatal("the editor could not open the file")
	}
	if _, err := writer.WriteString("editor"); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	checkMirrorFile(t, filepath.Dir(held[0]), "version", "editor")
}

// 削除の確定の直前に利用者が同じ名前で保存し直したら、その保存を残し、削除は
// 反映済みにせず保留させる。
func TestPublishHoldsDeletionWhenNameReturnsBeforeConfirmation(t *testing.T) {
	dir := t.TempDir()
	dest := filepath.Join(dir, "work")
	writeMirrorFile(t, dir, "work", "before")
	checked := checkedPublishFile(t, dest)
	err := publishExisting(context.Background(), dest, dir, checked, "", [sha256.Size]byte{}, func() error {
		writeMirrorFile(t, dir, "work", "editor")
		return nil
	}, io.Discard)
	if !errors.Is(err, errHostChanged) {
		t.Fatalf("deletion over a new save: %v", err)
	}
	checkMirrorFile(t, dir, "work", "editor")
}

// 削除を戻せないとき、取り出したホストの版を書き込み用に開こうとして待っている
// エディターがいれば、その保存先を退避先に残す。
func TestPublishKeepsDeletedVersionForWaitingWriter(t *testing.T) {
	dir := t.TempDir()
	requireLease(t, dir)
	dest := filepath.Join(dir, "work")
	writeMirrorFile(t, dir, "work", "before")
	checked := checkedPublishFile(t, dest)
	opened := make(chan *os.File, 1)
	go func() {
		f, err := os.OpenFile(dest, os.O_WRONLY, 0)
		if err != nil {
			f = nil
		}
		opened <- f
	}()
	for deadline := time.Now().Add(5 * time.Second); !leaseBreakPending(checked.file); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the editor's open did not wait for the lease")
		}
	}
	err := publishExisting(context.Background(), dest, dir, checked, "", [sha256.Size]byte{}, func() error {
		writeMirrorFile(t, dir, "work", "newer")
		return nil
	}, io.Discard)
	held, globErr := filepath.Glob(filepath.Join(dir, ".avi-held-*", "version"))
	var kept *retainedError
	if !errors.Is(err, errHostChanged) || !errors.As(err, &kept) || globErr != nil || len(held) != 1 || !strings.Contains(err.Error(), held[0]) {
		t.Fatalf("publish: %v, kept %v (%v)", err, held, globErr)
	}
	checkMirrorFile(t, dir, "work", "newer")
	checked.file.Close()
	writer := <-opened
	if writer == nil {
		t.Fatal("the editor could not open the file")
	}
	if _, err := writer.WriteString("editor"); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	checkMirrorFile(t, filepath.Dir(held[0]), "version", "editor")
}

// 利用者が選んだ VM の版を反映できたら、退避した版の場所を知らせる必要があっても、
// 解決の失敗としては返さない。
func TestResolveReportsRetainedVersionAsNotice(t *testing.T) {
	f := newMirrorFixture(t)
	requireLease(t, f.repo)
	writeMirrorFile(t, f.repo, "file", "base")
	f.start()
	writeMirrorFile(t, f.repo, "file", "host")
	writeMirrorFile(t, f.vm, "file", "VM")
	archive := f.apply("file")
	ctx, started, opened := openHeldVersionForWriting(t, f)
	pending, notice, err := f.mirror.Resolve(ctx, archive, "file", false)
	if !*started || err != nil || len(pending) != 0 || !strings.Contains(notice, ".avi-held-") {
		t.Fatalf("started = %v, pending = %v, notice = %q, error = %v", *started, pending, notice, err)
	}
	checkMirrorFile(t, f.repo, "file", "VM")
	if w := <-opened; w != nil {
		w.Close()
	}
}

// 自動の反映でも、VM の版を反映できたら、退避した版の場所を知らせる必要が
// あっても、反映の失敗としては返さず、通知として返す。
func TestApplyReportsRetainedVersionAsNotice(t *testing.T) {
	f := newMirrorFixture(t)
	requireLease(t, f.repo)
	writeMirrorFile(t, f.repo, "file", "base")
	f.start()
	writeMirrorFile(t, f.vm, "file", "VM")
	archive := f.snapshot()
	ctx, started, opened := openHeldVersionForWriting(t, f)
	pending, notice, err := f.mirror.Apply(ctx, archive)
	if !*started || err != nil || len(pending) != 0 || !strings.Contains(notice, ".avi-held-") {
		t.Fatalf("started = %v, pending = %v, notice = %q, error = %v", *started, pending, notice, err)
	}
	checkMirrorFile(t, f.repo, "file", "VM")
	if w := <-opened; w != nil {
		w.Close()
	}
	if _, notice, err := f.mirror.Apply(f.ctx, archive); err != nil || notice != "" {
		t.Fatalf("reflected VM version was not recorded: notice = %q, error = %v", notice, err)
	}
}

// 一括反映が途中で止まっても、それまでに反映して退避した版の場所は返す。反映した
// 版は記録したので、やり直しても同じ通知は出ない。
func TestApplyReturnsNoticesWhenStoppedPartway(t *testing.T) {
	f := newMirrorFixture(t)
	requireLease(t, f.repo)
	writeMirrorFile(t, f.repo, "a", "base")
	writeMirrorFile(t, f.repo, "z", "base")
	f.start()
	writeMirrorFile(t, f.vm, "a", "VM")
	writeMirrorFile(t, f.vm, "z", "VM")
	archive := f.snapshot()
	held, started, opened := openHeldVersionForWriting(t, f)
	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	before := f.mirror.base["a"]
	// a を反映して記録した後、z に進む前に取り消す。
	stopping := publicationContext{ctx, func() {
		held.check()
		if *started && f.mirror.base["a"] != before {
			cancel()
		}
	}}
	_, notice, err := f.mirror.Apply(stopping, archive)
	if !*started || !errors.Is(err, context.Canceled) || !strings.Contains(notice, `"a"`) || !strings.Contains(notice, ".avi-held-") {
		t.Fatalf("started = %v, notice = %q, error = %v", *started, notice, err)
	}
	checkMirrorFile(t, f.repo, "a", "VM")
	checkMirrorFile(t, f.repo, "z", "base")
	if w := <-opened; w != nil {
		w.Close()
	}
	if _, notice, err := f.mirror.Apply(f.ctx, archive); err != nil || notice != "" {
		t.Fatalf("retry: notice = %q, error = %v", notice, err)
	}
	checkMirrorFile(t, f.repo, "z", "VM")
}

// openHeldVersionForWriting は、公開の途中で、取り出したホストの版をエディターが
// 書き込み用に開こうとして待つ状態を作るコンテキストを返す。公開を続けるのは、
// その open がリースの解除を求めたことを確かめてから。open の結果は opened に届く。
func openHeldVersionForWriting(t *testing.T, f *mirrorFixture) (ctx publicationContext, started *bool, opened chan *os.File) {
	opened = make(chan *os.File, 1)
	started = new(bool)
	ctx = publicationContext{f.ctx, func() {
		held, err := filepath.Glob(filepath.Join(f.repo, ".avi-held-*", "version"))
		if *started || err != nil || len(held) != 1 {
			return
		}
		*started = true
		lease := leasedDescriptor(t, held[0])
		go func() {
			w, err := os.OpenFile(held[0], os.O_WRONLY, 0)
			if err != nil {
				w = nil
			}
			opened <- w
		}()
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
			state, _, errno := syscall.Syscall(syscall.SYS_FCNTL, lease, syscall.F_GETLEASE, 0)
			if errno == 0 && state != syscall.F_RDLCK {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("the editor's open did not wait for the lease")
			}
		}
	}}
	return ctx, started, opened
}

// leasedDescriptor は、このプロセスで name の読み取りリースを持つ記述子を返す。
// リースの解除を求められると F_GETLEASE はリースのない記述子と同じ値を返すので、
// 解除を求められる前に呼ぶ。
func leasedDescriptor(t *testing.T, name string) uintptr {
	t.Helper()
	name, err := filepath.EvalSymlinks(name)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		fd, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		if target, err := os.Readlink(filepath.Join("/proc/self/fd", entry.Name())); err != nil || target != name {
			continue
		}
		state, _, errno := syscall.Syscall(syscall.SYS_FCNTL, uintptr(fd), syscall.F_GETLEASE, 0)
		if errno == 0 && state == syscall.F_RDLCK {
			return uintptr(fd)
		}
	}
	t.Fatalf("no read lease on %q", name)
	return 0
}

// 相対パスの作業ディレクトリでも、チェックアウトと差分の作成が働く。
func TestCheckoutAcceptsRelativeDirectories(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	source := filepath.Join(root, "source")
	writeMirrorFile(t, source, "file", "base\n")
	for _, args := range [][]string{
		{"init", "--quiet", "--template="},
		{"add", "file"},
		{"-c", "user.name=Avi test", "-c", "user.email=avi@example.test", "commit", "--quiet", "-m", "base"},
	} {
		if _, err := gitOutput(ctx, source, io.Discard, args...); err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
	}
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(root); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chdir(wd) })
	var log strings.Builder
	commit, err := Checkout(ctx, source, "HEAD", "checkout", "checkout.git", &log)
	if err != nil {
		t.Fatalf("checkout with relative directories: %v\n%s", err, log.String())
	}
	writeMirrorFile(t, filepath.Join(root, "checkout"), "file", "edited\n")
	var patch strings.Builder
	if err := Diff(ctx, "checkout", "checkout.git", commit, &patch, &log); err != nil || !strings.Contains(patch.String(), "+edited") {
		t.Fatalf("diff with relative directories: %v\n%s\n%s", err, patch.String(), log.String())
	}
}
