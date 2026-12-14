package gitjob

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"runtime"
	"strings"
	"syscall"
	"unsafe"
)

type checkedHostFile struct {
	file       *os.File
	info       fs.FileInfo
	keepBackup bool
}

// Pin the inode so its number cannot be reused, hash it before touching its
// public name, and hold a read lease so an editor with a writable descriptor
// cannot lose subsequent writes to an unlinked inode.
func pinHostVersion(ctx context.Context, dest string, expected fileVersion, perm fs.FileMode) (*checkedHostFile, error) {
	const oPath = 0x200000 // Linux O_PATH, not exported by syscall on amd64
	flags := syscall.O_RDONLY | syscall.O_NONBLOCK
	if expected.kind == tar.TypeSymlink {
		flags = oPath
	}
	pin, err := os.OpenFile(dest, flags|syscall.O_NOFOLLOW, 0)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ELOOP) {
			err = errHostChanged
		}
		return nil, err
	}
	checked := &checkedHostFile{file: pin}
	checked.info, err = pin.Stat()
	if err == nil {
		var current fileVersion
		var mode fs.FileMode
		current, mode, err = hostVersion(ctx, dest)
		if err == nil && (current != expected || mode != perm) {
			err = errHostChanged
		}
	}
	if err == nil && checked.info.Mode().IsRegular() {
		err = readLease(pin)
		switch {
		case errors.Is(err, syscall.EAGAIN):
			err = fmt.Errorf("host file is open for writing: %w", errHostChanged)
		case err != nil:
			// Filesystems without leases can still sync. Keep the old
			// inode at a local recovery path in case a writer still has it.
			checked.keepBackup, err = true, nil
		}
	}
	if err == nil {
		err = stillHostVersion(dest, checked.info)
	}
	if err != nil {
		pin.Close()
		return nil, err
	}
	return checked, nil
}

func readLease(f *os.File) error {
	// The lease is held only until publication completes. Route short-lived
	// break notifications to a normally ignored signal instead of SIGIO.
	if _, _, e := syscall.Syscall(syscall.SYS_FCNTL, f.Fd(), syscall.F_SETSIG, uintptr(syscall.SIGWINCH)); e != 0 {
		return e
	}
	if _, _, e := syscall.Syscall(syscall.SYS_FCNTL, f.Fd(), syscall.F_SETLEASE, syscall.F_RDLCK); e != 0 {
		return e
	}
	return nil
}

// Rename changes ctime, but preserves the inode, size, mode and mtime.
func sameMovedFile(checked, current fs.FileInfo) bool {
	return os.SameFile(checked, current) && checked.Mode() == current.Mode() &&
		checked.Size() == current.Size() && checked.ModTime().Equal(current.ModTime())
}

// retainedError は、反映をやめ、ホストの版を退避先に残したことを表す。原因の
// errHostChanged などを包むので、呼び出し側は競合として保留したうえで、
// 退避先を利用者に伝えられる。
type retainedError struct {
	message string
	cause   error
}

func (e *retainedError) Error() string { return e.message }
func (e *retainedError) Unwrap() error { return e.cause }

func retained(cause error, format string, args ...any) error {
	return &retainedError{fmt.Sprintf(format, args...), cause}
}

// publishedNotice は、VM の版を反映できたうえで、利用者に知らせることがある
// ときに返す。呼び出し側は反映を記録し、知らせる内容だけを返す。
type publishedNotice struct{ message string }

func (e *publishedNotice) Error() string { return e.message }

// leaseBreakPending は、f の読み取りリースを外すのを待って、書き込み用に開こう
// としているプロセスがあるかを返す。その open はリースを外した後に続き、
// 待ち始めたときの inode を開く。f はリースを持っていること。
func leaseBreakPending(f *os.File) bool {
	lease, _, e := syscall.Syscall(syscall.SYS_FCNTL, f.Fd(), syscall.F_GETLEASE, 0)
	return e == 0 && lease != syscall.F_RDLCK
}

// Open the recovery slot on the same filesystem through the pinned parent.
// Never remove a nonempty recovery directory; its contents may belong to an
// editor that saved between our validation and publication. confirm runs after
// publication; if it fails, the host version is restored in the pinned
// directory before anything is discarded.
func publishExisting(ctx context.Context, dest, visibleDir string, checked *checkedHostFile, staged string, stagedDigest [sha256.Size]byte, confirm func() error, log io.Writer) error {
	dir, err := os.MkdirTemp(path.Dir(dest), ".avi-held-")
	if err != nil {
		return err
	}
	defer os.Remove(dir)
	saved := path.Join(dir, "version")
	// 退避先は、報告する時点の親ディレクトリの場所で示す。公開中に親ディレクトリが
	// 移動していても、利用者が実際のファイルにたどり着けるようにする。
	held := func(file string) string {
		return path.Join(pinnedDirPath(path.Dir(dest), visibleDir), path.Base(dir), file)
	}
	var exchanged bool
	var stagedInfo fs.FileInfo
	if staged != "" {
		if err := os.Link(staged, saved); err != nil {
			return err
		}
		stagedInfo, err = os.Lstat(saved)
		if err == nil {
			err = exchangePaths(saved, dest)
		}
		if err == nil {
			exchanged = true
		} else {
			if removeErr := os.Remove(saved); removeErr != nil {
				return errors.Join(err, removeErr)
			}
			if errors.Is(err, fs.ErrNotExist) {
				return errHostChanged
			}
			if !errors.Is(err, syscall.ENOSYS) && !errors.Is(err, syscall.EOPNOTSUPP) && !errors.Is(err, syscall.EINVAL) {
				return err
			}
		}
	}
	if !exchanged {
		// For deletion, or on a filesystem without exchange, capture the
		// actual entry. A regular slot prevents moving a directory into it.
		if err := os.WriteFile(saved, nil, 0600); err != nil {
			return err
		}
		if err := os.Rename(dest, saved); err != nil {
			if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) || errors.Is(err, syscall.EISDIR) {
				err = errHostChanged
			}
			return errors.Join(err, os.Remove(saved))
		}
	}
	current, err := os.Lstat(saved)
	matches := err == nil && sameMovedFile(checked.info, current)
	if err == nil {
		err = ctx.Err()
	}
	if err == nil && !matches {
		err = errHostChanged
	}
	linked := false
	if err == nil && !exchanged {
		if staged != "" {
			err = os.Link(staged, dest)
			if errors.Is(err, fs.ErrExist) {
				err = errHostChanged
			}
			linked = err == nil
		} else if _, statErr := os.Lstat(dest); !errors.Is(statErr, fs.ErrNotExist) {
			err = statErr
			if err == nil {
				err = errHostChanged
			}
		}
	}
	// 取り出したホストの版は、公開先の確認が済むまで消さない。
	if err == nil && confirm != nil {
		err = confirm()
	}
	if err == nil && (exchanged || linked) {
		// 公開した直後に利用者が公開名を消したか置き換えたら、VM の版を反映済みと
		// して記録しない。下の巻き戻しが、退避先を知らせて保留させる。
		visible, statErr := os.Lstat(dest)
		switch {
		case errors.Is(statErr, fs.ErrNotExist):
			err = errHostChanged
		case statErr != nil:
			err = statErr
		case !sameMovedFile(stagedInfo, visible):
			err = errHostChanged
		}
	} else if err == nil && staged == "" {
		// 削除の確定の直前に、利用者が同じ名前で保存し直していたら、削除を反映済み
		// として記録しない。その保存は残し、下の処理が競合として保留させる。
		if _, statErr := os.Lstat(dest); !errors.Is(statErr, fs.ErrNotExist) {
			err = statErr
			if err == nil {
				err = errHostChanged
			}
		}
	}
	if err != nil {
		if exchanged || linked {
			// Swap back without throwing away a second save. If the editor
			// deleted the destination, keep the deletion and the displaced file.
			visible, statErr := os.Lstat(dest)
			if statErr != nil || !sameMovedFile(stagedInfo, visible) {
				return retained(err, "destination changed again; earlier host file retained at %q after %v", held("version"), err)
			}
		}
		if exchanged {
			return rollbackExchange(ctx, saved, dest, held, stagedInfo, current, stagedDigest, err)
		}
		if linked {
			return rollbackLink(ctx, path.Join(dir, "vm"), saved, dest, held, stagedInfo, stagedDigest, err)
		}
		if undo := os.Link(saved, dest); undo != nil {
			if !matches || checked.keepBackup || !errors.Is(undo, fs.ErrExist) {
				return retained(err, "host file retained at %q after %v; restoring it: %v", held("version"), err, undo)
			}
			// 公開名は別の保存が占めているので、退避先が取り出した版の最後の名前に
			// なる。その版を書き込み用に開こうとして待っているエディターがいれば、
			// 保存先を取り出せるよう残す。
			if checked.info.Mode().IsRegular() && leaseBreakPending(checked.file) {
				return retained(err, "an editor was opening the earlier host file for writing; it is retained at %q after %v", held("version"), err)
			}
		}
		// 戻せたなら、公開名が同じ版を指すので、退避先の名前は余分になる。
		return errors.Join(err, os.Remove(saved))
	}
	// ここからは VM の版を公開済み。失敗は公開の失敗として返さず、退避先を
	// 知らせる通知にする。呼び出し側は公開した版を記録できる。
	if checked.keepBackup {
		_, err = fmt.Fprintf(log, "Previous version of %q retained at %q (file leases unavailable).\n", path.Join(visibleDir, path.Base(dest)), held("version"))
		if err != nil {
			return &publishedNotice{fmt.Sprintf("the previous host version of %q is kept at %q because file leases are unavailable; recording this in the session log failed: %v", path.Join(visibleDir, path.Base(dest)), held("version"), err)}
		}
		return nil
	}
	if checked.info.Mode().IsRegular() && leaseBreakPending(checked.file) {
		// エディターが取り出したホストの版を書き込み用に開こうとして、リースが
		// 外れるのを待っている。その保存を取り出せるよう、退避先の名前を残す。
		return &publishedNotice{fmt.Sprintf("an editor was opening the previous host version of %q for writing; it is kept at %q, where that save goes", path.Join(visibleDir, path.Base(dest)), held("version"))}
	}
	if err := os.Remove(saved); err != nil {
		return &publishedNotice{fmt.Sprintf("the previous host version of %q remains at %q: %v", path.Join(visibleDir, path.Base(dest)), held("version"), err)}
	}
	return nil
}

// pinnedDirPath は、固定したディレクトリ（/proc/self/fd/N）の今のパスを返す。
// 求められなければ fallback を返す。
func pinnedDirPath(pinned, fallback string) string {
	current, err := os.Readlink(pinned)
	if err != nil || !path.IsAbs(current) || strings.HasSuffix(current, " (deleted)") {
		return fallback
	}
	return current
}

// rollbackLink は、交換を使えないファイルシステムで公開した VM 版を取り下げ、
// saved のホストの版を戻す。公開先を直接消すと、その直前にエディターが
// リネームで保存した版を消しかねない。そこで公開先をまず vm へ移し、実際に
// 取り出した版で判断する。取り出したのが VM 版でも、エディターが書き込み用に
// 開いている可能性を排除できなければ、消さずに残す。
func rollbackLink(ctx context.Context, vm, saved, dest string, held func(string) string, staged fs.FileInfo, digest [sha256.Size]byte, cause error) error {
	// 通常ファイルの枠を先に置き、ディレクトリを移し込めないようにする。
	if err := os.WriteFile(vm, nil, 0600); err != nil {
		return retained(cause, "host file retained at %q after %v; restoring it: %v", held("version"), cause, err)
	}
	if err := os.Rename(dest, vm); err != nil {
		// エディターが公開先を消したか、ディレクトリに置き換えた。その状態を
		// 保ち、ホストの版は退避先に残す。
		return retained(cause, "destination changed again; earlier host file retained at %q after %v: %v", held("version"), cause, errors.Join(err, os.Remove(vm)))
	}
	captured, err := os.Lstat(vm)
	if err == nil && !sameMovedFile(staged, captured) {
		// 確認の直前に、エディターが保存し直していた。その保存を公開先に戻し、
		// 最初のホストの版は退避先に残す。
		if undo := os.Link(vm, dest); undo != nil {
			return retained(cause, "newer editor save retained at %q and earlier host file at %q after %v: %v", held("vm"), held("version"), cause, undo)
		}
		if err := os.Remove(vm); err != nil {
			return retained(cause, "newer editor save restored; earlier host file retained at %q after %v: %v", held("version"), cause, err)
		}
		return retained(cause, "newer editor save restored; earlier host file retained at %q after %v", held("version"), cause)
	}
	if err == nil {
		err = discardRollback(ctx, vm, staged, digest)
	}
	var problems []string
	if err != nil {
		problems = append(problems, fmt.Sprintf("VM version, possibly being edited, retained at %q: %v", held("vm"), err))
	}
	if undo := os.Link(saved, dest); undo != nil {
		problems = append(problems, fmt.Sprintf("host file retained at %q; restoring it: %v", held("version"), undo))
	} else if err := os.Remove(saved); err != nil {
		problems = append(problems, fmt.Sprintf("extra link to the host file remains at %q: %v", held("version"), err))
	}
	if problems != nil {
		return retained(cause, "%s after %v", strings.Join(problems, "; "), cause)
	}
	return cause
}

// rollbackExchange swaps the host version captured in saved back to dest, then
// decides from the version that swap actually captured. If an editor saved
// again just before the swap, that save returns to dest and the first host
// version stays at the recovery path. It returns cause after a clean rollback.
func rollbackExchange(ctx context.Context, saved, dest string, held func(string) string, staged, first fs.FileInfo, digest [sha256.Size]byte, cause error) error {
	if undo := exchangePaths(saved, dest); undo != nil {
		return retained(cause, "host file retained at %q after %v; restoring it: %v", held("version"), cause, undo)
	}
	captured, err := os.Lstat(saved)
	if err == nil && !sameMovedFile(staged, captured) {
		// 交換の直前に、エディターが保存し直していた。
		return restoreNewerSave(saved, dest, held, first, cause)
	}
	if err == nil {
		err = discardRollback(ctx, saved, staged, digest)
	}
	if err != nil {
		return retained(cause, "additional editor version retained at %q after %v: %v", held("version"), cause, err)
	}
	return cause
}

// restoreNewerSave は、巻き戻しの交換で saved に取り出したエディターの新しい
// 保存を表示パスに戻し、表示パスに戻った最初のホストの版 first は退避先に残す。
// 表示パスを直接入れ替えると、その直前の保存をさらに取り出しかねない。そこで
// 表示パスをまず別名へ移し、実際に取り出した版で判断する。取り出したのが first で
// なければ、それがいちばん新しい保存なので、表示パスに戻す。
func restoreNewerSave(saved, dest string, held func(string) string, first fs.FileInfo, cause error) error {
	earlier := path.Join(path.Dir(saved), "earlier")
	// 通常ファイルの枠を先に置き、ディレクトリを移し込めないようにする。
	if err := os.WriteFile(earlier, nil, 0600); err != nil {
		return retained(cause, "newer editor save retained at %q after %v: %v", held("version"), cause, err)
	}
	if err := os.Rename(dest, earlier); err != nil {
		// 表示パスが消えたか、ディレクトリになった。その状態を保つ。
		return retained(cause, "newer editor save retained at %q after %v; the destination changed again: %v", held("version"), cause, errors.Join(err, os.Remove(earlier)))
	}
	captured, err := os.Lstat(earlier)
	if err != nil || !sameMovedFile(first, captured) {
		// さらに新しい保存を取り出した。それを表示パスに戻し、前の保存を残す。
		if undo := os.Link(earlier, dest); undo != nil {
			return retained(cause, "newest editor save retained at %q and a previous save at %q after %v: %v", held("earlier"), held("version"), cause, undo)
		}
		if err := os.Remove(earlier); err != nil {
			return retained(cause, "previous editor save retained at %q after %v: %v", held("version"), cause, err)
		}
		return retained(cause, "previous editor save retained at %q after %v", held("version"), cause)
	}
	if undo := os.Link(saved, dest); undo != nil {
		// 表示パスに、さらに別の保存が現れた。どちらも上書きしない。
		return retained(cause, "newer editor save retained at %q and earlier host file at %q after %v: %v", held("version"), held("earlier"), cause, undo)
	}
	if err := errors.Join(os.Remove(saved), os.Rename(earlier, saved)); err != nil {
		return retained(cause, "newer editor save restored; earlier host file retained at %q after %v: %v", held("earlier"), cause, err)
	}
	return retained(cause, "newer editor save restored; earlier host file retained at %q after %v", held("version"), cause)
}

// A user might have opened the briefly visible VM file for an in-place save
// before rollback. Retain its inode if that cannot be ruled out.
func discardRollback(ctx context.Context, saved string, staged fs.FileInfo, digest [sha256.Size]byte) error {
	var leased *os.File
	if staged.Mode().IsRegular() {
		f, err := os.OpenFile(saved, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if err != nil {
			return err
		}
		defer f.Close()
		if err := readLease(f); err != nil {
			return err
		}
		leased = f
		// A writer may have saved and closed just before we took the lease.
		// Compare the leased inode itself, and keep the lease through unlink.
		current, err := f.Stat()
		if err != nil {
			return err
		}
		if !sameMovedFile(staged, current) {
			return errHostChanged
		}
		h := sha256.New()
		if _, err := io.Copy(h, snapshotReader{ctx, f}); err != nil {
			return err
		}
		if [sha256.Size]byte(h.Sum(nil)) != digest {
			return errHostChanged
		}
	}
	current, err := os.Lstat(saved)
	if err != nil {
		return err
	}
	if !sameMovedFile(staged, current) {
		return errHostChanged
	}
	if leased != nil && leaseBreakPending(leased) {
		// エディターが VM の版を書き込み用に開こうとして待っている。消さずに残す。
		return fmt.Errorf("an editor is opening the VM version for writing: %w", errHostChanged)
	}
	return os.Remove(saved)
}

// Go's frozen syscall package lacks Renameat2 on amd64. Both paths here
// are absolute. Other architectures use the capture + no-replace path.
func exchangePaths(a, b string) error {
	var number uintptr
	switch runtime.GOARCH {
	case "amd64":
		number = 316
	case "arm64":
		number = 276
	default:
		return syscall.ENOSYS
	}
	old, err := syscall.BytePtrFromString(a)
	if err != nil {
		return err
	}
	next, err := syscall.BytePtrFromString(b)
	if err != nil {
		return err
	}
	const renameExchange = 2
	if _, _, e := syscall.Syscall6(number, 0, uintptr(unsafe.Pointer(old)), 0, uintptr(unsafe.Pointer(next)), renameExchange, 0); e != 0 {
		return e
	}
	return nil
}
