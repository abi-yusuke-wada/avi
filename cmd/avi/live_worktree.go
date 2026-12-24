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
	Import(context.Context, string, int) (vmproto.ImportResult, error)
}

// VM のツールの中継は、要求を順に処理する。コマンドの前に、手元だけで変えた
// ファイルを VM に取り込む。完了したコマンドは、失敗したものも含め、Claude が
// 結果を受け取る前にファイルの変更を手元へ反映する。
type liveWorktree struct {
	guest    liveGuest
	mirror   *gitjob.Mirror
	scratch  string
	out      string
	reviewID string // 現在の競合について公開した成果物のベース名
	// unsavedImports は、host-imports.patch に書けなかった取り込みの差分。次の
	// 取り込みと終了時に書き直す。
	unsavedImports []byte
	// savedImports は、host-imports.patch のうち、書けたと確かめた先頭の長さ。
	savedImports int64
	// keepDisk は、取り込みに失敗した VM が書き換えた版を元に戻せず、VM の
	// ディスクにだけ残したことを表す。終了時に VM のディスクを残す。
	keepDisk bool
}

// errImportNotRestored は、取り込みに失敗した VM が書き換えた版を戻せなかった後の
// コマンド、検証、競合の解決を断る理由。VM のチェックアウトと Git の記録が
// 食い違っているかもしれない。
var errImportNotRestored = errors.New("Avi stopped running VM commands because the VM could not restore its files after a failed import of the user's host changes; end the session, and Avi keeps the VM disk so the user can recover them")

func (w *liveWorktree) Run(ctx context.Context, command string) (vmproto.Result, error) {
	if w.keepDisk {
		return vmproto.Result{ExitCode: -1}, errImportNotRestored
	}
	var before string
	if w.mirror.HasConflicts() {
		// 利用者がエディターで手作業で編集して、すでに解消しているかもしれない。
		// そうでなければ、利用者が版を選ぶまで次の VM のコマンドを保留する。
		held, notice, err := w.publish(ctx)
		if err != nil {
			return vmproto.Result{Output: held + notice}, err
		}
		// 保留したパスは、コマンドの後の反映でも伝える。
		before = notice
	}
	// 取り込みに時間がかかっても、コマンドを実行する時間を残す。期限が来たら
	// 取り込みだけをやめ、次のコマンドの前にやり直す。
	importCtx, cancelImport := ctx, context.CancelFunc(func() {})
	if deadline, ok := ctx.Deadline(); ok {
		importCtx, cancelImport = context.WithDeadline(ctx, time.Now().Add(time.Until(deadline)/2))
	}
	imported := w.importHost(importCtx)
	cancelImport()
	if w.keepDisk {
		return vmproto.Result{Output: imported, ExitCode: -1}, errImportNotRestored
	}
	result, err := w.guest.Run(ctx, command)
	// 持ち時間をすべて使い切ったコマンドも、編集をしているかもしれない。
	publishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
	defer cancel()
	held, notice, publishErr := w.publish(publishCtx)
	result.Output += imported + held + before + notice
	return result, errors.Join(err, publishErr)
}

// importHost は、最後に手元と VM で一致した版から手元だけで変えたパスを、
// コマンドの前に VM に取り込む。取り込んだ差分は成果物の host-imports.patch に
// 追記する。取り込んだパスと、取り込まなかったパスを伝える文を返す。取り込め
// なくても、コマンドは実行する。
func (w *liveWorktree) importHost(ctx context.Context) string {
	imp, err := w.mirror.PrepareImport(ctx, w.scratch)
	if err != nil {
		return fmt.Sprintf("\nAvi could not check the host worktree for changes to import into the VM before this command: %v\n", err) + w.saveImports()
	}
	if imp == nil {
		return w.saveImports()
	}
	defer imp.Close()
	result, err := w.guest.Import(ctx, imp.Archive, len(imp.Changes))
	if err != nil {
		note := fmt.Sprintf("\nAvi could not import the user's host changes into the VM before this command, and tries again before the next command: %v\n", err)
		if errors.Is(err, vmproto.ErrImportNotRestored) {
			w.keepDisk = true
			note += "The VM versions that Avi could not restore remain only on the VM disk, which Avi keeps when the session ends. Avi does not run this or later commands.\n"
		}
		return note + w.saveImports()
	}
	w.mirror.FinishImport(imp, result.Refused)
	w.unsavedImports = append(w.unsavedImports, result.Patch...)
	note := importNote(imp.Changes, result)
	if result.PatchOmitted {
		note += "\nhost-imports.patch does not include these imported changes because the diff is too large.\n"
	}
	return note + w.saveImports()
}

// saveImports は、まだ書けていない取り込みの差分を host-imports.patch に追記し、
// 書けなかったときに伝える文を返す。途中まで書けたら、その分を切り詰めて
// 次に書き直す。
func (w *liveWorktree) saveImports() string {
	if err := w.flushImports(); err != nil {
		return fmt.Sprintf("\nAvi could not record the imported host changes in host-imports.patch and will try again: %v\n", err)
	}
	return ""
}

func (w *liveWorktree) flushImports() error {
	if len(w.unsavedImports) == 0 {
		return nil
	}
	f, err := os.OpenFile(filepath.Join(w.out, "host-imports.patch"), os.O_WRONLY|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	// 前に失敗した書き込みが残したかもしれないバイトを、書けたと確かめた長さ
	// まで切り詰めてから書く。切り詰められなければ書かない。同じ差分を二重に
	// 書いたり、途中までの差分の後ろに書いたりしないようにする。
	err = f.Truncate(w.savedImports)
	if err == nil {
		_, err = f.WriteAt(w.unsavedImports, w.savedImports)
	}
	if err := errors.Join(err, f.Close()); err != nil {
		return err
	}
	w.savedImports += int64(len(w.unsavedImports))
	w.unsavedImports = nil
	return nil
}

// importNote は、コマンドの前に VM に取り込んだ手元の変更を伝える文を返す。
// Claude が読み直せるよう、取り込んだパスは省略しない。
func importNote(changes []gitjob.HostChange, result vmproto.ImportResult) string {
	var imported, refused, staged []string
	for i, c := range changes {
		switch {
		case i < len(result.Staged) && result.Staged[i]:
			staged = append(staged, strconv.Quote(c.Path))
		case i < len(result.Refused) && result.Refused[i]:
			refused = append(refused, strconv.Quote(c.Path))
		default:
			imported = append(imported, fmt.Sprintf("%q (%s)", c.Path, c.Change))
		}
	}
	var note string
	if len(imported) != 0 {
		note += fmt.Sprintf("\nBefore this command, Avi imported the user's host changes into the VM and committed them in the VM repository: %s. Read these files again before editing them.\n", strings.Join(imported, ", "))
	}
	if len(refused) != 0 {
		note += fmt.Sprintf("\nAvi did not import the user's host changes to %s: the VM changed these paths too, has them in a submodule or nested repository, or a process still has them open for writing. Avi reports a conflict after the command if both sides changed a file.\n", shortList(refused))
	}
	if len(staged) != 0 {
		note += fmt.Sprintf("\nAvi did not import the user's host changes to %s because the VM repository has staged changes to these paths. Committing or unstaging those changes clears only this reason: Avi imports a host version before a later command if the VM file still matches the version Avi last synced, and reports a conflict after the command if the VM file differs.\n", shortList(staged))
	}
	return note
}

func (w *liveWorktree) Verify(ctx context.Context, command string) (vmproto.Result, error) {
	if w.keepDisk {
		return vmproto.Result{ExitCode: -1}, errImportNotRestored
	}
	// 検証の前に取った VM のスナップショットは、アップロードが終わるまで成果物の
	// ファイルシステムに置いておく。VM との接続が切れても、そこから取り戻せる。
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
	notice, err := w.publishArchive(ctx, guestArchive)
	if err != nil {
		// 競合で検証できなくても、反映できた版について知らせることは伝える。
		return vmproto.Result{Output: noticeNote(notice)}, err
	}
	note := heldNote(guestArchive) + noticeNote(notice)
	if command == "" {
		return vmproto.Result{Output: "No pending file conflicts." + note}, nil
	}
	// 検証の準備に失敗しても、反映はもう済んでいる。その通知は返す。
	dir, err := os.MkdirTemp(w.scratch, "verify-")
	if err != nil {
		return vmproto.Result{Output: note}, err
	}
	defer os.RemoveAll(dir)
	archive := filepath.Join(dir, "worktree.tar")
	omitted, err := w.mirror.SnapshotWorktree(ctx, archive)
	if err != nil {
		return vmproto.Result{Output: note}, fmt.Errorf("snapshot worktree for verification: %w", err)
	}
	// 入れ子のリポジトリの中は VM に送らない。検証がそれらを含まないことを伝える。
	note += omittedNote(omitted)
	result, err := w.guest.Verify(ctx, archive, command)
	result.Output += note
	if errors.Is(err, vmproto.ErrConnectionBroken) {
		keepGuestArchive = true
		return result, fmt.Errorf("%w; the VM worktree before verification is saved at %q", err, guestArchive)
	}
	if err != nil || ctx.Err() != nil {
		return result, errors.Join(err, ctx.Err())
	}
	// 独立したチェックアウトでテストを動かす間に、エディターが再び保存しうる。
	// テストした入力が今も一致する場合だけ、現在の結果として報告する。
	current := filepath.Join(dir, "after-tests.tar")
	if _, err := w.mirror.SnapshotWorktree(ctx, current); err != nil {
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
	if w.keepDisk {
		return vmproto.Result{ExitCode: -1}, errImportNotRestored
	}
	if !w.mirror.HasConflicts() {
		return vmproto.Result{}, fmt.Errorf("no pending conflict for %q", path)
	}
	if w.reviewID == "" || reviewID != w.reviewID {
		// 利用者の判断からツールの呼び出しまでの間に、反映によって保留中の版が
		// 置き換わることがある。やり直す前に、現在のレビューを見せる。
		held, notice, err := w.publish(ctx)
		return vmproto.Result{Output: held + notice}, errors.Join(errors.New("the decision does not match the current review; ask the user again"), err)
	}
	archive, err := w.guestSnapshot(ctx, w.scratch)
	if err != nil {
		return vmproto.Result{}, err
	}
	defer os.Remove(archive)
	pending, notice, resolveErr := w.mirror.Resolve(ctx, archive, path, keepHost)
	review, reviewErr := w.conflictReview(ctx, archive, pending)
	var applied string
	if errors.Is(reviewErr, gitjob.ErrReviewChanged) {
		// Resolve が確かめたのは 1 つのパスだけ。利用者が前の比較を読んでいる
		// 間に、保留中の別のファイルも変わったかもしれない。
		review, applied, reviewErr = w.applyAndReview(ctx, archive)
	}
	if resolveErr != nil {
		return vmproto.Result{Output: review + noticeNote(applied)}, errors.Join(resolveErr, reviewErr)
	}
	message := fmt.Sprintf("Resolved %q.", path)
	// 手元の版を選んだときの notice は、VM が入れ子のリポジトリなどに持っていて、
	// VM の版をそのまま残すことを表す。
	if keepHost && notice == "" {
		imports, err := w.mirror.ImportsHostVersion(ctx, path)
		switch {
		case err != nil:
		case imports:
			message += " Avi imports the host version into the VM before the next command."
		default:
			message += " The VM keeps its version: Avi does not sync the host version of this path, because the session excludes it or Git ignores it on the host."
		}
	}
	// 反映はできている。退避した版の場所などを、解決の結果と一緒に伝える。
	for _, n := range []string{notice, applied} {
		if n != "" {
			message += " Note: " + n + "."
		}
	}
	if review != "" {
		message += " " + review
	}
	return vmproto.Result{Output: message}, reviewErr
}

// publish は、VM の作業ファイルを手元へ反映する。held は、VM が保留したパスを
// 伝える文。notice は、反映できたうえで知らせること（退避した版の場所など）を
// 伝える文。どちらも、反映が途中で失敗しても返す。
func (w *liveWorktree) publish(ctx context.Context) (held, notice string, err error) {
	archive, err := w.guestSnapshot(ctx, w.scratch)
	if err != nil {
		return "", "", err
	}
	defer os.Remove(archive)
	n, err := w.publishArchive(ctx, archive)
	return heldNote(archive), noticeNote(n), err
}

// noticeNote は、反映できたうえで知らせることを、コマンドの出力に添える文にする。
func noticeNote(notice string) string {
	if notice == "" {
		return ""
	}
	return "\nNote: " + notice + ".\n"
}

// omittedNote は、ホストでサブモジュールや入れ子のリポジトリになったために、
// 検証用のチェックアウトから省いたパスを伝える文を返す。
func omittedNote(omitted []string) string {
	if len(omitted) == 0 {
		return ""
	}
	return fmt.Sprintf("\nThe verification checkout omits %s: the host worktree has a submodule or nested repository there, so the tests did not see those files.\n", shortList(quoted(omitted)))
}

// shortList は、最初の 10 項目をつなぎ、残りは数だけを示す。
func shortList(items []string) string {
	const shown = 10
	list := strings.Join(items[:min(len(items), shown)], ", ")
	if len(items) > shown {
		list += fmt.Sprintf(" and %d more", len(items)-shown)
	}
	return list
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
	return strings.Join(quoted(names), ", ")
}

func quoted(names []string) []string {
	out := make([]string, len(names))
	for i, name := range names {
		out[i] = strconv.Quote(name)
	}
	return out
}

// publishFinal は、終了時に VM の作業ファイルを手元へ反映する。反映しきれなかった
// VM の版（競合として保留したものや、ホストが同期から外したパスの下のもの）が
// あれば、その版を含むスナップショットを成果物の保存先に残す。changes.patch は
// これより前に採取する。コマンドが残したプロセスを止めきれなかった場合、その後に
// 変わった版はここにしかない。
// captured は、終了時の VM の作業ファイルをすべて取得できたか。取得できなかったか、
// VM が保留したパス（サブモジュールや入れ子のリポジトリ）があれば、呼び出し側は
// VM のディスクを残す。notice は、反映できたうえで知らせること。
func (w *liveWorktree) publishFinal(ctx context.Context) (captured bool, notice string, err error) {
	if flushErr := w.flushImports(); flushErr != nil {
		defer func() {
			err = errors.Join(err, fmt.Errorf("host-imports.patch lacks some imported host changes: %w", flushErr))
		}()
	}
	archive, err := w.guestSnapshot(ctx, w.out)
	if err != nil {
		return false, "", err
	}
	// 取り込みに失敗して版を戻せなかった VM の作業ツリーは、手元へ反映しない。
	// 終了時の作業ファイルを成果物として残すだけにする。
	if w.keepDisk {
		return false, "", fmt.Errorf("Avi did not reflect the final VM worktree because the VM could not restore its files after a failed import of host changes; the final VM worktree is saved at %q", archive)
	}
	// VM がサブモジュールや入れ子のリポジトリとして保留したパスの中身は、
	// スナップショットにない。VM のディスクにしか残らないので、取得できなかった
	// ものとして扱う。
	held, heldErr := gitjob.HeldPaths(archive)
	captured = heldErr == nil && len(held) == 0
	if heldErr == nil && len(held) != 0 {
		heldErr = fmt.Errorf("the VM has a submodule or nested repository at %s, which Avi did not reflect", quotedList(held))
	}
	notice, err = w.publishArchive(ctx, archive)
	// ホストが同期から外したパスの下にある VM の版は、手元へ反映していない。
	// スナップショットにはあるので、それを残す。
	if unreflected := w.mirror.Unreflected(); err == nil && len(unreflected) != 0 {
		err = fmt.Errorf("the host excludes %s from the session, so Avi did not reflect the VM version", quotedList(unreflected))
	}
	if err != nil {
		return captured, notice, fmt.Errorf("%w; the final VM worktree is saved at %q", errors.Join(heldErr, err), archive)
	}
	return captured, notice, errors.Join(heldErr, os.Remove(archive))
}

// publishArchive は、archive を手元へ反映する。競合は、利用者への依頼として
// エラーに含める。notice は、反映できたうえで知らせること。
func (w *liveWorktree) publishArchive(ctx context.Context, archive string) (notice string, err error) {
	review, notice, err := w.applyAndReview(ctx, archive)
	if review != "" {
		return notice, errors.Join(err, errors.New(review))
	}
	return notice, err
}

func (w *liveWorktree) applyAndReview(ctx context.Context, archive string) (review, notice string, err error) {
	conflicts, notice, err := w.mirror.Apply(ctx, archive)
	review, reviewErr := w.conflictReview(ctx, archive, conflicts)
	return review, notice, errors.Join(err, reviewErr)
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
	// 版ごとに別のパスに置き、前のメッセージが、利用者に見せた比較をそのまま
	// 指し続けるようにする。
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
