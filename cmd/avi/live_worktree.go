package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"avi/internal/gitjob"
	"avi/internal/vmproto"
)

type liveGuest interface {
	Run(context.Context, string) (vmproto.Result, error)
	Snapshot(context.Context, io.WriteCloser) error
	Verify(context.Context, string, string) (vmproto.Result, error)
}

// The VM tool bridge serializes requests. Each completed command publishes
// its file changes before Claude receives the result, including failed commands.
type liveWorktree struct {
	guest    liveGuest
	mirror   *gitjob.Mirror
	scratch  string
	out      string
	reviewID string // Basename of the published artifact for the current conflicts.
}

func (w *liveWorktree) Run(ctx context.Context, command string) (vmproto.Result, error) {
	if w.mirror.HasConflicts() {
		// A manual edit in the user's editor may already have resolved it.
		// Otherwise hold the next VM command until the user chooses a version.
		if _, err := w.publish(ctx); err != nil {
			return vmproto.Result{}, err
		}
	}
	result, err := w.guest.Run(ctx, command)
	// A command that consumes its entire budget may still have made edits.
	publishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
	defer cancel()
	note, publishErr := w.publish(publishCtx)
	result.Output += note
	return result, errors.Join(err, publishErr)
}

func (w *liveWorktree) Verify(ctx context.Context, command string) (vmproto.Result, error) {
	// Keep the pre-verification VM snapshot on the artifact filesystem until
	// the upload finishes. It can still be recovered if the VM disconnects.
	guestArchive, err := w.guestSnapshot(ctx, w.out)
	if err != nil {
		return vmproto.Result{}, err
	}
	keepGuestArchive := false
	defer func() {
		if !keepGuestArchive {
			os.Remove(guestArchive)
		}
	}()
	if err := w.publishArchive(ctx, guestArchive); err != nil {
		return vmproto.Result{}, err
	}
	note := heldNote(guestArchive)
	if command == "" {
		return vmproto.Result{Output: "No pending file conflicts." + note}, nil
	}
	dir, err := os.MkdirTemp(w.scratch, "verify-")
	if err != nil {
		return vmproto.Result{}, err
	}
	defer os.RemoveAll(dir)
	archive := filepath.Join(dir, "worktree.tar")
	if err := w.mirror.SnapshotWorktree(ctx, archive); err != nil {
		return vmproto.Result{}, fmt.Errorf("snapshot worktree for verification: %w", err)
	}
	result, err := w.guest.Verify(ctx, archive, command)
	result.Output += note
	if errors.Is(err, vmproto.ErrConnectionBroken) {
		keepGuestArchive = true
		return result, fmt.Errorf("%w; the VM worktree before verification is saved at %q", err, guestArchive)
	}
	if err != nil || ctx.Err() != nil {
		return result, errors.Join(err, ctx.Err())
	}
	// The editor can save again while tests run in the independent checkout.
	// Only report a current result if the tested inputs still match.
	current := filepath.Join(dir, "after-tests.tar")
	if err := w.mirror.SnapshotWorktree(ctx, current); err != nil {
		return result, fmt.Errorf("recheck worktree after verification: %w", err)
	}
	before, err := fileDigest(ctx, archive)
	if err != nil {
		return result, err
	}
	after, err := fileDigest(ctx, current)
	if err == nil && before != after {
		err = errors.New("the worktree changed during verification; the test result applies to an earlier version")
	}
	return result, errors.Join(err, ctx.Err())
}

func fileDigest(ctx context.Context, path string) ([sha256.Size]byte, error) {
	var digest [sha256.Size]byte
	f, err := os.Open(path)
	if err != nil {
		return digest, err
	}
	defer f.Close()
	h := sha256.New()
	buf := make([]byte, 64*1024)
	for ctx.Err() == nil {
		n, err := f.Read(buf)
		h.Write(buf[:n])
		if errors.Is(err, io.EOF) {
			copy(digest[:], h.Sum(nil))
			break
		}
		if err != nil {
			return digest, err
		}
	}
	return digest, ctx.Err()
}

func (w *liveWorktree) Resolve(ctx context.Context, path string, keepHost bool, reviewID string) (vmproto.Result, error) {
	if !w.mirror.HasConflicts() {
		return vmproto.Result{}, fmt.Errorf("no pending conflict for %q", path)
	}
	if w.reviewID == "" || reviewID != w.reviewID {
		// A publication can replace the pending versions between the user's
		// decision and the tool call. Show the current review before retrying.
		_, err := w.publish(ctx)
		return vmproto.Result{}, errors.Join(errors.New("the decision does not match the current review; ask the user again"), err)
	}
	archive, err := w.guestSnapshot(ctx, w.scratch)
	if err != nil {
		return vmproto.Result{}, err
	}
	defer os.Remove(archive)
	pending, notice, resolveErr := w.mirror.Resolve(ctx, archive, path, keepHost)
	review, reviewErr := w.conflictReview(ctx, archive, pending)
	if errors.Is(reviewErr, gitjob.ErrReviewChanged) {
		// Resolve checked one path. A different pending file may also have
		// changed while the user was reading the previous comparison.
		review, reviewErr = w.applyAndReview(ctx, archive)
	}
	if resolveErr != nil {
		return vmproto.Result{Output: review}, errors.Join(resolveErr, reviewErr)
	}
	message := fmt.Sprintf("Resolved %q.", path)
	if notice != "" {
		// 反映はできている。退避した版の場所などを、解決の結果と一緒に伝える。
		message += " Note: " + notice + "."
	}
	if review != "" {
		message += " " + review
	}
	return vmproto.Result{Output: message}, reviewErr
}

// publish は、VM の作業ファイルを手元へ反映する。VM が保留したパスがあれば、
// その旨を伝える文も返す。
func (w *liveWorktree) publish(ctx context.Context) (string, error) {
	archive, err := w.guestSnapshot(ctx, w.scratch)
	if err != nil {
		return "", err
	}
	defer os.Remove(archive)
	note := heldNote(archive)
	return note, w.publishArchive(ctx, archive)
}

// heldNote は、VM がサブモジュールや入れ子のリポジトリとして保留したパスを
// 伝える文を返す。そのパスと下のファイルは、手元へ反映していない。
func heldNote(archive string) string {
	held, err := gitjob.HeldPaths(archive)
	if err != nil || len(held) == 0 {
		return ""
	}
	return fmt.Sprintf("\nAvi did not reflect %s to the host worktree: the VM has a submodule or nested repository there.\n", quotedList(held))
}

func quotedList(names []string) string {
	quoted := make([]string, len(names))
	for i, name := range names {
		quoted[i] = strconv.Quote(name)
	}
	return strings.Join(quoted, ", ")
}

// publishFinal は、終了時に VM の作業ファイルを手元へ反映する。反映しきれなかった
// VM の版（競合として保留したものなど）があれば、その版を含むスナップショットを
// 成果物の保存先に残す。changes.patch はこれより前に採取するので、その後に VM の
// プロセスが変えた版はここにしかない。captured は、終了時の VM の作業ファイルを
// すべて取得できたか。取得できなかったか、VM が保留したパス（サブモジュールや
// 入れ子のリポジトリ）があれば、呼び出し側は VM のディスクを残す。
func (w *liveWorktree) publishFinal(ctx context.Context) (captured bool, err error) {
	archive, err := w.guestSnapshot(ctx, w.out)
	if err != nil {
		return false, err
	}
	// VM がサブモジュールや入れ子のリポジトリとして保留したパスの中身は、
	// スナップショットにない。VM のディスクにしか残らないので、取得できなかった
	// ものとして扱う。
	held, heldErr := gitjob.HeldPaths(archive)
	captured = heldErr == nil && len(held) == 0
	if heldErr == nil && len(held) != 0 {
		heldErr = fmt.Errorf("the VM has a submodule or nested repository at %s, which Avi did not reflect", quotedList(held))
	}
	if err := w.publishArchive(ctx, archive); err != nil {
		return captured, fmt.Errorf("%w; the final VM worktree is saved at %q", errors.Join(heldErr, err), archive)
	}
	return captured, errors.Join(heldErr, os.Remove(archive))
}

func (w *liveWorktree) publishArchive(ctx context.Context, archive string) error {
	review, err := w.applyAndReview(ctx, archive)
	if review != "" {
		return errors.Join(err, errors.New(review))
	}
	return err
}

func (w *liveWorktree) applyAndReview(ctx context.Context, archive string) (string, error) {
	conflicts, err := w.mirror.Apply(ctx, archive)
	review, reviewErr := w.conflictReview(ctx, archive, conflicts)
	return review, errors.Join(err, reviewErr)
}

func (w *liveWorktree) conflictReview(ctx context.Context, archive string, paths []string) (string, error) {
	w.reviewID = ""
	if len(paths) == 0 {
		return "", nil
	}
	file, err := os.CreateTemp(w.out, ".review-*")
	if err != nil {
		return "", fmt.Errorf("create conflict review: %w", err)
	}
	defer os.Remove(file.Name())
	err = w.mirror.WriteConflictDiff(ctx, archive, file)
	if err := errors.Join(err, file.Close()); err != nil {
		return "", fmt.Errorf("write conflict review: %w", err)
	}
	// Keep each version at its own path so an earlier message continues
	// to identify exactly the comparison it showed to the user.
	digest, err := fileDigest(ctx, file.Name())
	if err != nil {
		return "", fmt.Errorf("read conflict review: %w", err)
	}
	id := fmt.Sprintf("review-%x.diff", digest)
	path := filepath.Join(w.out, id)
	if err := os.Rename(file.Name(), path); err != nil {
		return "", fmt.Errorf("publish conflict review: %w", err)
	}
	w.reviewID = id
	descriptions := make([]string, len(paths))
	for i, path := range paths {
		descriptions[i] = w.mirror.DescribeConflict(path)
	}
	return fmt.Sprintf("Worktree conflict in %s. The worktree keeps the host version of these paths. Show the user the host-to-VM diff at %q and ask which version to keep. Pass %q as the review argument for that decision.", strings.Join(descriptions, ", "), path, id), nil
}

func (w *liveWorktree) guestSnapshot(ctx context.Context, dir string) (string, error) {
	file, err := os.CreateTemp(dir, "guest-*.tar")
	if err != nil {
		return "", err
	}
	if err := w.guest.Snapshot(ctx, file); err != nil {
		os.Remove(file.Name())
		return "", fmt.Errorf("snapshot VM worktree: %w", err)
	}
	return file.Name(), nil
}
