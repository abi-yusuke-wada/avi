package gitjob

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestArchiveSnapshotEntryReportsRemovedEntryAsHostChange(t *testing.T) {
	for _, symlink := range []bool{false, true} {
		dir := t.TempDir()
		source := filepath.Join(dir, "selected")
		if symlink {
			if err := os.Symlink("target", source); err != nil {
				t.Fatal(err)
			}
		} else {
			writeMirrorFile(t, dir, "selected", "data")
		}
		info, err := os.Lstat(source)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(source); err != nil {
			t.Fatal(err)
		}
		_, err = archiveSnapshotEntry(context.Background(), tar.NewWriter(io.Discard), source, "selected", info)
		if !errors.Is(err, errHostChanged) {
			t.Fatalf("expected snapshot retry when selected %s disappeared, got %v", info.Mode(), err)
		}
	}
}

func TestSnapshotRetriesFileReplacedByDirectoryDuringCopy(t *testing.T) {
	repo := t.TempDir()
	if _, err := gitOutput(context.Background(), repo, io.Discard, "init", "--quiet", "--template="); err != nil {
		t.Fatal(err)
	}
	writeMirrorFile(t, repo, "a", "file")
	archive := filepath.Join(t.TempDir(), "snapshot.tar")
	replaced := false
	ctx := publicationContext{context.Background(), func() {
		// "a" の本文を書き終えた後、"a/b" をコピーする前にディレクトリへ置き換える。
		info, err := os.Stat(archive)
		if replaced || err != nil || info.Size() <= 512 {
			return
		}
		replaced = true
		if err := os.Remove(filepath.Join(repo, "a")); err != nil {
			t.Fatal(err)
		}
		writeMirrorFile(t, repo, "a/b", "child")
	}}
	// 前回の公開に "a" と "a/b" の両方があると、両方がコピーの候補になる。
	if _, err := writeRootSnapshot(ctx, repo, archive, io.Discard, []string{"a", "a/b"}, nil, rejectNested, nil); err != nil {
		t.Fatal(err)
	}
	if !replaced {
		t.Fatal("the file was not replaced during the snapshot")
	}
	r, err := os.Open(archive)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	entries, err := readMirrorArchive(context.Background(), r, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries["a/b"].version.kind != tar.TypeReg {
		t.Fatalf("snapshot after replacement contains unexpected files: %v", entries)
	}
}

func TestSnapshotRechecksPathsMissingDuringCopy(t *testing.T) {
	repo := t.TempDir()
	if _, err := gitOutput(context.Background(), repo, io.Discard, "init", "--quiet", "--template="); err != nil {
		t.Fatal(err)
	}
	writeMirrorFile(t, repo, "a/b", "child")
	writeMirrorFile(t, repo, "c", "later")
	archive := filepath.Join(t.TempDir(), "snapshot.tar")
	step := 0
	ctx := publicationContext{context.Background(), func() {
		if _, err := os.Stat(archive); err != nil {
			return
		}
		dir, saved := filepath.Join(repo, "a"), filepath.Join(repo, "a.saved")
		switch step {
		case 0:
			// 列挙の後、"a/b" をコピーする間だけ "a" を通常ファイルに置き換える。
			if err := os.Rename(dir, saved); err != nil {
				t.Fatal(err)
			}
			writeMirrorFile(t, repo, "a", "temporary")
		case 1:
			if err := errors.Join(os.Remove(dir), os.Rename(saved, dir)); err != nil {
				t.Fatal(err)
			}
		default:
			return
		}
		step++
	}}
	if _, err := writeRootSnapshot(ctx, repo, archive, io.Discard, nil, nil, rejectNested, nil); err != nil {
		t.Fatal(err)
	}
	if step != 2 {
		t.Fatalf("the parent was not replaced during the copy (step %d)", step)
	}
	r, err := os.Open(archive)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	entries, err := readMirrorArchive(context.Background(), r, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := entries["a/b"]; !ok || len(entries) != 2 {
		t.Fatalf("a file restored during the copy is missing: %v", entries)
	}
}

func TestSnapshotWorktreeOmitsKeptPrivateHostFile(t *testing.T) {
	f := newMirrorFixture(t)
	f.start()
	writeMirrorFile(t, f.repo, ".git/info/exclude", "private-cache\n")
	writeMirrorFile(t, f.repo, "private-cache", "local")
	writeMirrorFile(t, f.vm, "private-cache", "guest")
	archive := f.apply("private-cache")
	if _, _, err := f.mirror.Resolve(f.ctx, archive, "private-cache", true); err != nil {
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
	if _, err := tar.NewReader(r).Next(); !errors.Is(err, io.EOF) {
		t.Fatalf("expected empty snapshot after keeping local cache: %v", err)
	}
}

// 共有したファイルの親がホストで入れ子のリポジトリになったら、その中は VM に
// 送らない。省いたパスは、検証の結果に示せるよう返す。
func TestSnapshotWorktreeOmitsNewNestedCheckout(t *testing.T) {
	f := newMirrorFixture(t)
	writeMirrorFile(t, f.repo, "nested/old", "shared initially")
	writeMirrorFile(t, f.repo, "plain", "shared")
	f.start()
	nested := filepath.Join(f.repo, "nested")
	if _, err := gitOutput(f.ctx, nested, io.Discard, "init", "--quiet", "--template="); err != nil {
		t.Fatal(err)
	}
	writeMirrorFile(t, f.repo, "nested/old", "nested checkout data")
	writeMirrorFile(t, f.repo, ".gitignore", "nested/\nplain\n")
	archive := filepath.Join(f.scratch, "verify.tar")
	omitted, err := f.mirror.SnapshotWorktree(f.ctx, archive)
	if err != nil || !slices.Equal(omitted, []string{"nested/old"}) {
		t.Fatalf("omitted = %q, error = %v", omitted, err)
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
	if len(entries) != 2 || entries["plain"].version.kind != tar.TypeReg || entries[".gitignore"].version.kind != tar.TypeReg {
		t.Fatalf("verification snapshot contains unexpected files: %v", entries)
	}
}

// セッション中にホストで作った、共有していない入れ子のリポジトリも、中を送らずに
// 省いたパスとして返す。
func TestSnapshotWorktreeReportsUnsharedNestedRepository(t *testing.T) {
	f := newMirrorFixture(t)
	writeMirrorFile(t, f.repo, "plain", "shared")
	f.start()
	clone := filepath.Join(f.repo, "clone")
	writeMirrorFile(t, f.repo, "clone/file", "nested checkout data")
	if _, err := gitOutput(f.ctx, clone, io.Discard, "init", "--quiet", "--template="); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(f.scratch, "verify.tar")
	omitted, err := f.mirror.SnapshotWorktree(f.ctx, archive)
	if err != nil || !slices.Equal(omitted, []string{"clone"}) {
		t.Fatalf("omitted = %q, error = %v", omitted, err)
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
	if len(entries) != 1 || entries["plain"].version.kind != tar.TypeReg {
		t.Fatalf("verification snapshot contains unexpected files: %v", entries)
	}
}

func TestSnapshotWorktreeOmitsPreviouslySharedGitlinkChildren(t *testing.T) {
	f := newMirrorFixture(t)
	writeMirrorFile(t, f.repo, "module/previous", "shared")
	f.start()
	// Gitlink は、サブモジュールを初期化する前でも、チェックアウトの境界になる。
	f.git("update-index", "--add", "--cacheinfo", "160000,"+strings.Repeat("1", 40)+",module")
	archive := filepath.Join(f.scratch, "verification.tar")
	omitted, err := f.mirror.SnapshotWorktree(f.ctx, archive)
	if err != nil || !slices.Equal(omitted, []string{"module"}) {
		t.Fatalf("omitted = %q, error = %v", omitted, err)
	}
	r, err := os.Open(archive)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := tar.NewReader(r).Next(); !errors.Is(err, io.EOF) {
		t.Fatalf("snapshot included a retained submodule file: %v", err)
	}
}

func TestSnapshotUsesFilteredWorkingTreeAsBaseline(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	source := filepath.Join(root, "source worktree")
	checkout := filepath.Join(root, "checkout")
	archive := filepath.Join(root, "snapshot.tar")
	var log bytes.Buffer
	git := func(dir string, args ...string) string {
		t.Helper()
		output, err := gitOutput(ctx, dir, &log, args...)
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, &log)
		}
		return output
	}
	write := func(dir, name, content string, mode os.FileMode) {
		t.Helper()
		target := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
	}
	write(source, ".gitignore", "ignored.txt\ntracked-ignored.txt\n", 0o600)
	write(source, "nested/staged.txt", "base\n", 0o600)
	write(source, "executable.sh", "#!/bin/sh\n", 0o700)
	write(source, "deleted.txt", "delete me\n", 0o600)
	write(source, "redirected/example.txt", "tracked file\n", 0o600)
	write(source, "tracked-ignored.txt", "keep tracked\n", 0o600)
	git(source, "init", "--quiet", "--template=")
	git(source, "add", "--force", "--all")
	// 既存の Git オブジェクトを使い、認証情報のパスの項目をインデックスに加える。
	// このフィクスチャーは、該当するファイルシステムのパスを読まない。
	object := git(source, "hash-object", "tracked-ignored.txt")
	git(source, "update-index", "--add", "--cacheinfo", "100644,"+object+",old.env")
	git(source, "-c", "user.name=Avi test", "-c", "user.email=test@example.invalid", "commit", "-m", "base")
	base := git(source, "rev-parse", "HEAD")
	git(source, "update-index", "--force-remove", "old.env")
	git(source, "update-index", "--add", "--cacheinfo", "100644,"+object+",tracked.env")
	write(source, "nested/staged.txt", "staged\n", 0o600)
	git(source, "add", "nested/staged.txt")
	write(source, "nested/staged.txt", "latest working contents\n", 0o600)
	write(source, "new.txt", "initial untracked\n", 0o600)
	write(source, "ignored.txt", "excluded\n", 0o600)
	write(source, "globally-ignored.txt", "excluded by user config\n", 0o600)
	write(root, "global-ignore", "globally-ignored.txt\n", 0o600)
	globalConfig := filepath.Join(root, "git.config")
	git(source, "config", "--file", globalConfig, "core.excludesFile", filepath.Join(root, "global-ignore"))
	t.Setenv("GIT_CONFIG_GLOBAL", globalConfig)
	write(source, "nested/example.env", "dummy fixture\n", 0o600)
	write(source, "secrets/example.txt", "dummy fixture\n", 0o600)
	write(source, "profile/.claude/.credentials.json", "dummy fixture\n", 0o600)
	write(source, "profile/.config/gh/hosts.yml", "dummy fixture\n", 0o600)
	if err := os.Remove(filepath.Join(source, "deleted.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(source, "redirected/example.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(source, "redirected")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("secrets", filepath.Join(source, "redirected")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../new.txt", filepath.Join(source, "nested/link")); err != nil {
		t.Fatal(err)
	}
	before := git(source, "status", "--porcelain=v1")
	if err := Snapshot(ctx, filepath.Join(source, "nested"), archive, &log); err != nil {
		t.Fatalf("snapshot: %v\n%s", err, &log)
	}
	baseline, err := RestoreSnapshot(ctx, archive, checkout, &log)
	if err != nil {
		t.Fatalf("restore: %v\n%s", err, &log)
	}
	if after := git(source, "status", "--porcelain=v1"); after != before {
		t.Fatalf("source changed from %q to %q", before, after)
	}
	if baseline == base || git(checkout, "rev-list", "--count", "HEAD") != "1" {
		t.Fatal("source history was imported into the VM checkout")
	}
	wantFiles := ".gitignore\nexecutable.sh\nnested/link\nnested/staged.txt\nnew.txt\nredirected\ntracked-ignored.txt"
	if got := git(checkout, "ls-files"); got != wantFiles {
		t.Fatalf("restored files:\n%s\nwant:\n%s", got, wantFiles)
	}
	if info, err := os.Stat(filepath.Join(checkout, "executable.sh")); err != nil || info.Mode()&0o100 == 0 {
		t.Fatalf("executable bit was lost: %v, %v", info, err)
	}
	if target, err := os.Readlink(filepath.Join(checkout, "nested/link")); err != nil || target != "../new.txt" {
		t.Fatalf("symlink is %q, %v", target, err)
	}
	if data, err := os.ReadFile(filepath.Join(checkout, "nested/staged.txt")); err != nil || string(data) != "latest working contents\n" {
		t.Fatalf("restored working contents are %q, %v", data, err)
	}
	var diff bytes.Buffer
	if err := Diff(ctx, checkout, "", baseline, &diff, &log); err != nil || diff.Len() != 0 {
		t.Fatalf("restored snapshot is dirty: %v\n%s", err, &diff)
	}
	write(checkout, "new.txt", "VM edit\n", 0o600)
	if err := Diff(ctx, checkout, "", baseline, &diff, &log); err != nil || !strings.Contains(diff.String(), "+VM edit\n") {
		t.Fatalf("expected VM edit in patch: %v\n%s", err, &diff)
	}
}

func TestSnapshotRoundTripWithGuestUmask(t *testing.T) {
	// VM のワーカーの UMask は 0077。プロセス全体に効く設定なので、このテスト
	// 専用のサブプロセスでだけ変える。
	if os.Getenv("AVI_TEST_GUEST_UMASK") != "1" {
		cmd := exec.Command("sh", "-c", `umask 077 && exec "$@"`, "guest-test",
			os.Args[0], "-test.run=^TestSnapshotRoundTripWithGuestUmask$")
		cmd.Env = append(os.Environ(), "AVI_TEST_GUEST_UMASK=1")
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("guest umask test: %v\n%s", err, output)
		}
		return
	}
	f := newMirrorFixture(t)
	for name, mode := range map[string]os.FileMode{"script.sh": 0o755, "readme.txt": 0o644} {
		writeMirrorFile(t, f.repo, name, "original\n")
		if err := os.Chmod(filepath.Join(f.repo, name), mode); err != nil {
			t.Fatal(err)
		}
	}
	checkMode := func(name string, want os.FileMode) {
		t.Helper()
		info, err := os.Stat(filepath.Join(f.repo, name))
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != want {
			t.Errorf("%s: host mode %#o, want %#o", name, got, want)
		}
	}

	f.start()
	f.apply()
	checkMode("script.sh", 0o755)
	checkMode("readme.txt", 0o644)

	if err := os.Chmod(filepath.Join(f.vm, "script.sh"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.apply()
	checkMode("script.sh", 0o644)
}

func TestExtractSnapshotRejectsEscapes(t *testing.T) {
	for _, header := range []tar.Header{
		{Name: "../outside", Typeflag: tar.TypeReg},
		{Name: "/outside", Typeflag: tar.TypeReg},
		{Name: ".git/config", Typeflag: tar.TypeReg},
		{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "../outside"},
		{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "/outside"},
		{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "nested/../outside"},
		{Name: "hardlink", Typeflag: tar.TypeLink, Linkname: "some-file"},
	} {
		t.Run(header.Name+" -> "+header.Linkname, func(t *testing.T) {
			var data bytes.Buffer
			writer := tar.NewWriter(&data)
			if err := writer.WriteHeader(&header); err != nil {
				t.Fatal(err)
			}
			if err := writer.Close(); err != nil {
				t.Fatal(err)
			}
			if err := extractSnapshot(context.Background(), &data, t.TempDir()); err == nil {
				t.Fatalf("accepted unsafe archive entry %+v", header)
			}
		})
	}
}

// Avi が作業ツリーに残した一時ファイルと退避先はスナップショットに入れないが、
// 同じ接頭辞を持つ利用者のファイルは、Avi が付けない形式なら入れる。
func TestSnapshotOmitsOnlyAviScratchFiles(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	writeMirrorFile(t, dir, ".avi-sync-config", "settings\n")
	writeMirrorFile(t, dir, ".avi-sync-deadbeef", "tracked\n")
	writeMirrorFile(t, dir, ".avi-held-cafe/notes", "notes\n")
	writeMirrorFile(t, dir, ".avi-held-backup/notes", "notes\n")
	writeMirrorFile(t, dir, ".avi-sync-1234567", "staged\n")
	writeMirrorFile(t, dir, "sub/.avi-sync-0123456789abcdef0123456789abcdef", "staged link\n")
	writeMirrorFile(t, dir, ".avi-held-98765/version", "held\n")
	if _, err := gitOutput(ctx, dir, io.Discard, "init", "--quiet", "--template="); err != nil {
		t.Fatal(err)
	}
	if _, err := gitOutput(ctx, dir, io.Discard, "add", ".avi-sync-config", ".avi-sync-deadbeef"); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(t.TempDir(), "snapshot.tar")
	if err := Snapshot(ctx, dir, archive, io.Discard); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(archive)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var names []string
	r := tar.NewReader(f)
	for {
		h, err := r.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, h.Name)
	}
	want := []string{".avi-held-backup/notes", ".avi-held-cafe/notes", ".avi-sync-config", ".avi-sync-deadbeef"}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("snapshot entries %q, want %q", names, want)
	}
}

// onCallFrom は、function の中から ctx.Done() が初めて呼ばれたときに run を
// 実行する。exec.CommandContext は、コマンドを起動するときに Done() を呼ぶ。
type onCallFrom struct {
	context.Context
	function string
	run      func()
}

func (c *onCallFrom) Done() <-chan struct{} {
	if c.run != nil && calledFrom(c.function) {
		action := c.run
		c.run = nil
		action()
	}
	return c.Context.Done()
}

func calledFrom(function string) bool {
	pcs := make([]uintptr, 64)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs)])
	for {
		frame, more := frames.Next()
		if frame.Function == function {
			return true
		}
		if !more {
			return false
		}
	}
}

// 検証用のスナップショットを列挙し直している間に、収録したファイルが同じ名前で
// 保存し直されたら、名前が一致しても作り直し、保存後の版を収める。
func TestSnapshotWorktreeRechecksVersionsAfterFinalListing(t *testing.T) {
	f := newMirrorFixture(t)
	writeMirrorFile(t, f.repo, "settings.json", "old\n")
	f.start()
	saved := false
	ctx := &onCallFrom{Context: f.ctx, function: "avi/internal/gitjob.recheckVerificationSnapshot", run: func() {
		writeMirrorFile(t, f.repo, "settings.json", "saved during the listing\n")
		saved = true
	}}
	archive := filepath.Join(f.scratch, "verify.tar")
	if _, err := f.mirror.SnapshotWorktree(ctx, archive); err != nil || !saved {
		t.Fatalf("saved = %v, error = %v", saved, err)
	}
	r, err := os.Open(archive)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	archived := tar.NewReader(r)
	for {
		h, err := archived.Next()
		if err != nil {
			t.Fatalf("settings.json is missing from the snapshot: %v", err)
		}
		if h.Name != "settings.json" {
			continue
		}
		content, err := io.ReadAll(archived)
		if err != nil || string(content) != "saved during the listing\n" {
			t.Fatalf("snapshot has settings.json %q (%v), want the saved version", content, err)
		}
		return
	}
}
