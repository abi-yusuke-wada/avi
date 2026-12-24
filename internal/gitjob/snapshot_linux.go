package gitjob

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"
)

// Snapshot は、元のリポジトリの現在の作業ファイルを、追跡しているファイルと、
// 無視対象でない未追跡のファイルを含めてアーカイブにする。Git のメタデータと、
// 認証情報と分かるパスは除く。元のインデックスと作業ツリーには触れない。
func Snapshot(ctx context.Context, dir, archivePath string, log io.Writer, excludeDirs ...string) error {
	_, err := writeSnapshot(ctx, dir, archivePath, log, nil, excludeDirs, rejectNested)
	return err
}

// nestedPolicy は、Gitlink と入れ子のチェックアウトの扱いを決める。
type nestedPolicy int

const (
	// rejectNested は、スナップショットを作らずにエラーを返す。
	rejectNested nestedPolicy = iota
	// omitNested は、中を入れずに省き、省いたパスを呼び出し側に返す。検証用の
	// スナップショットで使う。
	omitNested
	// holdNested は、そのパスに保留の印を入れる。受け取る側は、そのパスと下の
	// ファイルを変えない。VM の同期用のスナップショットで使う。
	holdNested
)

// heldRecord は、保留の印（ディレクトリの項目）に付ける PAX レコードの名前。
// 印を知らない読み手は、ディレクトリの項目として拒否する。
const heldRecord = "AVI.held"

func heldHeader(name string) *tar.Header {
	return &tar.Header{Name: name, Typeflag: tar.TypeDir, Mode: 0o700, Format: tar.FormatPAX, PAXRecords: map[string]string{heldRecord: "nested"}}
}

func isHeldHeader(h *tar.Header) bool {
	return h.Typeflag == tar.TypeDir && h.PAXRecords[heldRecord] != ""
}

// HeldPaths は、VM の同期用スナップショットが保留したパス（サブモジュールや
// 入れ子のリポジトリ）を返す。その中身はスナップショットになく、VM のディスクに
// しか残らない。ファイルの中身は読み飛ばす。
func HeldPaths(archive string) ([]string, error) {
	f, err := os.Open(archive)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	t := tar.NewReader(f)
	var held []string
	for {
		h, err := t.Next()
		if errors.Is(err, io.EOF) {
			return held, nil
		}
		if err != nil {
			return nil, err
		}
		if isHeldHeader(h) {
			held = append(held, h.Name)
		}
	}
}

// SnapshotWorktree は、このセッションで共有したファイルを、公開の後に無視対象に
// なっていても含める。読むのは現在のホストの版。omitted は、ホストで
// サブモジュールや入れ子のリポジトリになったために省いたパス（名前順）。
// 入れ子のリポジトリの中は VM に送らないので、検証はそれらを含まない。
func (m *Mirror) SnapshotWorktree(ctx context.Context, archivePath string) (omitted []string, err error) {
	paths := make([]string, 0, len(m.published))
	for name := range m.published {
		paths = append(paths, name)
	}
	for attempt := 1; ; attempt++ {
		if err := m.refreshGitDirs(ctx); err != nil {
			return nil, err
		}
		known := len(m.excludes)
		omitted = nil
		if _, err := writeRootSnapshot(ctx, m.root, archivePath, m.log, paths, m.excludes, omitNested, &omitted); err != nil {
			return nil, err
		}
		// 書いている間に Git の管理ディレクトリが作業ツリーの中へ移されていたら、
		// その中身を含んでいるかもしれない。取り直した除外の一覧で作り直す。
		// 前の場所も除外のまま残る。
		err := m.refreshGitDirs(ctx)
		if err == nil && len(m.excludes) == known {
			return omitted, nil
		}
		if removeErr := os.Remove(archivePath); removeErr != nil || err != nil {
			return nil, errors.Join(err, removeErr)
		}
		if attempt == snapshotAttempts {
			return nil, fmt.Errorf("the Git directory moved during the snapshot: %w", errHostChanged)
		}
	}
}

// SnapshotKeeping は、前のスナップショットで公開したパスのうち、今もあるものも
// 含める。最初の呼び出しでは nil を渡し、VM の開始時のコミットから集合を作る。
// 返すマニフェストは、書き出しに成功してから使うこと。
func SnapshotKeeping(ctx context.Context, dir, archivePath, baseline string, log io.Writer, previous []string) ([]string, error) {
	if previous == nil {
		var err error
		if previous, err = BaselinePaths(ctx, dir, baseline, log); err != nil {
			return nil, err
		}
	}
	// VM の中のサブモジュールや入れ子のリポジトリは、そのパスだけを保留し、
	// ほかの変更は送る。
	return writeSnapshot(ctx, dir, archivePath, log, previous, nil, holdNested)
}

// BaselinePaths は、baseline のファイルのパスを返す。SnapshotKeeping に最初に
// nil を渡したときに公開するパスの集合と同じ。
func BaselinePaths(ctx context.Context, dir, baseline string, log io.Writer) ([]string, error) {
	list, err := gitOutput(ctx, dir, log, "ls-tree", "-r", "--name-only", "-z", "--end-of-options", baseline)
	if err != nil {
		return nil, fmt.Errorf("list initial snapshot paths: %w", err)
	}
	if list == "" {
		return nil, nil
	}
	return strings.Split(strings.TrimSuffix(list, "\x00"), "\x00"), nil
}

// listUntracked は、無視対象でない未追跡のファイルを、git ls-files -z の出力の
// まま返す。名前の列挙だけをさせつつ、グローバルな無視規則には従う。
func listUntracked(ctx context.Context, root string, log io.Writer) ([]byte, error) {
	list := exec.CommandContext(ctx, "git", "-c", "core.fsmonitor=false", "-c", "core.hooksPath=/dev/null",
		"ls-files", "--others", "--exclude-standard", "-z")
	list.Dir, list.Stderr = root, log
	for _, variable := range os.Environ() {
		if !strings.HasPrefix(variable, "GIT_") || strings.HasPrefix(variable, "GIT_CONFIG_GLOBAL=") {
			list.Env = append(list.Env, variable)
		}
	}
	untracked, err := list.Output()
	if err != nil {
		return nil, fmt.Errorf("list untracked files: %w", err)
	}
	return untracked, nil
}

// コピーしている間に、エディターがファイルを保存することがある。その試みは
// errHostChanged で失敗するので、少しだけやり直し、呼び出し側に一貫した
// アーカイブを渡す。
const snapshotAttempts = 3

func writeSnapshot(ctx context.Context, dir, archivePath string, log io.Writer, previous, excludeDirs []string, policy nestedPolicy) ([]string, error) {
	top, err := gitOutput(ctx, dir, log, "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, fmt.Errorf("find repository root: %w", err)
	}
	excludes, err := repositoryExclusions(ctx, top, log, excludeDirs)
	if err != nil {
		return nil, err
	}
	return writeRootSnapshot(ctx, top, archivePath, log, previous, excludes, policy, nil)
}

// omitted が nil でなければ、policy が omitNested のときに省いたパスをそこに返す。
func writeRootSnapshot(ctx context.Context, root, archivePath string, log io.Writer, previous, excludes []string, policy nestedPolicy, omitted *[]string) ([]string, error) {
	for attempt := 1; ; attempt++ {
		included, err := writeSnapshotOnce(ctx, root, archivePath, log, previous, excludes, policy, omitted)
		if err == nil || !errors.Is(err, errHostChanged) || errors.Is(err, errNestedCheckout) || attempt == snapshotAttempts || ctx.Err() != nil {
			return included, err
		}
		time.Sleep(time.Duration(attempt) * 100 * time.Millisecond)
	}
}

func writeSnapshotOnce(ctx context.Context, top, archivePath string, log io.Writer, previous, excludes []string, policy nestedPolicy, omitted *[]string) (included []string, err error) {
	names, held, err := snapshotNames(ctx, top, log, excludes, previous, policy)
	if err != nil {
		return nil, err
	}
	// 検証用では、書き終えた後に列挙し直して比べる。included は names の配列を
	// 使い回すので、先に写しておく。
	var listed []string
	if policy == omitNested {
		listed = slices.Clone(names)
	}
	root, err := os.Open(top)
	if err != nil {
		return nil, fmt.Errorf("open repository root: %w", err)
	}
	defer root.Close()

	archive, err := os.OpenFile(archivePath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, fmt.Errorf("create repository snapshot: %w", err)
	}
	writer := tar.NewWriter(archive)
	defer func() {
		err = errors.Join(err, writer.Close(), archive.Close())
		if err != nil {
			os.Remove(archivePath)
		}
	}()
	included = names[:0]
	archived := make(map[string]bool, len(names))
	versions := make(map[string]fs.FileInfo, len(names))
	var absent, nested []string
	for _, name := range names {
		version, err := archiveFile(ctx, writer, root, name)
		if policy != rejectNested && errors.Is(err, errNestedCheckout) {
			nested = append(nested, name)
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("snapshot %q: %w", name, err)
		}
		if version == nil {
			absent = append(absent, name)
			continue
		}
		versions[name] = version
		// コピー中にファイルとディレクトリが入れ替わると、各パスの検査が通っても
		// 親と子を両方書き込むことがある。readMirrorArchive はこのアーカイブを
		// 拒否するので、作業ツリーを列挙し直す。名前は整列済みで、親が先に来る。
		for dir := path.Dir(name); dir != "."; dir = path.Dir(dir) {
			if archived[dir] {
				return nil, fmt.Errorf("snapshot %q under archived file %q: %w", name, dir, errHostChanged)
			}
		}
		archived[name] = true
		included = append(included, name)
	}
	if policy == omitNested {
		if err := recheckVerificationSnapshot(ctx, top, log, included, versions, listed, previous, excludes); err != nil {
			return nil, err
		}
	}
	// 書き込まなかったパスは、受け取る側で削除として扱われる。列挙の後に親が
	// 一時的に置き換わっていた場合に備えて、検証用の列挙し直しの後にも当たる
	// 最後にもう一度確かめ、その間に現れていれば列挙からやり直す。なお無ければ、
	// これまでどおり削除とする。
	for _, name := range absent {
		present, err := snapshotEntryPresent(root, name)
		if err != nil {
			return nil, fmt.Errorf("recheck snapshot %q: %w", name, err)
		}
		if present {
			return nil, fmt.Errorf("snapshot %q appeared during the copy: %w", name, errHostChanged)
		}
	}
	if policy == holdNested {
		if included, err = holdNestedPaths(writer, included, held, nested, previous, excludes); err != nil {
			return nil, err
		}
		return included, ctx.Err()
	}
	// 入れ子のチェックアウトの中として省いたパスも、その境界が今も残っているかを
	// 確かめる。コピーの間だけ .git があったなら、省いたファイルは作業ツリーの
	// ものなので、列挙からやり直す。
	for _, name := range nested {
		parent, err := openSnapshotParent(root, name)
		if errors.Is(err, errNestedCheckout) {
			continue
		}
		if err == nil && parent != root {
			parent.Close()
		}
		return nil, fmt.Errorf("snapshot %q left a nested checkout during the copy: %w", name, errHostChanged)
	}
	if omitted != nil && policy == omitNested {
		*omitted = append(slices.Clone(held), nested...)
		sort.Strings(*omitted)
	}
	return included, ctx.Err()
}

// holdNestedPaths は、VM の同期用のスナップショットに保留の印を書く。held は
// Gitlink と入れ子のリポジトリ、nested はコピーの途中で入れ子のチェックアウトの
// 中と分かったファイル。受け取る側は印のパスと下のファイルを変えないので、
// 前回の一覧にあったその下のパスは、次の回にも引き継ぐ。境界が消えていても
// 作り直さない。誤って保留しても、手元の版が残るだけで、次の回に送られる。
func holdNestedPaths(writer *tar.Writer, included, held, nested, previous, excludes []string) ([]string, error) {
	held = append(held, nested...)
	sort.Strings(held)
	held = slices.Compact(held)
	for _, name := range held {
		if err := checkSnapshotPath(name); err != nil {
			return nil, err
		}
		if err := writer.WriteHeader(heldHeader(name)); err != nil {
			return nil, fmt.Errorf("mark %q as held: %w", name, err)
		}
	}
	for _, name := range previous {
		if excludedFromSession(name, held) && !excludedSnapshotPath(name) && !excludedFromSession(name, excludes) {
			included = append(included, name)
		}
	}
	return included, nil
}

// recheckVerificationSnapshot は、検証用のスナップショットを書き終えた後に、
// 書き込んだパスを確かめ直す。エラーは errHostChanged を包むので、呼び出し側は
// 列挙からやり直す。検証の結果がどの時点の作業ツリーに当てはまるかを示し、
// 送ってはいけないファイルを VM に送らないよう、次のことを確かめる。
//   - コピーし終えたファイルが、その後のコピーと列挙し直しの間に保存し直されていない
//   - 親ディレクトリが入れ子のチェックアウトになっていない
//   - 列挙し直しても、対象のパスが最初の列挙（listed）と同じ。コピーの間に
//     追加されたファイル、無視対象になった未共有のファイル、Gitlink として
//     ステージされた親の配下のファイル（サブモジュールの中は送らない）があれば変わる
//
// VM 側のスナップショットでは確かめない。VM に残ったプロセスがファイルを書き続ける
// と、何度作り直しても通らなくなるため。
func recheckVerificationSnapshot(ctx context.Context, top string, log io.Writer, included []string, versions map[string]fs.FileInfo, listed, previous, excludes []string) error {
	current, _, err := snapshotNames(ctx, top, log, excludes, previous, omitNested)
	if err != nil {
		return err
	}
	if !slices.Equal(current, listed) {
		return fmt.Errorf("worktree paths changed during the copy: %w", errHostChanged)
	}
	// 版は列挙し直した後に確かめる。列挙の間に同じ名前で保存し直されても、名前の
	// 比較だけでは気づけない。
	checked := make(map[string]bool)
	for _, name := range included {
		current, err := os.Lstat(filepath.Join(top, name))
		if err != nil || !sameHostVersion(versions[name], current) {
			return fmt.Errorf("snapshot %q changed during the copy: %w", name, errHostChanged)
		}
		for dir := path.Dir(name); dir != "." && !checked[dir]; dir = path.Dir(dir) {
			checked[dir] = true
			// 権限や I/O のエラーを、.git がないことと同じには扱わない。
			_, err := os.Lstat(filepath.Join(top, dir, ".git"))
			switch {
			case err == nil:
				return fmt.Errorf("snapshot %q is now inside a nested checkout: %w", name, errHostChanged)
			case errors.Is(err, syscall.ENOTDIR):
				return fmt.Errorf("snapshot %q changed during the copy: %w", name, errHostChanged)
			case !errors.Is(err, fs.ErrNotExist):
				return fmt.Errorf("recheck snapshot %q: %w", name, err)
			}
		}
	}
	return nil
}

// snapshotEntryPresent は、archiveFile が今なら書き込むファイルかシンボリック
// リンクを見つけるかを返す。新しい入れ子のチェックアウトも変化として数える。
func snapshotEntryPresent(root *os.File, name string) (bool, error) {
	parent, err := openSnapshotParent(root, name)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return false, nil
	}
	if errors.Is(err, errNestedCheckout) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if parent != root {
		defer parent.Close()
	}
	info, err := os.Lstat(fmt.Sprintf("/proc/self/fd/%d/%s", parent.Fd(), path.Base(name)))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return !info.IsDir(), nil
}

// セッションの作業用ディレクトリと成果物のディレクトリは、作業ツリーの中に
// あることがある。
func snapshotExclusions(root string, dirs []string) ([]string, error) {
	var excludes []string
	for _, dir := range dirs {
		abs, err := filepath.Abs(dir)
		if err != nil {
			return nil, err
		}
		resolved, err := filepath.EvalSymlinks(abs)
		if err != nil {
			return nil, err
		}
		rel, err := filepath.Rel(root, resolved)
		if err != nil {
			return nil, err
		}
		if rel == "." {
			return nil, fmt.Errorf("session directory must differ from repository root %q", root)
		}
		if filepath.IsLocal(rel) {
			excludes = append(excludes, rel)
		}
	}
	return excludes, nil
}

func excludedFromSession(name string, excludes []string) bool {
	for _, dir := range excludes {
		if name == dir || strings.HasPrefix(name, dir+"/") {
			return true
		}
	}
	return false
}

// snapshotNames は、スナップショットに入れるパスを返す。held は、policy が
// rejectNested 以外のときに見つけた Gitlink と、追跡されていない入れ子の
// リポジトリ。どちらの下のパスも names に入れない。
func snapshotNames(ctx context.Context, root string, log io.Writer, excludes, previous []string, policy nestedPolicy) (names, held []string, err error) {
	tracked, err := gitOutput(ctx, root, log, "ls-files", "--stage", "-z")
	if err != nil {
		return nil, nil, fmt.Errorf("list tracked files: %w", err)
	}
	untracked, err := listUntracked(ctx, root, log)
	if err != nil {
		return nil, nil, err
	}
	files := make(map[string]struct{})
	for _, name := range previous {
		if !excludedSnapshotPath(name) && !excludedFromSession(name, excludes) {
			files[name] = struct{}{}
		}
	}
	for _, entry := range strings.Split(strings.TrimSuffix(tracked, "\x00"), "\x00") {
		if entry == "" {
			continue
		}
		metadata, name, ok := strings.Cut(entry, "\t")
		if !ok {
			return nil, nil, errors.New("invalid tracked file from Git")
		}
		if excludedSnapshotPath(name) || excludedFromSession(name, excludes) {
			continue
		}
		if strings.HasPrefix(metadata, "160000 ") {
			if policy != rejectNested {
				held = append(held, name)
				continue
			}
			return nil, nil, fmt.Errorf("snapshot does not support submodule %q", name)
		}
		files[name] = struct{}{}
	}
	for _, name := range strings.Split(strings.TrimSuffix(string(untracked), "\x00"), "\x00") {
		if name != "" && !excludedSnapshotPath(name) && !excludedFromSession(name, excludes) {
			if strings.HasSuffix(name, "/") {
				// 検証用（omitNested）でも、中を送らないパスとして返し、省いた
				// ことを伝えられるようにする。
				if policy != rejectNested {
					held = append(held, strings.TrimSuffix(name, "/"))
					continue
				}
				return nil, nil, fmt.Errorf("snapshot does not support nested repository %q", name)
			}
			files[name] = struct{}{}
		}
	}
	names = make([]string, 0, len(files))
	for name := range files {
		if excludedFromSession(name, held) {
			continue // deinit したサブモジュールの中の以前のパスもこれで除く
		}
		if err := checkSnapshotPath(name); err != nil {
			return nil, nil, err
		}
		names = append(names, name)
	}
	sort.Strings(names)
	return names, held, nil
}

func archivedMode(mode fs.FileMode) int64 {
	return int64(0o600 | (mode.Perm() & 0o111))
}

// archiveFile は、書き込んだ版を返す。name がなければ nil を返す。
func archiveFile(ctx context.Context, writer *tar.Writer, root *os.File, name string) (fs.FileInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	parent, err := openSnapshotParent(root, name)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return nil, nil // 追跡している親ディレクトリが消えたか置き換わった
	}
	if err != nil {
		return nil, err
	}
	if parent != root {
		defer parent.Close()
	}
	// コピー中にホストの作業ツリーが変わっても、シンボリックリンクの祖先を
	// たどらずに、開いたディレクトリからの相対で最後の項目を解決する。
	source := fmt.Sprintf("/proc/self/fd/%d/%s", parent.Fd(), path.Base(name))
	info, err := os.Lstat(source)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil // 追跡しているファイルが作業ツリーから消えた
	}
	if err != nil {
		return nil, err
	}
	written, err := archiveSnapshotEntry(ctx, writer, source, name, info)
	if err != nil || !written {
		return nil, err
	}
	if parent == root {
		return info, nil
	}
	// ファイルをコピーしている間に、入れ子のチェックアウトが現れたり、
	// ディレクトリが置き換わったりすることがある。このアーカイブは捨て、
	// スナップショットを取り直す。
	current, err := openSnapshotParent(root, name)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) || errors.Is(err, errNestedCheckout) {
		return nil, errHostChanged
	}
	if err != nil {
		return nil, err
	}
	defer current.Close()
	pinned, err := parent.Stat()
	if err != nil {
		return nil, err
	}
	visible, err := current.Stat()
	if err == nil && !os.SameFile(pinned, visible) {
		err = errHostChanged
	}
	if err != nil {
		return nil, err
	}
	return info, nil
}

// info は、このアーカイブに選んだ版。Lstat から open までの間に項目が
// 置き換わったら、アーカイブを捨てて、作業ツリーを一覧し直す。
func archiveSnapshotEntry(ctx context.Context, writer *tar.Writer, source, name string, info fs.FileInfo) (bool, error) {
	if info.IsDir() {
		return false, nil // 追跡しているファイルがディレクトリに置き換わった
	}
	switch {
	case info.Mode()&os.ModeSymlink != 0:
		target, err := os.Readlink(source)
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.EINVAL) {
			return false, errHostChanged
		}
		if err != nil {
			return false, err
		}
		if err := stillHostVersion(source, info); err != nil {
			return false, err
		}
		if err := checkSnapshotLink(name, target); err != nil {
			return false, err
		}
		return true, writer.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeSymlink, Mode: 0o777, Linkname: target})
	case !info.Mode().IsRegular():
		return false, fmt.Errorf("unsupported file type %s", info.Mode().Type())
	}
	file, err := os.OpenFile(source, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ELOOP) {
		return false, errHostChanged
	}
	if err != nil {
		return false, err
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil {
		return false, err
	}
	if !opened.Mode().IsRegular() || !sameHostVersion(info, opened) {
		return false, errHostChanged
	}
	if err := writer.WriteHeader(&tar.Header{
		Name: name, Typeflag: tar.TypeReg, Size: opened.Size(), Mode: archivedMode(opened.Mode()),
	}); err != nil {
		return false, err
	}
	if _, err := io.CopyN(writer, snapshotReader{ctx: ctx, reader: file}, opened.Size()); err != nil {
		if errors.Is(err, io.EOF) {
			return false, errHostChanged // コピー中にファイルが切り詰められた
		}
		return false, err
	}
	after, err := file.Stat()
	if err != nil {
		return false, err
	}
	if !sameHostVersion(opened, after) {
		return false, errHostChanged
	}
	return true, stillHostVersion(source, opened)
}

func openSnapshotParent(root *os.File, name string) (*os.File, error) {
	parent := root
	dir := path.Dir(name)
	if dir == "." {
		return parent, nil
	}
	for _, part := range strings.Split(dir, "/") {
		fd, err := syscall.Openat(int(parent.Fd()), part, syscall.O_RDONLY|syscall.O_CLOEXEC|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
		if parent != root {
			parent.Close()
		}
		if err != nil {
			return nil, err
		}
		parent = os.NewFile(uintptr(fd), part)
		if err := checkCheckoutBoundary(parent); err != nil {
			parent.Close()
			return nil, err
		}
	}
	return parent, nil
}

var errNestedCheckout = fmt.Errorf("nested Git checkout: %w", errHostChanged)

func checkCheckoutBoundary(dir *os.File) error {
	_, err := os.Lstat(fmt.Sprintf("/proc/self/fd/%d/.git", dir.Fd()))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err == nil {
		return errNestedCheckout
	}
	return err
}

// RestoreSnapshot は、スナップショットを新しいディレクトリに戻し、取り込んだ
// 内容を、後の Diff の基準としてコミットする。VM の編集を利用者の開始時の
// ファイルと比べるのに、元の履歴は要らない。チェックアウトのディレクトリは
// 呼び出し側が持ち、エラーのときも含め、使い終えたら消す。
func RestoreSnapshot(ctx context.Context, archivePath, checkout string, log io.Writer) (string, error) {
	archive, err := os.Open(archivePath)
	if err != nil {
		return "", fmt.Errorf("open repository snapshot: %w", err)
	}
	defer archive.Close()
	if err := os.Mkdir(checkout, 0o700); err != nil {
		return "", fmt.Errorf("create snapshot checkout: %w", err)
	}
	if err := extractSnapshot(ctx, archive, checkout); err != nil {
		return "", fmt.Errorf("restore repository snapshot: %w", err)
	}
	if err := runGit(ctx, checkout, nil, log, log, "init", "--quiet", "--template="); err != nil {
		return "", fmt.Errorf("initialize snapshot checkout: %w", err)
	}
	if err := runGit(ctx, checkout, nil, log, log, "add", "--force", "--all", "--", "."); err != nil {
		return "", fmt.Errorf("stage snapshot baseline: %w", err)
	}
	if err := runGit(ctx, checkout, nil, log, log,
		"-c", "user.name=Avi", "-c", "user.email=avi@example.invalid", "-c", "commit.gpgSign=false",
		"commit", "--quiet", "--allow-empty", "-m", "Avi workspace snapshot"); err != nil {
		return "", fmt.Errorf("commit snapshot baseline: %w", err)
	}
	return gitOutput(ctx, checkout, log, "rev-parse", "--verify", "HEAD")
}

func extractSnapshot(ctx context.Context, archive io.Reader, checkout string) error {
	reader := tar.NewReader(snapshotReader{ctx: ctx, reader: archive})
	type link struct{ name, target string }
	var links []link
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		if err := checkSnapshotPath(header.Name); err != nil {
			return err
		}
		destination := filepath.Join(checkout, header.Name)
		if err := os.MkdirAll(filepath.Dir(destination), 0o700); err != nil {
			return err
		}
		switch header.Typeflag {
		case tar.TypeReg, tar.TypeRegA:
			if err := extractSnapshotFile(reader, destination, fs.FileMode(header.Mode)); err != nil {
				return fmt.Errorf("extract %q: %w", header.Name, err)
			}
		case tar.TypeSymlink:
			if err := checkSnapshotLink(header.Name, header.Linkname); err != nil {
				return fmt.Errorf("extract %q: %w", header.Name, err)
			}
			links = append(links, link{destination, header.Linkname})
		default:
			return fmt.Errorf("unsupported archive entry type %d for %q", header.Typeflag, header.Name)
		}
	}
	// シンボリックリンクがアーカイブの展開先を別のディレクトリへ向け直せない
	// よう、シンボリックリンクはすべて、ファイルとディレクトリを置き終えてから
	// 作る。
	for _, link := range links {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := os.Symlink(link.target, link.name); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func extractSnapshotFile(reader io.Reader, destination string, mode fs.FileMode) error {
	file, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err = io.Copy(file, reader); err == nil {
		// ワーカーの umask は、作成時にグループとその他の実行ビットを落とす。
		err = file.Chmod(fs.FileMode(archivedMode(mode)))
	}
	return errors.Join(err, file.Close())
}

func checkSnapshotPath(name string) error {
	if name == "" || name == "." || name == ".." || path.IsAbs(name) || path.Clean(name) != name || strings.HasPrefix(name, "../") {
		return fmt.Errorf("invalid snapshot path %q", name)
	}
	if excludedSnapshotPath(name) {
		return fmt.Errorf("excluded snapshot path %q", name)
	}
	return nil
}

func checkSnapshotLink(name, target string) error {
	resolved := path.Clean(path.Join(path.Dir(name), target))
	if target == "" || path.IsAbs(target) || resolved == ".." || strings.HasPrefix(resolved, "../") {
		return fmt.Errorf("symlink target %q is outside the snapshot", target)
	}
	// 普通の要素の後に親を指す要素（..）があると、前の要素自体がシンボリック
	// リンクなら、チェックアウトより上へたどれてしまう。
	seenName := false
	for _, part := range strings.Split(target, "/") {
		switch part {
		case "", ".":
		case "..":
			if seenName {
				return fmt.Errorf("symlink target %q traverses a parent after a path segment", target)
			}
		default:
			seenName = true
		}
	}
	return nil
}

func excludedSnapshotPath(name string) bool {
	parts := strings.Split(strings.ToLower(name), "/")
	for _, part := range parts {
		switch part {
		case ".git", ".git-credentials", ".netrc", ".credentials.json", ".claude.json", "secrets", ".secrets", ".aws", ".ssh", ".kube", ".gnupg":
			return true
		}
		if strings.HasPrefix(part, ".env.") || strings.HasSuffix(part, ".env") || strings.HasSuffix(part, ".key") ||
			strings.HasSuffix(part, ".pem") || strings.HasSuffix(part, ".p12") {
			return true
		}
	}
	// Avi が付ける一時名は大文字と小文字を区別して判定する。
	for _, part := range strings.Split(name, "/") {
		if aviScratchName(part) {
			return true
		}
	}
	base := parts[len(parts)-1]
	return len(parts) > 1 && ((base == "auth.json" && parts[len(parts)-2] == ".codex") ||
		(base == "config.json" && parts[len(parts)-2] == ".docker") ||
		(base == "hosts.yml" && parts[len(parts)-2] == "gh"))
}

// aviScratchName は、Avi が作業ツリーに作る一時ファイルや退避先の名前かを返す。
// 名前は、生成する形式どおりのものに限る。通常ファイルの一時名（os.CreateTemp）と
// 退避先（os.MkdirTemp）は10進数を、シンボリックリンクの一時名は32桁の16進数を
// 付ける。同じ接頭辞でも、利用者のファイル（.avi-sync-config や
// .avi-sync-deadbeef など）は除かない。
func aviScratchName(part string) bool {
	if rest, ok := strings.CutPrefix(part, ".avi-sync-"); ok {
		return decimalDigits(rest) || (len(rest) == 32 && strings.Trim(rest, "0123456789abcdef") == "")
	}
	if rest, ok := strings.CutPrefix(part, ".avi-held-"); ok {
		return decimalDigits(rest)
	}
	return false
}

func decimalDigits(s string) bool {
	return s != "" && strings.Trim(s, "0123456789") == ""
}

type snapshotReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r snapshotReader) Read(buffer []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(buffer)
}
