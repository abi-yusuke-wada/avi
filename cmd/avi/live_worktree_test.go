package main

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"avi/internal/gitjob"
	"avi/internal/vmproto"
)

type worktreeTestGuest struct {
	archive string
	calls   int
	verify  func(string, string) (vmproto.Result, error)
}

func fixtureGit(t *testing.T, dir string, args ...string) []byte {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = slices.DeleteFunc(cmd.Environ(), func(v string) bool { return strings.HasPrefix(v, "GIT_") })
	cmd.Env = append(cmd.Env, "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return out
}

// gitTopLevel は、dir のリポジトリの最上位ディレクトリを、Git が返す形で返す。
func gitTopLevel(t *testing.T, dir string) string {
	t.Helper()
	return strings.TrimSpace(string(fixtureGit(t, dir, "rev-parse", "--show-toplevel")))
}

type deadlineTestGuest struct {
	worktreeTestGuest
	cancel context.CancelFunc
	check  func(context.Context) error
}

func (g deadlineTestGuest) Run(ctx context.Context, _ string) (vmproto.Result, error) {
	g.cancel()
	return vmproto.Result{ExitCode: -1}, ctx.Err()
}

func (g deadlineTestGuest) Snapshot(ctx context.Context, w io.WriteCloser) error {
	return errors.Join(g.check(ctx), w.Close())
}

func TestLiveWorktreePublishesAfterCommandBudgetEnds(t *testing.T) {
	commandCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	commandDeadline, _ := commandCtx.Deadline()
	stopSnapshot := errors.New("test snapshot received")
	g := deadlineTestGuest{cancel: cancel, check: func(ctx context.Context) error {
		deadline, ok := ctx.Deadline()
		if ctx.Err() != nil || !ok || !deadline.After(commandDeadline) {
			t.Fatalf("post-command publication needs its own bounded budget: %v, %v", deadline, ctx.Err())
		}
		return stopSnapshot
	}}
	w := liveWorktree{guest: g, mirror: &gitjob.Mirror{}, scratch: t.TempDir()}
	_, err := w.Run(commandCtx, "edit")
	if !errors.Is(err, context.Canceled) || !errors.Is(err, stopSnapshot) {
		t.Fatalf("expected command and publication results: %v", err)
	}
}

func TestLiveWorktreeReviewBeforeApproval(t *testing.T) {
	ctx := context.Background()
	host, scratch, out := t.TempDir(), t.TempDir(), t.TempDir()
	fixtureGit(t, host, "init", "--quiet", "--template=")
	const name = "config.nix"
	write := func(dir, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	checkHost := func(want string) {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(host, name))
		if err != nil || string(b) != want+"\n" {
			t.Fatalf("host file = %q, want %q (%v)", b, want, err)
		}
	}
	readReview := func(message string) (string, string) {
		t.Helper()
		files, err := filepath.Glob(filepath.Join(out, "review-*.diff"))
		if err != nil {
			t.Fatal(err)
		}
		for _, path := range files {
			if strings.Contains(message, path) {
				b, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				return path, string(b)
			}
		}
		t.Fatalf("no published review in tool message %q", message)
		return "", ""
	}

	write(host, "original")
	base := filepath.Join(scratch, "base.tar")
	if err := gitjob.Snapshot(ctx, host, base, io.Discard); err != nil {
		t.Fatal(err)
	}
	mirror, err := gitjob.NewMirror(ctx, host, base, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	// テストのリポジトリより上にある .envrc は見ない。
	mirror.DirenvSearchStop = filepath.Dir(gitTopLevel(t, host))
	vm := filepath.Join(scratch, "vm")
	if _, err := gitjob.RestoreSnapshot(ctx, base, vm, io.Discard); err != nil {
		t.Fatal(err)
	}
	write(vm, "proposed")
	if err := os.WriteFile(filepath.Join(vm, "other.nix"), []byte("VM addition\n"), 0600); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(scratch, "vm.tar")
	if err := gitjob.Snapshot(ctx, vm, archive, io.Discard); err != nil {
		t.Fatal(err)
	}
	w := liveWorktree{guest: &worktreeTestGuest{archive: archive}, mirror: mirror, scratch: scratch, out: filepath.Join(out, "missing")}
	if _, err := w.Run(ctx, "edit config"); err == nil || !strings.Contains(err.Error(), "create conflict review") {
		t.Fatalf("expected unavailable review directory, got %v", err)
	}
	// 書き込みに失敗した後で承認をやり直したら、先にレビューを見せる必要がある。
	w.out = out
	if _, err = w.Resolve(ctx, name, false, "unpublished"); err == nil {
		t.Fatal("accepted an unshown version")
	}
	first, content := readReview(err.Error())
	if !strings.Contains(content, "-original\n") || !strings.Contains(content, "+proposed\n") {
		t.Fatalf("unexpected review: %s", content)
	}
	checkHost("original")

	write(host, "editor save")
	other := filepath.Join(host, "other.nix")
	if err := os.WriteFile(other, []byte("host addition\n"), 0600); err != nil {
		t.Fatal(err)
	}
	result, err := w.Resolve(ctx, name, false, filepath.Base(first))
	if err == nil {
		t.Fatal("accepted a stale approval")
	}
	second, updated := readReview(result.Output)
	if first == second || !strings.Contains(updated, "-editor save\n") || !strings.Contains(updated, "+proposed\n") || !strings.Contains(updated, "-host addition\n") {
		t.Fatalf("expected a distinct review of the new host version: %s", updated)
	}
	checkHost("editor save")
	// 前の判断が届く前に、別のツールが新しい比較を公開する。どちらの選択も、
	// その新しい競合を消費してはならない。
	write(host, "newer editor save")
	if _, err = w.Verify(ctx, ""); err == nil {
		t.Fatal("expected the conflict check to report an updated review")
	}
	third, _ := readReview(err.Error())
	if third == second {
		t.Fatal("updated review reused an old filename")
	}
	for _, keepHost := range []bool{true, false} {
		if _, err := w.Resolve(ctx, name, keepHost, filepath.Base(second)); err == nil || !strings.Contains(err.Error(), third) {
			t.Fatalf("stale decision did not return the current review: %v", err)
		}
		checkHost("newer editor save")
	}
	result, err = w.Resolve(ctx, name, false, filepath.Base(third))
	if err != nil {
		t.Fatal(err)
	}
	remaining, _ := readReview(result.Output)
	checkHost("proposed")
	if _, err := w.Resolve(ctx, "other.nix", true, filepath.Base(remaining)); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(other); err != nil || string(b) != "host addition\n" {
		t.Fatalf("keep host: got %q, %v", b, err)
	}
}

func (g *worktreeTestGuest) Run(context.Context, string) (vmproto.Result, error) {
	g.calls++
	return vmproto.Result{ExitCode: 1, Output: "test failed after editing"}, nil
}

func (g worktreeTestGuest) Snapshot(_ context.Context, w io.WriteCloser) (err error) {
	defer func() { err = errors.Join(err, w.Close()) }()
	f, err := os.Open(g.archive)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = io.Copy(w, f)
	return err
}

func (g worktreeTestGuest) Verify(_ context.Context, archive, cmd string) (vmproto.Result, error) {
	return g.verify(archive, cmd)
}

// Import は、VM のスナップショットが固定なので、送られたパスをすべて、VM 側も
// 変えていたものとして書き込まない。
func (g worktreeTestGuest) Import(_ context.Context, _ string, entries int) (vmproto.ImportResult, error) {
	refused := make([]bool, entries)
	for i := range refused {
		refused[i] = true
	}
	return vmproto.ImportResult{Refused: refused}, nil
}

// Claude がテストを書く間に、エディターが本体のファイルを変える。テストは
// すぐに現れ、検証はエディターの版を使わなければならない。
func TestLiveWorktreePublishesThenVerifiesCombinedFiles(t *testing.T) {
	ctx := context.Background()
	root, tmp := t.TempDir(), t.TempDir()
	scratch, out := filepath.Join(root, "scratch"), filepath.Join(root, "output")
	for _, dir := range []string{scratch, out} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	write := func(dir, name, data string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("GIT_DIR", filepath.Join(tmp, "caller.git"))
	t.Setenv("GIT_INDEX_FILE", filepath.Join(tmp, "caller.index"))
	fixtureGit(t, root, "init", "--quiet", "--template=")
	write(root, "production", "initial name")
	write(out, "commands.log", "session output")
	base := filepath.Join(scratch, "baseline.tar")
	if err := gitjob.Snapshot(ctx, root, base, io.Discard, scratch, out); err != nil {
		t.Fatal(err)
	}
	mirror, err := gitjob.NewMirror(ctx, root, base, io.Discard, scratch, out)
	if err != nil {
		t.Fatal(err)
	}
	// テストのリポジトリより上にある .envrc は見ない。
	mirror.DirenvSearchStop = filepath.Dir(gitTopLevel(t, root))
	vm := filepath.Join(tmp, "vm")
	if _, err := gitjob.RestoreSnapshot(ctx, base, vm, io.Discard); err != nil {
		t.Fatal(err)
	}
	write(vm, "test", "VM test")
	write(root, "production", "name edited in VS Code")
	after := filepath.Join(tmp, "vm.tar")
	if err := gitjob.Snapshot(ctx, vm, after, io.Discard); err != nil {
		t.Fatal(err)
	}
	guest := &worktreeTestGuest{archive: after, verify: func(archive, cmd string) (vmproto.Result, error) {
		t.Helper()
		if cmd != "make test" {
			t.Fatalf("unexpected command %q", cmd)
		}
		f, err := os.Open(archive)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		files := map[string]string{}
		reader := tar.NewReader(f)
		for {
			header, err := reader.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			data, err := io.ReadAll(reader)
			if err != nil {
				t.Fatal(err)
			}
			files[header.Name] = string(data)
		}
		if len(files) != 2 || files["test"] != "VM test" || files["production"] != "name edited in VS Code" {
			t.Fatalf("unexpected verification contents: %v", files)
		}
		return vmproto.Result{ExitCode: 2, Output: "old name missing"}, nil
	}}
	w := liveWorktree{guest: guest, mirror: mirror, scratch: scratch, out: out}
	if result, err := w.Run(ctx, "edit then test"); err != nil || result.ExitCode != 1 {
		t.Fatalf("run: %+v, %v", result, err)
	}
	if data, err := os.ReadFile(filepath.Join(root, "test")); err != nil || string(data) != "VM test" {
		t.Fatalf("published test: %q, %v", data, err)
	}
	if result, err := w.Verify(ctx, "make test"); err != nil || result.ExitCode != 2 || result.Output != "old name missing" {
		t.Fatalf("verify: %+v, %v", result, err)
	}

	write(vm, "production", "second VM edit")
	guest.archive = filepath.Join(tmp, "overlap.tar")
	if err := gitjob.Snapshot(ctx, vm, guest.archive, io.Discard); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Run(ctx, "edit production"); err == nil || !strings.Contains(err.Error(), "worktree: edited, VM: edited") {
		t.Fatalf("expected both sides of conflict: %v", err)
	}
	if _, err := w.Run(ctx, "next edit"); err == nil || guest.calls != 2 {
		t.Fatalf("VM continued while waiting for a decision: %d runs, %v", guest.calls, err)
	}
	if _, err := w.Resolve(ctx, "production", true, w.reviewID); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Run(ctx, "continue in the same VM"); err != nil || guest.calls != 3 {
		t.Fatalf("resume: %d runs, %v", guest.calls, err)
	}
	if data, err := os.ReadFile(filepath.Join(root, "production")); err != nil || string(data) != "name edited in VS Code" {
		t.Fatalf("host version after resuming: %q, %v", data, err)
	}
	guest.verify = func(string, string) (vmproto.Result, error) {
		write(root, "production", "another save during tests")
		return vmproto.Result{Output: "passed"}, nil
	}
	if result, err := w.Verify(ctx, "make test"); err == nil || !strings.Contains(err.Error(), "changed during verification") || result.Output != "passed" {
		t.Fatalf("stale test result: %+v, %v", result, err)
	}
	if copies, err := filepath.Glob(filepath.Join(out, "guest-*.tar")); err != nil || len(copies) != 0 {
		t.Fatalf("unexpected recovery snapshots after completed verification: %v, %v", copies, err)
	}
	guest.verify = func(string, string) (vmproto.Result, error) {
		return vmproto.Result{}, vmproto.ErrConnectionBroken
	}
	_, err = w.Verify(ctx, "make test")
	copies, globErr := filepath.Glob(filepath.Join(out, "guest-*.tar"))
	if !errors.Is(err, vmproto.ErrConnectionBroken) || globErr != nil || len(copies) != 1 || !strings.Contains(err.Error(), copies[0]) {
		t.Fatalf("missing recovery snapshot after disconnect: %v, %v, %v", copies, err, globErr)
	}
	want, wantErr := fileDigest(ctx, guest.archive)
	got, gotErr := fileDigest(ctx, copies[0])
	if wantErr != nil || gotErr != nil || want != got {
		t.Fatalf("recovery snapshot differs from the live VM: %v, %v", wantErr, gotErr)
	}

	// 2 つめのゲストのコマンドが、"test" を公開した後で無視規則を変える。検証の
	// アップロードとテスト後の比較のどちらも、それを残さなければならない。
	write(vm, ".gitignore", "test\nprivate-cache\n")
	guest.archive = filepath.Join(tmp, "ignore.tar")
	if _, err := gitjob.SnapshotKeeping(ctx, vm, guest.archive, "HEAD", io.Discard, []string{"test"}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Run(ctx, "ignore the published test"); err != nil {
		t.Fatal(err)
	}
	write(root, "private-cache", "local cache")
	guest.verify = func(archive, command string) (vmproto.Result, error) {
		checkout := filepath.Join(tmp, "verification")
		if _, err := gitjob.RestoreSnapshot(ctx, archive, checkout, io.Discard); err != nil {
			t.Fatal(err)
		}
		if data, err := os.ReadFile(filepath.Join(checkout, "test")); err != nil || string(data) != "VM test" {
			t.Fatalf("published ignored file in verification: %q, %v", data, err)
		}
		if _, err := os.Stat(filepath.Join(checkout, "private-cache")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("unpublished ignored file in verification: %v", err)
		}
		return vmproto.Result{Output: "passed"}, nil
	}
	if _, err := w.Verify(ctx, "make test"); err != nil {
		t.Fatalf("unchanged published input differs on recheck: %v", err)
	}
	guest.verify = func(string, string) (vmproto.Result, error) {
		write(root, "test", "editor saved during verification")
		return vmproto.Result{Output: "passed"}, nil
	}
	if _, err := w.Verify(ctx, "make test"); err == nil || !strings.Contains(err.Error(), "changed during verification") {
		t.Fatalf("missed change to published ignored file: %v", err)
	}
	if data := fixtureGit(t, root, "ls-files"); len(data) != 0 {
		t.Fatalf("verification changed the host index: %q", data)
	}
}

// 終了時の反映で VM の版を反映しきれなければ、その版を含むスナップショットを成果物に
// 残す。changes.patch の後に VM のプロセスが変えた版は、ほかに残らない。
func TestLiveWorktreeFinalPublicationKeepsUnreflectedVersions(t *testing.T) {
	ctx := context.Background()
	host, scratch, out := t.TempDir(), t.TempDir(), t.TempDir()
	fixtureGit(t, host, "init", "--quiet", "--template=")
	write := func(dir, name, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(host, "data.bin", "base\x00")
	write(host, "plain", "base")
	base := filepath.Join(scratch, "base.tar")
	if err := gitjob.Snapshot(ctx, host, base, io.Discard); err != nil {
		t.Fatal(err)
	}
	mirror, err := gitjob.NewMirror(ctx, host, base, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	mirror.DirenvSearchStop = filepath.Dir(gitTopLevel(t, host))
	vm := filepath.Join(scratch, "vm")
	if _, err := gitjob.RestoreSnapshot(ctx, base, vm, io.Discard); err != nil {
		t.Fatal(err)
	}
	guest := &worktreeTestGuest{archive: filepath.Join(scratch, "unchanged.tar")}
	if err := gitjob.Snapshot(ctx, vm, guest.archive, io.Discard); err != nil {
		t.Fatal(err)
	}
	w := liveWorktree{guest: guest, mirror: mirror, scratch: scratch, out: out}
	if captured, _, err := w.publishFinal(ctx); err != nil || !captured {
		t.Fatalf("complete publication: captured %v, %v", captured, err)
	}
	if kept, err := filepath.Glob(filepath.Join(out, "guest-*.tar")); err != nil || len(kept) != 0 {
		t.Fatalf("kept a snapshot after a complete publication: %v, %v", kept, err)
	}

	// 手元でも編集したバイナリを、VM のプロセスがパッチの後に書き換えた。
	write(host, "data.bin", "host\x00")
	write(vm, "data.bin", "later VM\x00")
	write(vm, "plain", "VM")
	guest.archive = filepath.Join(scratch, "conflict.tar")
	if err := gitjob.Snapshot(ctx, vm, guest.archive, io.Discard); err != nil {
		t.Fatal(err)
	}
	captured, _, err := w.publishFinal(ctx)
	kept, globErr := filepath.Glob(filepath.Join(out, "guest-*.tar"))
	if !captured || err == nil || globErr != nil || len(kept) != 1 || !strings.Contains(err.Error(), kept[0]) || !strings.Contains(err.Error(), "data.bin") {
		t.Fatalf("expected the conflict and the kept snapshot: %v, %v, %v", err, kept, globErr)
	}
	want, wantErr := fileDigest(ctx, guest.archive)
	got, gotErr := fileDigest(ctx, kept[0])
	if wantErr != nil || gotErr != nil || want != got {
		t.Fatalf("kept snapshot differs from the VM: %v, %v", wantErr, gotErr)
	}
	if data, err := os.ReadFile(filepath.Join(host, "plain")); err != nil || string(data) != "VM" {
		t.Fatalf("nonconflicting VM edit: %q, %v", data, err)
	}

	// 最後のスナップショットを取れなければ、呼び出し側に VM のディスクを残させる。
	guest.archive = filepath.Join(scratch, "missing.tar")
	if captured, _, err := w.publishFinal(ctx); captured || err == nil {
		t.Fatalf("failed final snapshot: captured %v, %v", captured, err)
	}
}

// VM の中の入れ子のリポジトリは反映せず、ほかの編集は反映して、Claude に伝える。
// 終了時には、その中身が VM のディスクにしかないので、呼び出し側に残させる。
func TestLiveWorktreeReportsVMNestedRepository(t *testing.T) {
	ctx := context.Background()
	host, scratch, out := t.TempDir(), t.TempDir(), t.TempDir()
	fixtureGit(t, host, "init", "--quiet", "--template=")
	if err := os.WriteFile(filepath.Join(host, "plain"), []byte("base"), 0600); err != nil {
		t.Fatal(err)
	}
	base := filepath.Join(scratch, "base.tar")
	if err := gitjob.Snapshot(ctx, host, base, io.Discard); err != nil {
		t.Fatal(err)
	}
	mirror, err := gitjob.NewMirror(ctx, host, base, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	mirror.DirenvSearchStop = filepath.Dir(gitTopLevel(t, host))
	vm := filepath.Join(scratch, "vm")
	baseline, err := gitjob.RestoreSnapshot(ctx, base, vm, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vm, "plain"), []byte("VM"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(vm, "clone"), 0700); err != nil {
		t.Fatal(err)
	}
	fixtureGit(t, filepath.Join(vm, "clone"), "init", "--quiet", "--template=")
	guest := &worktreeTestGuest{archive: filepath.Join(scratch, "nested.tar")}
	if _, err := gitjob.SnapshotKeeping(ctx, vm, guest.archive, baseline, io.Discard, nil); err != nil {
		t.Fatal(err)
	}
	w := liveWorktree{guest: guest, mirror: mirror, scratch: scratch, out: out}
	result, err := w.Run(ctx, "edit")
	if err != nil || !strings.Contains(result.Output, `Avi did not reflect "clone"`) {
		t.Fatalf("result = %#v, error = %v", result, err)
	}
	if data, err := os.ReadFile(filepath.Join(host, "plain")); err != nil || string(data) != "VM" {
		t.Fatalf("VM edit beside the nested repository: %q, %v", data, err)
	}
	if captured, _, err := w.publishFinal(ctx); captured || err == nil || !strings.Contains(err.Error(), `"clone"`) {
		t.Fatalf("final publication with a nested repository: captured %v, %v", captured, err)
	}
}

// ホストが同期から外したパス（作業ツリーの中のセッションの保存先など）に VM が
// 作ったファイルは反映せず、コマンドの結果に知らせる。反映の失敗にはしない。
// 終了時には、その版を含むスナップショットを残す。
func TestLiveWorktreeReportsVMFilesUnderExcludedPaths(t *testing.T) {
	ctx := context.Background()
	host, scratch, out := t.TempDir(), t.TempDir(), t.TempDir()
	fixtureGit(t, host, "init", "--quiet", "--template=")
	reserved := filepath.Join(host, "session")
	if err := os.Mkdir(reserved, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(host, "plain"), []byte("base"), 0600); err != nil {
		t.Fatal(err)
	}
	base := filepath.Join(scratch, "base.tar")
	if err := gitjob.Snapshot(ctx, host, base, io.Discard, reserved); err != nil {
		t.Fatal(err)
	}
	mirror, err := gitjob.NewMirror(ctx, host, base, io.Discard, reserved)
	if err != nil {
		t.Fatal(err)
	}
	mirror.DirenvSearchStop = filepath.Dir(gitTopLevel(t, host))
	vm := filepath.Join(scratch, "vm")
	if _, err := gitjob.RestoreSnapshot(ctx, base, vm, io.Discard); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{"plain": "VM", "session/made-by-vm": "VM only"} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(vm, name)), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(vm, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	guest := &worktreeTestGuest{archive: filepath.Join(scratch, "excluded.tar")}
	if err := gitjob.Snapshot(ctx, vm, guest.archive, io.Discard); err != nil {
		t.Fatal(err)
	}
	w := liveWorktree{guest: guest, mirror: mirror, scratch: scratch, out: out}
	result, err := w.Run(ctx, "edit")
	if err != nil || !strings.Contains(result.Output, `Note: Avi did not reflect the VM version of "session/made-by-vm"`) {
		t.Fatalf("result = %#v, error = %v", result, err)
	}
	if data, err := os.ReadFile(filepath.Join(host, "plain")); err != nil || string(data) != "VM" {
		t.Fatalf("VM edit beside the excluded path: %q, %v", data, err)
	}
	if _, err := os.Lstat(filepath.Join(reserved, "made-by-vm")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("VM file reached the session directory: %v", err)
	}
	captured, _, err := w.publishFinal(ctx)
	kept, globErr := filepath.Glob(filepath.Join(out, "guest-*.tar"))
	if !captured || err == nil || !strings.Contains(err.Error(), `"session/made-by-vm"`) || globErr != nil || len(kept) != 1 || !strings.Contains(err.Error(), kept[0]) {
		t.Fatalf("final publication: captured %v, kept %v (%v), %v", captured, kept, globErr, err)
	}
}

// 共有したファイルの親がホストで入れ子のリポジトリになると、その中は検証用の
// チェックアウトに送らない。検証の結果に、そのファイルを含まないことを示す。
func TestLiveWorktreeReportsPathsOmittedFromVerification(t *testing.T) {
	ctx := context.Background()
	host, scratch, out := t.TempDir(), t.TempDir(), t.TempDir()
	fixtureGit(t, host, "init", "--quiet", "--template=")
	for _, name := range []string{"plain", "module/note"} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(host, name)), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(host, name), []byte("base"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	base := filepath.Join(scratch, "base.tar")
	if err := gitjob.Snapshot(ctx, host, base, io.Discard); err != nil {
		t.Fatal(err)
	}
	mirror, err := gitjob.NewMirror(ctx, host, base, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	mirror.DirenvSearchStop = filepath.Dir(gitTopLevel(t, host))
	fixtureGit(t, filepath.Join(host, "module"), "init", "--quiet", "--template=")
	var tested []string
	guest := &worktreeTestGuest{archive: base, verify: func(archive, _ string) (vmproto.Result, error) {
		f, err := os.Open(archive)
		if err != nil {
			return vmproto.Result{}, err
		}
		defer f.Close()
		r := tar.NewReader(f)
		for {
			h, err := r.Next()
			if errors.Is(err, io.EOF) {
				return vmproto.Result{Output: "tests passed"}, nil
			}
			if err != nil {
				return vmproto.Result{}, err
			}
			tested = append(tested, h.Name)
		}
	}}
	w := liveWorktree{guest: guest, mirror: mirror, scratch: scratch, out: out}
	result, err := w.Verify(ctx, "make test")
	if err != nil || !strings.Contains(result.Output, `The verification checkout omits "module"`) || !slices.Equal(tested, []string{"plain"}) {
		t.Fatalf("tested %q, result = %#v, error = %v", tested, result, err)
	}
}

// 反映した後でツールが止まっても、反映できたうえで知らせることは結果に含める。
// 検証の準備の失敗、競合を残したままのコマンド、古いレビュー ID の判断が対象。
func TestLiveWorktreeKeepsNoticesWhenStopped(t *testing.T) {
	ctx := context.Background()
	host, scratch, out := t.TempDir(), t.TempDir(), t.TempDir()
	fixtureGit(t, host, "init", "--quiet", "--template=")
	reserved := filepath.Join(host, "session")
	if err := os.Mkdir(reserved, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(host, "plain"), []byte("base"), 0600); err != nil {
		t.Fatal(err)
	}
	base := filepath.Join(scratch, "base.tar")
	if err := gitjob.Snapshot(ctx, host, base, io.Discard, reserved); err != nil {
		t.Fatal(err)
	}
	mirror, err := gitjob.NewMirror(ctx, host, base, io.Discard, reserved)
	if err != nil {
		t.Fatal(err)
	}
	mirror.DirenvSearchStop = filepath.Dir(gitTopLevel(t, host))
	vm := filepath.Join(scratch, "vm")
	if _, err := gitjob.RestoreSnapshot(ctx, base, vm, io.Discard); err != nil {
		t.Fatal(err)
	}
	guestVersion := func(name, plain string) string {
		t.Helper()
		for path, content := range map[string]string{"plain": plain, "session/made-by-vm": "VM only"} {
			if err := os.MkdirAll(filepath.Dir(filepath.Join(vm, path)), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(vm, path), []byte(content), 0600); err != nil {
				t.Fatal(err)
			}
		}
		archive := filepath.Join(scratch, name)
		if err := gitjob.Snapshot(ctx, vm, archive, io.Discard); err != nil {
			t.Fatal(err)
		}
		return archive
	}
	const note = `Note: Avi did not reflect the VM version of "session/made-by-vm"`
	guest := &worktreeTestGuest{archive: guestVersion("first.tar", "VM")}
	w := liveWorktree{guest: guest, mirror: mirror, scratch: filepath.Join(scratch, "missing"), out: out}
	result, err := w.Verify(ctx, "make test")
	if err == nil || !strings.Contains(result.Output, note) {
		t.Fatalf("verification that could not start: result = %#v, error = %v", result, err)
	}
	if data, err := os.ReadFile(filepath.Join(host, "plain")); err != nil || string(data) != "VM" {
		t.Fatalf("VM edit before the failed verification: %q, %v", data, err)
	}
	w.scratch = scratch
	if err := os.WriteFile(filepath.Join(host, "plain"), []byte("host"), 0600); err != nil {
		t.Fatal(err)
	}
	guest.archive = guestVersion("second.tar", "VM again")
	if _, err := w.Run(ctx, "edit"); err == nil {
		t.Fatal("the conflicting edit was not reported")
	}
	calls := guest.calls
	result, err = w.Run(ctx, "next")
	if err == nil || guest.calls != calls || !strings.Contains(result.Output, note) {
		t.Fatalf("command held by the conflict: calls %d, result = %#v, error = %v", guest.calls-calls, result, err)
	}
	result, err = w.Resolve(ctx, "plain", true, "review-stale.diff")
	if err == nil || !strings.Contains(err.Error(), "does not match the current review") || !strings.Contains(result.Output, note) {
		t.Fatalf("decision for a stale review: result = %#v, error = %v", result, err)
	}
}

func TestFileDigestHonorsCancellation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "archive")
	if err := os.WriteFile(path, []byte("archive contents"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := fileDigest(ctx, path); !errors.Is(err, context.Canceled) {
		t.Fatalf("digest returned %v after cancellation", err)
	}
}

// checkoutTestGuest は、本物のチェックアウトを VM の作業ツリーとして使う。
type checkoutTestGuest struct {
	vm, baseline string
	run          func(vm string) vmproto.Result
}

func (g *checkoutTestGuest) Run(context.Context, string) (vmproto.Result, error) {
	return g.run(g.vm), nil
}

func (g *checkoutTestGuest) Snapshot(ctx context.Context, w io.WriteCloser) (err error) {
	defer func() { err = errors.Join(err, w.Close()) }()
	archive := filepath.Join(filepath.Dir(g.vm), "snapshot.tar")
	defer os.Remove(archive)
	if err := gitjob.Snapshot(ctx, g.vm, archive, io.Discard); err != nil {
		return err
	}
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = io.Copy(w, f)
	return err
}

func (g *checkoutTestGuest) Verify(context.Context, string, string) (vmproto.Result, error) {
	return vmproto.Result{}, errors.New("not used")
}

func (g *checkoutTestGuest) Import(ctx context.Context, archive string, _ int) (vmproto.ImportResult, error) {
	result, err := gitjob.ImportHostChanges(ctx, g.vm, g.baseline, archive, gitjob.ImportOptions{}, io.Discard)
	if err != nil {
		return vmproto.ImportResult{}, err
	}
	g.baseline = result.Baseline
	return vmproto.ImportResult{Refused: result.Refused, Staged: result.Staged, Patch: result.Patch}, nil
}

// unrestoredTestGuest は、最初の取り込みに失敗し、書き換えた VM の版を戻せな
// かったと応答する。後の取り込みは、すべてを書き込まない。
type unrestoredTestGuest struct {
	worktreeTestGuest
	imports int
}

func (g *unrestoredTestGuest) Import(ctx context.Context, archive string, entries int) (vmproto.ImportResult, error) {
	g.imports++
	if g.imports == 1 {
		return vmproto.ImportResult{}, errors.Join(vmproto.ErrImportNotRestored, errors.New("guest import: restoring the VM versions failed"))
	}
	return g.worktreeTestGuest.Import(ctx, archive, entries)
}

// 取り込みに失敗した VM が版を戻せなかったら、終了時に VM のディスクを残す。
func TestLiveWorktreeKeepsDiskWhenImportIsNotRestored(t *testing.T) {
	ctx := context.Background()
	host, scratch, out := t.TempDir(), t.TempDir(), t.TempDir()
	fixtureGit(t, host, "init", "--quiet", "--template=")
	if err := os.WriteFile(filepath.Join(host, "a.txt"), []byte("base\n"), 0600); err != nil {
		t.Fatal(err)
	}
	base := filepath.Join(scratch, "base.tar")
	if err := gitjob.Snapshot(ctx, host, base, io.Discard); err != nil {
		t.Fatal(err)
	}
	mirror, err := gitjob.NewMirror(ctx, host, base, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	mirror.DirenvSearchStop = filepath.Dir(gitTopLevel(t, host))
	if err := os.WriteFile(filepath.Join(host, "a.txt"), []byte("host\n"), 0600); err != nil {
		t.Fatal(err)
	}
	guest := &unrestoredTestGuest{}
	w := liveWorktree{guest: guest, mirror: mirror, scratch: scratch, out: out}
	// 食い違ったままの VM では、このコマンドも後のコマンドも実行しない。
	result, err := w.Run(ctx, "first")
	if !errors.Is(err, errImportNotRestored) || !w.keepDisk || !strings.Contains(result.Output, "remain only on the VM disk") {
		t.Fatalf("keep disk %v, output %q, %v", w.keepDisk, result.Output, err)
	}
	if _, err := w.Run(ctx, "second"); !errors.Is(err, errImportNotRestored) || guest.calls != 0 || guest.imports != 1 {
		t.Fatalf("later command: %v, ran %d commands and %d imports", err, guest.calls, guest.imports)
	}
	// 検証と競合の解決も断る。
	guest.verify = func(string, string) (vmproto.Result, error) {
		t.Fatal("verified after the VM could not restore its files")
		return vmproto.Result{}, nil
	}
	if _, err := w.Verify(ctx, "true"); !errors.Is(err, errImportNotRestored) {
		t.Fatalf("verify: %v", err)
	}
	if _, err := w.Resolve(ctx, "a.txt", true, "review"); !errors.Is(err, errImportNotRestored) {
		t.Fatalf("resolve: %v", err)
	}
	// 終了時も、VM の作業ツリーを手元へ反映しない。
	vm := t.TempDir()
	fixtureGit(t, vm, "init", "--quiet", "--template=")
	if err := os.WriteFile(filepath.Join(vm, "a.txt"), []byte("base\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vm, "vm-only.txt"), []byte("VM\n"), 0600); err != nil {
		t.Fatal(err)
	}
	guest.archive = filepath.Join(t.TempDir(), "vm.tar")
	if err := gitjob.Snapshot(ctx, vm, guest.archive, io.Discard); err != nil {
		t.Fatal(err)
	}
	if captured, _, err := w.publishFinal(ctx); captured || err == nil || !strings.Contains(err.Error(), "did not reflect") {
		t.Fatalf("publish final: captured %v, %v", captured, err)
	}
	if _, err := os.Lstat(filepath.Join(host, "vm-only.txt")); !os.IsNotExist(err) {
		t.Fatalf("reflected the VM worktree: %v", err)
	}
}

// VM でステージした変更のために取り込まなかったパスは、ほかの理由と分けて伝える。
func TestImportNoteSeparatesStagedPaths(t *testing.T) {
	changes := []gitjob.HostChange{{Path: "a", Change: "edited"}, {Path: "b", Change: "edited"}, {Path: "c", Change: "added"}}
	note := importNote(changes, vmproto.ImportResult{Refused: []bool{false, true, true}, Staged: []bool{false, false, true}})
	staged := strings.Index(note, "staged changes")
	if staged < 0 || !strings.Contains(note[staged-60:], `"c"`) || !strings.Contains(note, `to "b": the VM changed`) || !strings.Contains(note, `"a" (edited)`) || !strings.Contains(note[staged:], "reports a conflict") {
		t.Fatalf("note: %s", note)
	}
}

// コマンドの前に、手元だけで変えたファイルを VM に取り込み、コマンドはその版を
// 見る。VM 側も変えていたファイルは取り込まず、コマンドの後に競合として示す。
// 利用者が手元の版を選んだら、次のコマンドの前に VM にもその版を取り込む。
func TestLiveWorktreeImportsHostChangesBeforeCommand(t *testing.T) {
	ctx := context.Background()
	host, scratch, out := t.TempDir(), t.TempDir(), t.TempDir()
	fixtureGit(t, host, "init", "--quiet", "--template=")
	write := func(root, name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	read := func(root, name string) string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	write(host, "a.txt", "base\n")
	write(host, "b.txt", "base\n")
	base := filepath.Join(scratch, "base.tar")
	if err := gitjob.Snapshot(ctx, host, base, io.Discard); err != nil {
		t.Fatal(err)
	}
	mirror, err := gitjob.NewMirror(ctx, host, base, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	mirror.DirenvSearchStop = filepath.Dir(gitTopLevel(t, host))
	vm := filepath.Join(t.TempDir(), "vm")
	baseline, err := gitjob.RestoreSnapshot(ctx, base, vm, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	var seen string
	guest := &checkoutTestGuest{vm: vm, baseline: baseline, run: func(vm string) vmproto.Result {
		seen = read(vm, "a.txt")
		write(vm, "c.txt", "VM\n")
		return vmproto.Result{Output: "ran\n"}
	}}
	w := liveWorktree{guest: guest, mirror: mirror, scratch: scratch, out: out}

	write(host, "a.txt", "host\n")
	write(host, "b.txt", "host\n")
	write(vm, "b.txt", "VM\n")
	result, err := w.Run(ctx, "edit")
	if seen != "host\n" {
		t.Fatalf("the command saw %q, not the host version", seen)
	}
	if err == nil || !strings.Contains(err.Error(), `Worktree conflict in "b.txt"`) {
		t.Fatalf("conflict on the path changed on both sides: %v", err)
	}
	if !strings.Contains(result.Output, `imported the user's host changes into the VM and committed them in the VM repository: "a.txt" (edited)`) ||
		!strings.Contains(result.Output, `did not import the user's host changes to "b.txt"`) {
		t.Fatalf("output = %q", result.Output)
	}
	if read(host, "a.txt") != "host\n" || read(host, "b.txt") != "host\n" || read(host, "c.txt") != "VM\n" {
		t.Fatalf("host worktree: a %q, b %q, c %q", read(host, "a.txt"), read(host, "b.txt"), read(host, "c.txt"))
	}
	if patch := read(out, "host-imports.patch"); !strings.Contains(patch, "diff --git a/a.txt b/a.txt") || !strings.Contains(patch, "+host") || strings.Contains(patch, "b.txt") {
		t.Fatalf("host-imports.patch:\n%s", patch)
	}

	if _, err := w.Resolve(ctx, "b.txt", true, w.reviewID); err != nil {
		t.Fatal(err)
	}
	guest.run = func(vm string) vmproto.Result {
		seen = read(vm, "b.txt")
		return vmproto.Result{}
	}
	result, err = w.Run(ctx, "next")
	if err != nil || !strings.Contains(result.Output, `"b.txt" (edited)`) || seen != "host\n" {
		t.Fatalf("after keeping the host version: the command saw %q in b.txt, output %q, %v", seen, result.Output, err)
	}
}

// host-imports.patch に書けなかった差分は、次の機会に書き直す。HEAD に記録
// できなかったときは、コミットしたとは伝えない。
func TestLiveWorktreeRetriesUnsavedImportPatch(t *testing.T) {
	ctx := context.Background()
	host, scratch, out := t.TempDir(), t.TempDir(), t.TempDir()
	fixtureGit(t, host, "init", "--quiet", "--template=")
	if err := os.WriteFile(filepath.Join(host, "a.txt"), []byte("base\n"), 0600); err != nil {
		t.Fatal(err)
	}
	base := filepath.Join(scratch, "base.tar")
	if err := gitjob.Snapshot(ctx, host, base, io.Discard); err != nil {
		t.Fatal(err)
	}
	mirror, err := gitjob.NewMirror(ctx, host, base, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	mirror.DirenvSearchStop = filepath.Dir(gitTopLevel(t, host))
	vm := filepath.Join(t.TempDir(), "vm")
	baseline, err := gitjob.RestoreSnapshot(ctx, base, vm, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	guest := &checkoutTestGuest{vm: vm, baseline: baseline, run: func(string) vmproto.Result { return vmproto.Result{} }}
	w := liveWorktree{guest: guest, mirror: mirror, scratch: scratch, out: out}
	// 書き込み先の空きがない。
	patchPath := filepath.Join(out, "host-imports.patch")
	if err := os.Symlink("/dev/full", patchPath); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(host, "a.txt"), []byte("host\n"), 0600); err != nil {
		t.Fatal(err)
	}
	result, err := w.Run(ctx, "first")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`committed them in the VM repository: "a.txt" (edited)`, "could not record the imported host changes in host-imports.patch"} {
		if !strings.Contains(result.Output, want) {
			t.Fatalf("output lacks %q: %q", want, result.Output)
		}
	}
	if err := os.Remove(patchPath); err != nil {
		t.Fatal(err)
	}
	if result, err := w.Run(ctx, "second"); err != nil || strings.Contains(result.Output, "host-imports.patch") {
		t.Fatalf("second run: %q, %v", result.Output, err)
	}
	saved, err := os.ReadFile(patchPath)
	if err != nil || !strings.Contains(string(saved), "+host") {
		t.Fatalf("host-imports.patch: %q, %v", saved, err)
	}
	// 失敗した書き込みが残したバイトは、次に書く前に切り詰める。同じ差分を
	// 二重に書かない。
	w.unsavedImports = []byte("pending\n")
	if err := os.WriteFile(patchPath, append(slices.Clip(saved), "pending\npart"...), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := w.flushImports(); err != nil {
		t.Fatal(err)
	}
	if patch, err := os.ReadFile(patchPath); err != nil || string(patch) != string(saved)+"pending\n" {
		t.Fatalf("host-imports.patch after retry: %q, %v", patch, err)
	}
	// 手元の変更を調べられなくても、書けていない差分は書き直す。
	w.unsavedImports = []byte("later\n")
	w.scratch = filepath.Join(scratch, "missing")
	if note := w.importHost(ctx); !strings.Contains(note, "could not check the host worktree") {
		t.Fatalf("import without a scratch directory: %q", note)
	}
	if patch, err := os.ReadFile(patchPath); err != nil || string(patch) != string(saved)+"pending\nlater\n" {
		t.Fatalf("host-imports.patch after a failed host check: %q, %v", patch, err)
	}
}

// 取り込んだパスは、Claude が読み直せるよう、多くても省略しない。
func TestImportNoteListsEveryImportedPath(t *testing.T) {
	var changes []gitjob.HostChange
	for i := range 12 {
		changes = append(changes, gitjob.HostChange{Path: fmt.Sprintf("file-%02d", i), Change: "edited"})
	}
	note := importNote(changes, vmproto.ImportResult{Refused: make([]bool, len(changes))})
	for _, c := range changes {
		if !strings.Contains(note, strconv.Quote(c.Path)) {
			t.Fatalf("note lacks %q: %s", c.Path, note)
		}
	}
	if strings.Contains(note, "more") {
		t.Fatalf("note shortens the list: %s", note)
	}
}

// slowImportTestGuest は、期限が来るまで取り込みを終えない。
type slowImportTestGuest struct {
	worktreeTestGuest
	ran bool
}

func (g *slowImportTestGuest) Import(ctx context.Context, _ string, _ int) (vmproto.ImportResult, error) {
	<-ctx.Done()
	return vmproto.ImportResult{}, ctx.Err()
}

func (g *slowImportTestGuest) Run(ctx context.Context, _ string) (vmproto.Result, error) {
	g.ran = ctx.Err() == nil
	return vmproto.Result{}, ctx.Err()
}

// 取り込みが終わらなくても、コマンドを実行する時間を残す。
func TestLiveWorktreeLeavesTimeForCommandAfterSlowImport(t *testing.T) {
	ctx := context.Background()
	host, scratch, out := t.TempDir(), t.TempDir(), t.TempDir()
	fixtureGit(t, host, "init", "--quiet", "--template=")
	if err := os.WriteFile(filepath.Join(host, "a.txt"), []byte("base\n"), 0600); err != nil {
		t.Fatal(err)
	}
	base := filepath.Join(scratch, "base.tar")
	if err := gitjob.Snapshot(ctx, host, base, io.Discard); err != nil {
		t.Fatal(err)
	}
	mirror, err := gitjob.NewMirror(ctx, host, base, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	mirror.DirenvSearchStop = filepath.Dir(gitTopLevel(t, host))
	if err := os.WriteFile(filepath.Join(host, "a.txt"), []byte("host\n"), 0600); err != nil {
		t.Fatal(err)
	}
	guest := &slowImportTestGuest{worktreeTestGuest: worktreeTestGuest{archive: base}}
	w := liveWorktree{guest: guest, mirror: mirror, scratch: scratch, out: out}
	runCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	result, _ := w.Run(runCtx, "true")
	if !guest.ran || !strings.Contains(result.Output, "could not import") {
		t.Fatalf("ran %v, output %q", guest.ran, result.Output)
	}
}
