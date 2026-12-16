package gitjob

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"
)

// importBeforeApply は、テストが、確かめた後から書き込むまでの間に VM の版を
// 変えるのに使う。
var importBeforeApply func()

// ImportRecord は、取り込んだ 1 つのパスを Git に記録する版。Mode が 0 なら削除。
type ImportRecord struct {
	Mode   uint32
	Object string
	Path   string
}

// ImportOptions は、VM で手元の変更を取り込むときの設定。
type ImportOptions struct {
	// Writing は、ほかのプロセスがそのファイルを書き込み用に開いていれば true を
	// 返す。そのパスは書き換えない。nil なら調べない。
	Writing func(fs.FileInfo) bool
	// PatchLimit は、返す差分の上限のバイト数。超えたら差分を返さない。0 なら
	// 上限なし。
	PatchLimit int
}

// ImportResult は、VM で手元の変更を取り込んだ結果。
type ImportResult struct {
	// Baseline は、取り込んだ版を元の基準に足したコミット。Diff の基準にすると、
	// 取り込んだ差分は VM の変更に含まれない。
	Baseline string
	// Refused は、アーカイブの項目と同じ順で、書き込まなかった項目を示す。
	Refused []bool
	// Imported は、書き込んだパス。
	Imported []string
	// Records は、書き込んだ版。ProtectImported に渡す。
	Records []ImportRecord
	// Patch は、取り込む前の VM の版から、取り込んだ手元の版への差分。
	Patch []byte
	// PatchOmitted は、差分が PatchLimit を超えたので Patch を空にしたことを表す。
	PatchOmitted bool
}

type importItem struct {
	name, expect string
	kind         byte        // tar.TypeReg、tar.TypeSymlink、削除なら 0
	executable   fs.FileMode // 通常ファイルの実行権限のビット
	content      string      // 書き込む版の中身（シンボリックリンクならリンク先）を置いた作業用のファイル
}

// ImportHostChanges は、PrepareImport が作ったアーカイブを、VM のチェックアウトに
// 書き込む。各パスは、VM の今の版がアーカイブの示す版と同じで、VM 側に
// ステージ済みの変更がなく、ほかのプロセスが書き込み用に開いていないときだけ
// 書き換える。Git に記録する版は、作業ツリーを読み直さず、アーカイブの中身から
// 作る。書き込みの途中で失敗したら、それまでに書き換えたパスを VM の版に戻し、
// 何も取り込まなかったものとしてエラーを返す。書き込みの間は、呼び出し側で
// VM のほかのプロセスを止めておくこと。
func ImportHostChanges(ctx context.Context, checkout, baseline, archivePath string, opts ImportOptions, log io.Writer) (ImportResult, error) {
	result := ImportResult{Baseline: baseline}
	work, err := os.MkdirTemp(filepath.Dir(checkout), "avi-import-")
	if err != nil {
		return result, fmt.Errorf("create import directory: %w", err)
	}
	if strings.ContainsRune(work, '\n') {
		os.Remove(work)
		return result, fmt.Errorf("import directory %q contains a newline", work)
	}
	keepWork := false
	defer func() {
		if !keepWork {
			os.RemoveAll(work)
		}
	}()
	items, err := readImportArchive(ctx, archivePath, work)
	if err != nil {
		return result, err
	}
	result.Refused = make([]bool, len(items))
	root, err := os.Open(checkout)
	if err != nil {
		return result, err
	}
	defer root.Close()
	staged, err := listStaged(ctx, checkout, log)
	if err != nil {
		return result, fmt.Errorf("list staged VM changes: %w", err)
	}

	// 1 回目は、VM の版を確かめ、書き換える前の版の中身を写す。削除はアーカイブの
	// 先頭にあるので、追加を調べる時点で、同じ取り込みで消すパスはわかっている。
	deleting := make(map[string]bool)
	before := make(map[int]fileVersion)
	accepted := 0
	for i, item := range items {
		ok, current, err := examineImport(ctx, root, item, filepath.Join(work, fmt.Sprintf("before-%d", i)), staged, deleting, opts.Writing)
		if err != nil {
			return result, err
		}
		if !ok {
			result.Refused[i] = true
			continue
		}
		accepted++
		if item.kind == 0 {
			deleting[item.name] = true
		}
		if current.kind != 0 {
			before[i] = current
		}
	}
	if accepted == 0 {
		return result, ctx.Err()
	}

	// 書き込む前に、Git に記録するものをすべて作っておく。
	var files []string
	for i, item := range items {
		if result.Refused[i] {
			continue
		}
		if _, ok := before[i]; ok {
			files = append(files, filepath.Join(work, fmt.Sprintf("before-%d", i)))
		}
		if item.kind != 0 {
			files = append(files, item.content)
		}
	}
	objects, err := hashObjects(ctx, checkout, files, log)
	if err != nil {
		return result, fmt.Errorf("store imported versions: %w", err)
	}
	zero := strings.Repeat("0", len(baseline))
	var beforeRecords, afterRecords []ImportRecord
	for i, item := range items {
		if result.Refused[i] {
			continue
		}
		if v, ok := before[i]; ok {
			beforeRecords = append(beforeRecords, ImportRecord{Mode: gitMode(v.kind, v.executable), Object: objects[0], Path: item.name})
			objects = objects[1:]
		}
		record := ImportRecord{Object: zero, Path: item.name}
		if item.kind != 0 {
			record.Mode, record.Object = gitMode(item.kind, item.executable), objects[0]
			objects = objects[1:]
		}
		result.Records = append(result.Records, record)
		afterRecords = append(afterRecords, record)
	}
	index := filepath.Join(work, "index")
	treeBefore, err := treeWith(ctx, checkout, index, "", beforeRecords, log)
	if err != nil {
		return result, fmt.Errorf("record VM versions before import: %w", err)
	}
	treeAfter, err := treeWith(ctx, checkout, index, "", withoutDeletions(afterRecords), log)
	if err != nil {
		return result, fmt.Errorf("record imported versions: %w", err)
	}
	var patch bytes.Buffer
	if err := runGit(ctx, checkout, nil, &patch, log,
		"diff", "--binary", "--full-index", "--no-ext-diff", "--no-textconv", "--no-color", "--no-renames",
		"--src-prefix=a/", "--dst-prefix=b/", treeBefore, treeAfter, "--",
	); err != nil {
		return result, fmt.Errorf("write imported host changes: %w", err)
	}
	if opts.PatchLimit > 0 && patch.Len() > opts.PatchLimit {
		result.PatchOmitted = true
	} else {
		result.Patch = patch.Bytes()
	}
	next, err := commitWith(ctx, checkout, index, baseline, result.Records, log)
	if err != nil {
		return result, fmt.Errorf("advance VM baseline: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}

	// 2 回目に書き込む。書き換えるパスの VM の版は作業用のディレクトリへ退けて
	// おき、途中で失敗したら戻す。ここからは取り消しで止めない。
	if importBeforeApply != nil {
		importBeforeApply()
	}
	var applied []importPlacement
	var applyErr error
	for i, item := range items {
		if result.Refused[i] {
			continue
		}
		placement, err := applyImport(context.WithoutCancel(ctx), root, work, i, item)
		applied = append(applied, placement)
		if err != nil {
			applyErr = fmt.Errorf("import host version of %q: %w", item.name, err)
			break
		}
	}
	if applyErr != nil {
		if err := rollbackImport(root, applied); err != nil {
			keepWork = true
			return result, fmt.Errorf("%w; restoring the VM versions failed, and they are kept in %q: %v", applyErr, work, err)
		}
		return result, fmt.Errorf("%w; the VM versions were restored", applyErr)
	}
	for i, item := range items {
		if !result.Refused[i] {
			result.Imported = append(result.Imported, item.name)
		}
	}
	result.Baseline = next
	return result, nil
}

// readImportArchive は、書き込む前にアーカイブ全体を検証し、書き込む版の中身を
// work に取り出す。
func readImportArchive(ctx context.Context, archivePath, work string) ([]importItem, error) {
	f, err := os.Open(archivePath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	reader := tar.NewReader(snapshotReader{ctx, f})
	seen := make(map[string]bool)
	var items []importItem
	for {
		h, err := reader.Next()
		if errors.Is(err, io.EOF) {
			return items, ctx.Err()
		}
		if err != nil {
			return nil, err
		}
		if err := checkSnapshotPath(h.Name); err != nil {
			return nil, err
		}
		if seen[h.Name] {
			return nil, fmt.Errorf("duplicate import path %q", h.Name)
		}
		seen[h.Name] = true
		item := importItem{name: h.Name, expect: h.PAXRecords[importExpectRecord]}
		if item.expect == "" {
			return nil, fmt.Errorf("import entry %q has no expected VM version", h.Name)
		}
		var contents io.Reader
		switch {
		case h.Typeflag == tar.TypeDir && h.PAXRecords[importDeleteRecord] != "":
		case h.Typeflag == tar.TypeReg:
			item.kind, item.executable, contents = tar.TypeReg, fs.FileMode(h.Mode)&0o111, reader
		case h.Typeflag == tar.TypeSymlink:
			if err := checkSnapshotLink(h.Name, h.Linkname); err != nil {
				return nil, err
			}
			item.kind, contents = tar.TypeSymlink, strings.NewReader(h.Linkname)
		default:
			return nil, fmt.Errorf("unsupported import entry type %d for %q", h.Typeflag, h.Name)
		}
		if contents != nil {
			item.content = filepath.Join(work, fmt.Sprintf("after-%d", len(items)))
			if err := writeNewFile(item.content, contents); err != nil {
				return nil, fmt.Errorf("extract import entry %q: %w", h.Name, err)
			}
		}
		items = append(items, item)
	}
}

func writeNewFile(name string, contents io.Reader) error {
	f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, contents)
	return errors.Join(err, f.Close())
}

// examineImport は、item を書き換えてよいかを返す。VM に書き換える前の版が
// あれば、その中身を file に写し、版を current で返す。
func examineImport(ctx context.Context, root *os.File, item importItem, file string, staged stagedSet, deleting map[string]bool, writing func(fs.FileInfo) bool) (ok bool, current fileVersion, err error) {
	if staged.conflicts(item.name) {
		// エージェントがステージした変更を、インデックスの更新で消さない。
		return false, current, nil
	}
	none := importVersion(fileVersion{})
	if item.expect == none && ancestorIn(item.name, deleting) {
		// 親のファイルやシンボリックリンクは、同じ取り込みで先に消す。書き込む直前に
		// 確かめ直す。
		return true, current, nil
	}
	parent, err := mirrorParent(root, item.name, false)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return item.expect == none, current, nil
	case err != nil:
		// 親が通常ファイルやシンボリックリンクになった、入れ子のチェックアウトの中など。
		return false, current, nil
	}
	if parent != root {
		defer parent.Close()
	}
	entry := fmt.Sprintf("/proc/self/fd/%d/%s", parent.Fd(), path.Base(item.name))
	info, err := os.Lstat(entry)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return item.expect == none, current, nil
	case err != nil:
		return false, current, err
	case info.IsDir():
		// 手元でディレクトリをファイルに置き換えた。中のファイルをすべて同じ取り込みで
		// 消すなら、空になったディレクトリをファイルに置き換えられる。
		return item.expect == none && onlyDeletionsUnder(entry, item.name, deleting), current, nil
	case info.Mode().IsRegular() && writing != nil && writing(info):
		return false, current, nil
	case !info.Mode().IsRegular() && info.Mode()&fs.ModeSymlink == 0:
		return false, current, nil
	}
	out, err := os.OpenFile(file, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return false, current, err
	}
	current, _, err = hostVersionTo(ctx, entry, out)
	if err == nil && current.kind == tar.TypeSymlink {
		_, err = io.WriteString(out, current.target)
	}
	if err := errors.Join(err, out.Close()); err != nil {
		os.Remove(file)
		if errors.Is(err, errHostChanged) {
			return false, fileVersion{}, nil
		}
		return false, fileVersion{}, err
	}
	if importVersion(current) != item.expect {
		os.Remove(file)
		return false, fileVersion{}, nil
	}
	return true, current, nil
}

func ancestorIn(name string, set map[string]bool) bool {
	for dir := path.Dir(name); dir != "."; dir = path.Dir(dir) {
		if set[dir] {
			return true
		}
	}
	return false
}

// onlyDeletionsUnder は、ディレクトリ dir（チェックアウトでの名前は name）の中が、
// deleting にあるファイルとディレクトリだけかを返す。
func onlyDeletionsUnder(dir, name string, deleting map[string]bool) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		child := path.Join(name, e.Name())
		if e.IsDir() {
			if !onlyDeletionsUnder(filepath.Join(dir, e.Name()), child, deleting) {
				return false
			}
		} else if !deleting[child] {
			return false
		}
	}
	return true
}

// stagedSet は、インデックスが HEAD と違うパスと、その親ディレクトリ。
type stagedSet struct{ paths, dirs map[string]bool }

func (s stagedSet) conflicts(name string) bool {
	return s.paths[name] || s.dirs[name] || ancestorIn(name, s.paths)
}

// listStaged は、エージェントがステージした変更のあるパスを返す。HEAD がなければ、
// インデックスのすべてのパスを返す。
func listStaged(ctx context.Context, checkout string, log io.Writer) (stagedSet, error) {
	set := stagedSet{paths: make(map[string]bool), dirs: make(map[string]bool)}
	args := []string{"ls-files", "-z", "--cached"}
	if _, err := gitOutput(ctx, checkout, io.Discard, "rev-parse", "--verify", "--quiet", "HEAD^{commit}"); err == nil {
		args = []string{"diff-index", "--cached", "--name-only", "-z", "--no-renames", "HEAD", "--"}
	} else if ctx.Err() != nil {
		return set, ctx.Err()
	}
	var out bytes.Buffer
	if err := runGit(ctx, checkout, nil, &out, log, args...); err != nil {
		return set, err
	}
	for _, name := range strings.Split(strings.TrimSuffix(out.String(), "\x00"), "\x00") {
		if name == "" {
			continue
		}
		set.paths[name] = true
		for dir := path.Dir(name); dir != "."; dir = path.Dir(dir) {
			set.dirs[dir] = true
		}
	}
	return set, nil
}

// gitMode は、Git と同じく、所有者の実行権限で実行可能かを決める。
func gitMode(kind byte, executable fs.FileMode) uint32 {
	switch {
	case kind == tar.TypeSymlink:
		return 0o120000
	case executable&0o100 != 0:
		return 0o100755
	default:
		return 0o100644
	}
}

func withoutDeletions(records []ImportRecord) []ImportRecord {
	var out []ImportRecord
	for _, r := range records {
		if r.Mode != 0 {
			out = append(out, r)
		}
	}
	return out
}

// hashObjects は、files の中身を、フィルターを通さずにオブジェクトとして保存し、
// 同じ順で ID を返す。
func hashObjects(ctx context.Context, checkout string, files []string, log io.Writer) ([]string, error) {
	if len(files) == 0 {
		return nil, nil
	}
	var out bytes.Buffer
	input := strings.NewReader(strings.Join(files, "\n") + "\n")
	if err := runGitInput(ctx, checkout, nil, input, &out, log, "hash-object", "-w", "--no-filters", "--stdin-paths"); err != nil {
		return nil, err
	}
	var objects []string
	scanner := bufio.NewScanner(&out)
	for scanner.Scan() {
		objects = append(objects, scanner.Text())
	}
	if len(objects) != len(files) {
		return nil, fmt.Errorf("git hash-object returned %d objects for %d files", len(objects), len(files))
	}
	return objects, nil
}

func indexInfo(records []ImportRecord) io.Reader {
	var b strings.Builder
	for _, r := range records {
		fmt.Fprintf(&b, "%o %s\t%s\x00", r.Mode, r.Object, r.Path)
	}
	return strings.NewReader(b.String())
}

// treeWith は、base（空なら空のツリー）に records を足したツリーを、一時インデックス
// index で作る。
func treeWith(ctx context.Context, checkout, index, base string, records []ImportRecord, log io.Writer) (string, error) {
	env := []string{"GIT_INDEX_FILE=" + index}
	os.Remove(index)
	readTree := []string{"read-tree", "--empty"}
	if base != "" {
		readTree = []string{"read-tree", base}
	}
	if err := runGit(ctx, checkout, env, log, log, readTree...); err != nil {
		return "", err
	}
	if len(records) != 0 {
		if err := runGitInput(ctx, checkout, env, indexInfo(records), log, log, "update-index", "-z", "--index-info"); err != nil {
			return "", err
		}
	}
	var out bytes.Buffer
	if err := runGit(ctx, checkout, env, &out, log, "write-tree"); err != nil {
		return "", err
	}
	return strings.TrimSpace(out.String()), nil
}

// commitWith は、parent のツリーに records を足したコミットを作る。
func commitWith(ctx context.Context, checkout, index, parent string, records []ImportRecord, log io.Writer) (string, error) {
	tree, err := treeWith(ctx, checkout, index, parent, records, log)
	if err != nil {
		return "", err
	}
	return gitOutput(ctx, checkout, log,
		"-c", "user.name=Avi", "-c", "user.email=avi@example.invalid", "-c", "commit.gpgSign=false",
		"commit-tree", tree, "-p", parent, "-m", "Avi: import host changes")
}

// importPlacement は、1 つのパスへの書き込みで変えたこと。
type importPlacement struct {
	name   string
	backup string      // 退けた VM の版。"" なら退けていない
	placed fs.FileInfo // 置いた取り込みの版。nil なら置いていない
}

// applyImport は、確かめ直したうえで、item を書き込む。VM の版は work へ移して残す。
func applyImport(ctx context.Context, root *os.File, work string, i int, item importItem) (importPlacement, error) {
	p := importPlacement{name: item.name}
	if !checkoutHasVersion(ctx, root, item.name, item.expect) {
		return p, errors.New("the VM version changed during the import")
	}
	backup := filepath.Join(work, fmt.Sprintf("backup-%d", i))
	if item.kind == 0 {
		parent, err := mirrorParent(root, item.name, false)
		if err != nil {
			return p, err
		}
		if parent != root {
			defer parent.Close()
		}
		if err := os.Rename(fmt.Sprintf("/proc/self/fd/%d/%s", parent.Fd(), path.Base(item.name)), backup); err != nil {
			return p, err
		}
		p.backup = backup
		pruneEmptyParents(root, item.name, parent)
		return p, nil
	}
	parent, err := mirrorParent(root, item.name, true)
	if err != nil {
		return p, err
	}
	if parent != root {
		defer parent.Close()
	}
	entry := fmt.Sprintf("/proc/self/fd/%d/%s", parent.Fd(), path.Base(item.name))
	if info, err := os.Lstat(entry); err == nil {
		if info.IsDir() {
			// 中身は同じ取り込みで消してある。空でなければ失敗する。
			if err := syscall.Rmdir(entry); err != nil {
				return p, err
			}
		} else {
			if err := os.Rename(entry, backup); err != nil {
				return p, err
			}
			p.backup = backup
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return p, err
	}
	source := item.content
	if item.kind == tar.TypeSymlink {
		target, err := os.ReadFile(item.content)
		if err != nil {
			return p, err
		}
		source = filepath.Join(work, fmt.Sprintf("link-%d", i))
		if err := os.Symlink(string(target), source); err != nil {
			return p, err
		}
	} else if err := os.Chmod(source, fs.FileMode(archivedMode(item.executable))); err != nil {
		return p, err
	}
	// 退けた後に同じ名前を作られていたら、上書きせずに失敗する。
	if err := os.Link(source, entry); err != nil {
		return p, err
	}
	os.Remove(source)
	placed, err := os.Lstat(entry)
	if err != nil {
		return p, err
	}
	p.placed = placed
	return p, nil
}

// rollbackImport は、書き込んだパスを、退けておいた VM の版に戻す。
func rollbackImport(root *os.File, applied []importPlacement) error {
	var errs []error
	for i := len(applied) - 1; i >= 0; i-- {
		p := applied[i]
		if p.placed != nil {
			if err := removePlaced(root, p); err != nil {
				errs = append(errs, fmt.Errorf("remove imported %q: %w", p.name, err))
				continue // VM の版は退避先に残す
			}
		}
		if p.backup == "" {
			continue
		}
		parent, err := mirrorParent(root, p.name, true)
		if err != nil {
			errs = append(errs, fmt.Errorf("restore %q: %w", p.name, err))
			continue
		}
		entry := fmt.Sprintf("/proc/self/fd/%d/%s", parent.Fd(), path.Base(p.name))
		if err := os.Link(p.backup, entry); err != nil {
			errs = append(errs, fmt.Errorf("restore %q: %w", p.name, err))
		} else {
			os.Remove(p.backup)
		}
		if parent != root {
			parent.Close()
		}
	}
	return errors.Join(errs...)
}

func removePlaced(root *os.File, p importPlacement) error {
	parent, err := mirrorParent(root, p.name, false)
	if err != nil {
		return err
	}
	if parent != root {
		defer parent.Close()
	}
	entry := fmt.Sprintf("/proc/self/fd/%d/%s", parent.Fd(), path.Base(p.name))
	current, err := os.Lstat(entry)
	if err != nil {
		return err
	}
	if !os.SameFile(current, p.placed) {
		return errors.New("the path changed after the import wrote it")
	}
	if err := os.Remove(entry); err != nil {
		return err
	}
	if p.backup == "" {
		pruneEmptyParents(root, p.name, parent)
	}
	return nil
}

// checkoutHasVersion は、シンボリックリンクの親や入れ子のチェックアウトに
// 入らずに、チェックアウトの name の今の版が expect かを返す。ディレクトリは、
// ファイルがないものとして扱う。
func checkoutHasVersion(ctx context.Context, root *os.File, name, expect string) bool {
	parent, err := mirrorParent(root, name, false)
	var current fileVersion
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return false
	default:
		if parent != root {
			defer parent.Close()
		}
		entry := fmt.Sprintf("/proc/self/fd/%d/%s", parent.Fd(), path.Base(name))
		if info, err := os.Lstat(entry); err == nil && info.IsDir() {
			return expect == importVersion(fileVersion{})
		}
		current, _, err = hostVersion(ctx, entry)
		if err != nil {
			return false
		}
	}
	return importVersion(current) == expect
}

// ProtectImported は、取り込んだ版を VM のリポジトリの HEAD にコミットし、
// インデックスのそのパスも同じ版にする。エージェントが git checkout などで
// 作業ツリーを HEAD やインデックスに戻しても、取り込んだ手元の編集を戻さない
// ようにする。エージェントがステージした変更のあるパスは、エージェントのものと
// して残す。baseline は終了時のパッチの基準で、Git の gc が消さないよう参照に
// 置く。失敗したら HEAD を元に戻すので、同じ records でやり直せる。
func ProtectImported(ctx context.Context, checkout, baseline string, records []ImportRecord, log io.Writer) error {
	if err := runGit(ctx, checkout, nil, log, log, "update-ref", "refs/avi/baseline", baseline); err != nil {
		return fmt.Errorf("record the VM baseline: %w", err)
	}
	if len(records) == 0 {
		return nil
	}
	head, err := gitOutput(ctx, checkout, log, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return fmt.Errorf("find the VM HEAD: %w", err)
	}
	staged, err := listStaged(ctx, checkout, log)
	if err != nil {
		return fmt.Errorf("list staged VM changes: %w", err)
	}
	var kept []ImportRecord
	for _, r := range records {
		if staged.conflicts(r.Path) {
			fmt.Fprintf(log, "keep the staged VM change to %q instead of the imported host version\n", r.Path)
			continue
		}
		kept = append(kept, r)
	}
	if len(kept) == 0 {
		return nil
	}
	work, err := os.MkdirTemp(filepath.Dir(checkout), "avi-protect-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)
	index := filepath.Join(work, "index")
	tree, err := treeWith(ctx, checkout, index, head, kept, log)
	if err != nil {
		return fmt.Errorf("commit imported host changes in the VM: %w", err)
	}
	headTree, err := gitOutput(ctx, checkout, log, "rev-parse", "--verify", "HEAD^{tree}")
	if err != nil {
		return fmt.Errorf("find the VM HEAD: %w", err)
	}
	commit := ""
	if tree != headTree {
		if commit, err = gitOutput(ctx, checkout, log,
			"-c", "user.name=Avi", "-c", "user.email=avi@example.invalid", "-c", "commit.gpgSign=false",
			"commit-tree", tree, "-p", head, "-m", "Avi: import host changes"); err != nil {
			return fmt.Errorf("commit imported host changes in the VM: %w", err)
		}
		if err := runGit(ctx, checkout, nil, log, log, "-c", "user.name=Avi", "-c", "user.email=avi@example.invalid",
			"update-ref", "-m", "Avi: import host changes", "HEAD", commit, head); err != nil {
			return fmt.Errorf("commit imported host changes in the VM: %w", err)
		}
	}
	if err := runGitInput(ctx, checkout, nil, indexInfo(kept), log, log, "update-index", "-z", "--index-info"); err != nil {
		err = fmt.Errorf("record imported host changes in the VM index: %w", err)
		if commit != "" {
			// HEAD だけが進むと、インデックスの古い版が、取り込んだ版を戻すステージ済みの
			// 変更に見える。
			if undo := runGit(context.WithoutCancel(ctx), checkout, nil, log, log, "-c", "user.name=Avi", "-c", "user.email=avi@example.invalid",
				"update-ref", "-m", "Avi: undo import commit", "HEAD", head, commit); undo != nil {
				err = errors.Join(err, fmt.Errorf("restore the VM HEAD: %w", undo))
			}
		}
		return err
	}
	return nil
}
