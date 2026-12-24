package gitjob

import (
	"archive/tar"
	"bytes"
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
	"strconv"
	"strings"
	"syscall"
)

// importBeforeApply は、テストが、確かめた後から書き込むまでの間に VM の版を
// 変えるのに使う。importBeforePlace は、テストが、取り込む版を置く直前に
// 失敗させるのに使う。
var (
	importBeforeApply func()
	importBeforePlace func(name, source string)
)

// importRecord は、取り込んだ 1 つのパスを Git に記録する版。mode が 0 なら削除。
type importRecord struct {
	mode   uint32
	object string
	path   string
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
	// Staged は、Refused のうち、VM でステージした変更があるために書き込まな
	// かった項目を示す。
	Staged []bool
	// Imported は、書き込んだ（追加または編集した）パス。
	Imported []string
	// Removed は、削除したパス。
	Removed []string
	// NewlyIgnored は、取り込んだ .gitignore のために無視対象になった、VM の
	// 未追跡ファイル。共有済みのファイルと同じく、終了時のパッチとスナップショット
	// に含め続ける。
	NewlyIgnored []string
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

// ErrImportNotRestored は、取り込みに失敗した後、書き換えた VM の版を元に戻せ
// なかったことを表す。戻せなかった版は、チェックアウトの外の作業用のディレクトリ
// に残る。
var ErrImportNotRestored = errors.New("restoring the VM versions failed")

// ImportHostChanges は、PrepareImport が作ったアーカイブを、VM のチェックアウトに
// 書き込む。各パスは、VM の今の版がアーカイブの示す版と同じで、VM 側に
// ステージ済みの変更がなく、ほかのプロセスが書き込み用に開いていないときだけ
// 書き換える。書き込んだ版は、VM のリポジトリの HEAD にコミットし、インデックスの
// そのパスも同じ版にする。Git に記録する版は、作業ツリーを読み直さず、アーカイブ
// の中身から、git add と同じく書き込んだ後の .gitattributes に従って作る。途中で
// 失敗したら、書き換えたパスと HEAD を元に戻し、何も取り込まなかったものとして
// エラーを返す。その間は、呼び出し側で VM のほかのプロセスを止めておくこと。
func ImportHostChanges(ctx context.Context, checkout, baseline, archivePath string, opts ImportOptions, log io.Writer) (ImportResult, error) {
	result := ImportResult{Baseline: baseline}
	work, err := os.MkdirTemp(filepath.Dir(checkout), "avi-import-")
	if err != nil {
		return result, fmt.Errorf("create import directory: %w", err)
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
	result.Staged = make([]bool, len(items))
	root, err := os.Open(checkout)
	if err != nil {
		return result, err
	}
	defer root.Close()
	// VM のリポジトリに設定された外部のフィルターは、取り込みの間は動かさない。
	// ほかのプロセスを止めている間に、チェックアウトを書き換えられないように
	// する。インデックスを書く Git のコマンドも、作業ツリーを読み直すときに
	// フィルターを動かすので、取り込みのすべての Git のコマンドに設定を渡す。
	filters, err := disabledFilters(ctx, checkout, nil, log)
	if err != nil {
		return result, fmt.Errorf("read VM Git filters: %w", err)
	}
	ctx = withGitConfig(ctx, filters)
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
		if staged.conflicts(item.name) {
			// エージェントがステージした変更を、インデックスの更新で消さない。
			// 作業ツリーだけに取り込むと、インデックスから戻したときに手元の
			// 編集が消えるので、作業ツリーにも取り込まない。
			result.Refused[i], result.Staged[i] = true, true
			continue
		}
		ok, current, err := examineImport(ctx, root, item, filepath.Join(work, fmt.Sprintf("before-%d", i)), deleting, opts.Writing)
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

	// 取り込む前の VM の版は、今の .gitattributes で記録する。
	var beforeInputs []hashInput
	var beforeVersions []fileVersion
	for i, item := range items {
		if v, ok := before[i]; ok && !result.Refused[i] {
			beforeInputs = append(beforeInputs, hashInput{file: filepath.Join(work, fmt.Sprintf("before-%d", i)), path: item.name, link: v.kind == tar.TypeSymlink})
			beforeVersions = append(beforeVersions, v)
		}
	}
	objects, err := hashObjects(ctx, checkout, beforeInputs, log)
	if err != nil {
		return result, fmt.Errorf("store VM versions before import: %w", err)
	}
	var beforeRecords []importRecord
	for i, in := range beforeInputs {
		beforeRecords = append(beforeRecords, importRecord{gitMode(beforeVersions[i].kind, beforeVersions[i].executable), objects[i], in.path})
	}
	// .gitignore を書き換えると、前のコマンドが残したプロセスが作ったまま、まだ
	// ホストへ反映していないファイルが無視対象になりうる。書き込む前の未追跡の
	// ファイルを覚えておき、後で比べる。
	var untrackedBefore []string
	if changesIgnoreRules(items, result.Refused) {
		if untrackedBefore, err = untrackedFiles(ctx, checkout, log); err != nil {
			return result, fmt.Errorf("list untracked VM files before import: %w", err)
		}
	}
	// .gitattributes を書き換えると、VM で触っていないファイルの git add の結果も
	// 変わりうる。書き込む前の作業ツリーを今の属性で記録しておき、後で比べる。
	var worktreeBefore string
	if changesAttributes(items, result.Refused) {
		if worktreeBefore, err = worktreeTree(ctx, checkout, filepath.Join(work, "worktree-index"), baseline, log); err != nil {
			return result, fmt.Errorf("record the VM worktree before import: %w", err)
		}
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}

	// 2 回目に書き込む。書き換えるパスの VM の版は作業用のディレクトリへ退けて
	// おき、途中で失敗したら戻す。
	if importBeforeApply != nil {
		importBeforeApply()
	}
	var applied []importPlacement
	var applyErr error
	for i, item := range items {
		if result.Refused[i] {
			continue
		}
		// 期限を過ぎたら、ここまでの書き込みを戻して終える。1 つのパスの書き込み
		// は途中で止めない。
		if err := ctx.Err(); err != nil {
			applyErr = err
			break
		}
		placement, err := applyImport(context.WithoutCancel(ctx), root, work, i, item)
		applied = append(applied, placement)
		if err != nil {
			applyErr = fmt.Errorf("import host version of %q: %w", item.name, err)
			break
		}
	}
	// 新たに無視対象になったファイルは、Git に記録する前に調べる。調べられなければ、
	// Git の記録を変えずに書き込みを戻せる。
	if applyErr == nil && untrackedBefore != nil {
		result.NewlyIgnored, applyErr = newlyIgnored(ctx, checkout, untrackedBefore, log)
	}
	var next string
	if applyErr == nil {
		// 書き込んだ後の .gitattributes で記録し、HEAD とインデックスに入れる。
		// 記録できなければ、取り込みもやめる。取り込んだのに記録していない版は、
		// エージェントの git checkout などで戻ってしまう。
		next, applyErr = recordImport(ctx, checkout, work, baseline, worktreeBefore, items, result.Refused, beforeRecords, opts.PatchLimit, &result, log)
	}
	if applyErr != nil {
		result.Patch, result.PatchOmitted = nil, false
		if err := rollbackImport(root, applied); err != nil {
			keepWork = true
			return result, fmt.Errorf("%w; %w, and they are kept in %q: %v", applyErr, ErrImportNotRestored, work, err)
		}
		return result, fmt.Errorf("%w; the VM versions were restored", applyErr)
	}
	for i, item := range items {
		switch {
		case result.Refused[i]:
		case item.kind == 0:
			result.Removed = append(result.Removed, item.name)
		default:
			result.Imported = append(result.Imported, item.name)
		}
	}
	result.Baseline = next
	return result, nil
}

// recordImport は、書き込んだ版をオブジェクトにし、取り込みの差分を result に
// 入れ、終了時のパッチの基準を進めたコミットを返す。書き込んだ版も HEAD と
// インデックスに記録する。worktreeBefore は、.gitattributes を書き換えたときの、
// 書き込む前の作業ツリーの木。
func recordImport(ctx context.Context, checkout, work, baseline, worktreeBefore string, items []importItem, refused []bool, beforeRecords []importRecord, patchLimit int, result *ImportResult, log io.Writer) (string, error) {
	var inputs []hashInput
	for i, item := range items {
		if !refused[i] && item.kind != 0 {
			inputs = append(inputs, hashInput{file: item.content, path: item.name, link: item.kind == tar.TypeSymlink})
		}
	}
	objects, err := hashObjects(ctx, checkout, inputs, log)
	if err != nil {
		return "", fmt.Errorf("store imported versions: %w", err)
	}
	zero := strings.Repeat("0", len(baseline))
	var records []importRecord
	for i, item := range items {
		if refused[i] {
			continue
		}
		record := importRecord{0, zero, item.name}
		if item.kind != 0 {
			record.mode, record.object = gitMode(item.kind, item.executable), objects[0]
			objects = objects[1:]
		}
		records = append(records, record)
	}
	index := filepath.Join(work, "index")
	treeBefore, err := treeWith(ctx, checkout, index, "", beforeRecords, log)
	if err != nil {
		return "", fmt.Errorf("record VM versions before import: %w", err)
	}
	treeAfter, err := treeWith(ctx, checkout, index, "", withoutDeletions(records), log)
	if err != nil {
		return "", fmt.Errorf("record imported versions: %w", err)
	}
	// 差分は上限まで持ち、超えたら捨てて残りを読み流す。
	patch := &limitedBuffer{limit: patchLimit}
	if err := runGit(ctx, checkout, nil, patch, log,
		"diff", "--binary", "--full-index", "--no-ext-diff", "--no-textconv", "--no-color", "--no-renames",
		"--src-prefix=a/", "--dst-prefix=b/", treeBefore, treeAfter, "--",
	); err != nil {
		return "", fmt.Errorf("write imported host changes: %w", err)
	}
	if patch.overflow {
		result.PatchOmitted = true
	} else {
		result.Patch = patch.buf.Bytes()
	}
	baselineRecords := records
	if worktreeBefore != "" {
		renormalized, err := renormalizedRecords(ctx, checkout, filepath.Join(work, "worktree-index"), baseline, worktreeBefore, items, refused, log)
		if err != nil {
			return "", fmt.Errorf("apply imported Git attributes to the VM baseline: %w", err)
		}
		baselineRecords = append(slices.Clip(records), renormalized...)
	}
	next, err := commitWith(ctx, checkout, index, baseline, baselineRecords, log)
	if err != nil {
		return "", fmt.Errorf("advance VM baseline: %w", err)
	}
	if err := protectImport(ctx, checkout, next, records, filepath.Join(work, "protect-index"), log); err != nil {
		return "", err
	}
	return next, nil
}

// disabledFilters は、チェックアウトのリポジトリの設定にある外部のフィルター
// （filter.<名前>.clean など）を、すべて無効にする設定を返す。改行の正規化など、
// Git の組み込みの変換は残る。
func disabledFilters(ctx context.Context, checkout string, env []string, log io.Writer) ([][2]string, error) {
	var out bytes.Buffer
	err := runGit(ctx, checkout, env, &out, log, "config", "--name-only", "-z", "--get-regexp", `^filter\.`)
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return nil, nil // 設定がない
	}
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool)
	var config [][2]string
	for _, key := range strings.Split(out.String(), "\x00") {
		name, ok := strings.CutPrefix(key, "filter.")
		i := strings.LastIndexByte(name, '.')
		if !ok || i <= 0 || seen[name[:i]] {
			continue
		}
		name = name[:i]
		seen[name] = true
		for _, setting := range [][2]string{{"clean", ""}, {"smudge", ""}, {"process", ""}, {"required", "false"}} {
			config = append(config, [2]string{"filter." + name + "." + setting[0], setting[1]})
		}
	}
	return config, nil
}

// changesAttributes は、取り込む項目に .gitattributes があるかを返す。
func changesAttributes(items []importItem, refused []bool) bool {
	return importsFileNamed(items, refused, ".gitattributes")
}

// changesIgnoreRules は、取り込む項目に .gitignore があるかを返す。
func changesIgnoreRules(items []importItem, refused []bool) bool {
	return importsFileNamed(items, refused, ".gitignore")
}

func importsFileNamed(items []importItem, refused []bool, base string) bool {
	for i, item := range items {
		if !refused[i] && path.Base(item.name) == base {
			return true
		}
	}
	return false
}

// untrackedFiles は、無視対象でない未追跡のファイルを返す。スナップショットと
// 同じく、グローバルな無視規則にも従う。入れ子のリポジトリは含めない。
func untrackedFiles(ctx context.Context, checkout string, log io.Writer) ([]string, error) {
	out, err := listUntracked(ctx, checkout, log)
	if err != nil {
		return nil, err
	}
	files := []string{}
	for _, name := range strings.Split(string(out), "\x00") {
		if name != "" && !strings.HasSuffix(name, "/") {
			files = append(files, name)
		}
	}
	return files, nil
}

// newlyIgnored は、before にあった未追跡のファイルのうち、今は無視対象になって
// いるものを返す。
func newlyIgnored(ctx context.Context, checkout string, before []string, log io.Writer) ([]string, error) {
	after, err := untrackedFiles(ctx, checkout, log)
	if err != nil {
		return nil, fmt.Errorf("list untracked VM files after import: %w", err)
	}
	still := make(map[string]bool, len(after))
	for _, name := range after {
		still[name] = true
	}
	root, err := os.Open(checkout)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	var ignored []string
	for _, name := range before {
		if still[name] {
			continue
		}
		if ok, err := worktreeEntry(root, name); err != nil || !ok {
			continue // 取り込みで消したか、調べられない
		}
		ignored = append(ignored, name)
	}
	return ignored, nil
}

// worktreeTree は、baseline にあるパスについて、終了時のパッチと同じく今の
// 作業ツリーを git add した木を返す。未追跡のファイルは加えない（入れ子の
// リポジトリで git add --all は失敗しうる）。
func worktreeTree(ctx context.Context, checkout, index, baseline string, log io.Writer) (string, error) {
	env := []string{"GIT_INDEX_FILE=" + index}
	os.Remove(index)
	if err := runGit(ctx, checkout, env, log, log, "read-tree", baseline); err != nil {
		return "", err
	}
	if err := runGit(ctx, checkout, env, log, log, "add", "--update", "--", "."); err != nil {
		return "", err
	}
	var out bytes.Buffer
	if err := runGit(ctx, checkout, env, &out, log, "write-tree"); err != nil {
		return "", err
	}
	return strings.TrimSpace(out.String()), nil
}

// renormalizedRecords は、取り込んだ .gitattributes のために git add の結果だけが
// 変わった、VM で触っていないファイルの新しい版を返す。終了時のパッチの基準に
// 足し、ホストの属性の変更を VM の変更として扱わない。VM で編集したファイルは
// 基準の版のまま残し、VM の編集をパッチから消さない。
func renormalizedRecords(ctx context.Context, checkout, index, baseline, before string, items []importItem, refused []bool, log io.Writer) ([]importRecord, error) {
	after, err := worktreeTree(ctx, checkout, index, baseline, log)
	if err != nil {
		return nil, err
	}
	// 書き込む前に、基準の版と git add の結果が違ったものは、VM で編集した。
	var out bytes.Buffer
	if err := runGit(ctx, checkout, nil, &out, log, "diff-tree", "-r", "-z", "--no-renames", "--name-only", baseline+"^{tree}", before); err != nil {
		return nil, err
	}
	skip := make(map[string]bool)
	for _, name := range strings.Split(out.String(), "\x00") {
		skip[name] = true
	}
	for i, item := range items {
		if !refused[i] {
			skip[item.name] = true
		}
	}
	out.Reset()
	if err := runGit(ctx, checkout, nil, &out, log, "diff-tree", "-r", "-z", "--no-renames", before, after); err != nil {
		return nil, err
	}
	// 出力は、「:元のモード 新しいモード 元の ID 新しい ID 状態」とパスの組を NUL で
	// 区切って並べたもの。
	var records []importRecord
	fields := strings.Split(out.String(), "\x00")
	for i := 0; i+1 < len(fields); i += 2 {
		meta := strings.Fields(strings.TrimPrefix(fields[i], ":"))
		name := fields[i+1]
		if len(meta) != 5 || meta[4] != "M" || skip[name] || meta[0] != meta[1] || meta[1] == "160000" {
			continue
		}
		mode, err := strconv.ParseUint(meta[1], 8, 32)
		if err != nil {
			return nil, err
		}
		records = append(records, importRecord{uint32(mode), meta[3], name})
	}
	return records, nil
}

// limitedBuffer は、limit バイトまでを持つ。超えたら持っていた分も捨て、残りを
// 読み流す。limit が 0 なら上限なし。
type limitedBuffer struct {
	buf      bytes.Buffer
	limit    int
	overflow bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.overflow {
		return len(p), nil
	}
	if b.limit > 0 && b.buf.Len()+len(p) > b.limit {
		b.overflow = true
		b.buf = bytes.Buffer{}
		return len(p), nil
	}
	return b.buf.Write(p)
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
func examineImport(ctx context.Context, root *os.File, item importItem, file string, deleting map[string]bool, writing func(fs.FileInfo) bool) (ok bool, current fileVersion, err error) {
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

// onlyDeletionsUnder は、ディレクトリ dir（チェックアウトでの名前は name）が、
// deleting にあるファイルを同じ取り込みで消した後に空になるかを返す。もともと
// 空のディレクトリは、書き込むときに消し、失敗したら作り直す。削除の後に片付ける
// のは空になった親ディレクトリだけなので、消すファイルを含まない子ディレクトリ
// （空のものも）があれば、置き換えられない。
func onlyDeletionsUnder(dir, name string, deleting map[string]bool) bool {
	return onlyDeletionsIn(dir, name, deleting, true)
}

func onlyDeletionsIn(dir, name string, deleting map[string]bool, top bool) bool {
	entries, err := os.ReadDir(dir)
	if err != nil || (!top && len(entries) == 0) {
		return false
	}
	for _, e := range entries {
		child := path.Join(name, e.Name())
		if e.IsDir() {
			if !onlyDeletionsIn(filepath.Join(dir, e.Name()), child, deleting, false) {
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

func withoutDeletions(records []importRecord) []importRecord {
	var out []importRecord
	for _, r := range records {
		if r.mode != 0 {
			out = append(out, r)
		}
	}
	return out
}

// splitArguments は、args を、それぞれの合計（区切りを含む）が limit バイトを
// 超えないように分ける。limit より長い引数は、それだけで 1 つにする。
func splitArguments(args []string, limit int) [][]string {
	var groups [][]string
	for len(args) != 0 {
		n, size := 1, len(args[0])+1
		for n < len(args) && size+len(args[n])+1 <= limit {
			size += len(args[n]) + 1
			n++
		}
		groups = append(groups, args[:n])
		args = args[n:]
	}
	return groups
}

// hashArgumentBytes は、git hash-object の 1 回の呼び出しに渡すファイル名の合計の
// 上限。Linux の引数の上限より十分に小さくする。
var hashArgumentBytes = 64 << 10

// hashInput は、Git のオブジェクトにするファイル。path は、チェックアウトでの名前。
type hashInput struct {
	file, path string
	link       bool // シンボリックリンクのリンク先。フィルターを通さない
}

// hashObjects は、inputs の中身をオブジェクトとして保存し、同じ順で ID を返す。
// 通常ファイルは、git add と同じく、チェックアウトでの名前に対する
// .gitattributes と core.autocrlf のフィルター（改行の正規化など）を通す。
func hashObjects(ctx context.Context, checkout string, inputs []hashInput, log io.Writer) ([]string, error) {
	objects := make([]string, len(inputs))
	hash := func(indexes []int, args ...string) error {
		names := make([]string, len(indexes))
		for i, n := range indexes {
			names[i] = inputs[n].file
		}
		// 引数の長さの上限を超えないよう、分けて渡す。
		for _, files := range splitArguments(names, hashArgumentBytes) {
			var out bytes.Buffer
			if err := runGit(ctx, checkout, nil, &out, log, append(append([]string{"hash-object", "-w"}, args...), append([]string{"--"}, files...)...)...); err != nil {
				return err
			}
			ids := strings.Fields(out.String())
			if len(ids) != len(files) {
				return fmt.Errorf("git hash-object returned %d objects for %d files", len(ids), len(files))
			}
			for i, id := range ids {
				objects[indexes[i]] = id
			}
			indexes = indexes[len(files):]
		}
		return nil
	}
	var paths []string
	for _, in := range inputs {
		if !in.link {
			paths = append(paths, in.path)
		}
	}
	filtered, err := filteredPaths(ctx, checkout, paths, log)
	if err != nil {
		return nil, err
	}
	// フィルターの効かないものは、まとめて 1 回で保存する。
	var plain []int
	byPath := make(map[string][]int)
	var order []string
	for i, in := range inputs {
		if in.link || !filtered[in.path] {
			plain = append(plain, i)
			continue
		}
		if _, ok := byPath[in.path]; !ok {
			order = append(order, in.path)
		}
		byPath[in.path] = append(byPath[in.path], i)
	}
	if len(plain) != 0 {
		if err := hash(plain, "--no-filters"); err != nil {
			return nil, err
		}
	}
	for _, name := range order {
		if err := hash(byPath[name], "--path="+name); err != nil {
			return nil, err
		}
	}
	return objects, nil
}

// filteredPaths は、paths のうち、git add がフィルターを通しうるもの（属性が
// 1 つでも付いているもの）を返す。core.autocrlf が有効なら、すべてを返す。
func filteredPaths(ctx context.Context, checkout string, paths []string, log io.Writer) (map[string]bool, error) {
	filtered := make(map[string]bool)
	if len(paths) == 0 {
		return filtered, nil
	}
	autocrlf, err := gitOutput(ctx, checkout, log, "config", "--default", "false", "core.autocrlf")
	if err != nil {
		return nil, fmt.Errorf("read core.autocrlf: %w", err)
	}
	if autocrlf != "false" {
		for _, name := range paths {
			filtered[name] = true
		}
		return filtered, nil
	}
	var list strings.Builder
	for _, name := range paths {
		list.WriteString(name)
		list.WriteByte(0)
	}
	var out bytes.Buffer
	if err := runGitInput(ctx, checkout, nil, strings.NewReader(list.String()), &out, log, "check-attr", "-z", "--stdin", "-a"); err != nil {
		return nil, fmt.Errorf("read Git attributes: %w", err)
	}
	// 出力は、パス、属性、値を NUL で区切って並べたもの。
	fields := strings.Split(out.String(), "\x00")
	for i := 0; i+2 < len(fields); i += 3 {
		filtered[fields[i]] = true
	}
	return filtered, nil
}

func indexInfo(records []importRecord) io.Reader {
	var b strings.Builder
	for _, r := range records {
		fmt.Fprintf(&b, "%o %s\t%s\x00", r.mode, r.object, r.path)
	}
	return strings.NewReader(b.String())
}

// treeWith は、base（空なら空のツリー）に records を足したツリーを、一時インデックス
// index で作る。
func treeWith(ctx context.Context, checkout, index, base string, records []importRecord, log io.Writer) (string, error) {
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
func commitWith(ctx context.Context, checkout, index, parent string, records []importRecord, log io.Writer) (string, error) {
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
	name       string
	backup     string      // 退けた VM の版。"" なら退けていない
	removedDir fs.FileMode // 消した VM の空のディレクトリの権限。0 なら消していない
	placed     fs.FileInfo // 置いた取り込みの版。nil なら置いていない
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
			// 中身は同じ取り込みで消してあり、空になったディレクトリは片付けてある。
			// 残っているのは、もともと空のディレクトリ。戻せるよう権限を覚えておく。
			// 空でなければ失敗する。
			if err := syscall.Rmdir(entry); err != nil {
				return p, err
			}
			p.removedDir = info.Mode().Perm() | fs.ModeDir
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
	if importBeforePlace != nil {
		importBeforePlace(item.name, source)
	}
	// 退けた後に同じ名前を作られていたら、上書きせずに失敗する。書き込んだ版の
	// 中身は、Git に記録するまで作業用のディレクトリにも残す。
	if err := os.Link(source, entry); err != nil {
		return p, err
	}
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
		if p.backup == "" && p.removedDir == 0 {
			if p.placed == nil {
				// 置く前に失敗した。親を作っていれば片付ける。
				pruneCreatedParents(root, p.name)
			}
			continue
		}
		parent, err := mirrorParent(root, p.name, true)
		if err != nil {
			errs = append(errs, fmt.Errorf("restore %q: %w", p.name, err))
			continue
		}
		entry := fmt.Sprintf("/proc/self/fd/%d/%s", parent.Fd(), path.Base(p.name))
		if p.removedDir != 0 {
			if err := os.Mkdir(entry, p.removedDir.Perm()); err != nil {
				errs = append(errs, fmt.Errorf("restore directory %q: %w", p.name, err))
			} else if err := os.Chmod(entry, p.removedDir.Perm()); err != nil {
				errs = append(errs, fmt.Errorf("restore directory %q: %w", p.name, err))
			}
		} else if err := os.Link(p.backup, entry); err != nil {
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

// pruneCreatedParents は、name の親のうち、空のディレクトリを片付ける。空で
// なければ消さない。
func pruneCreatedParents(root *os.File, name string) {
	parent, err := mirrorParent(root, name, false)
	if err != nil {
		return
	}
	if parent != root {
		defer parent.Close()
	}
	pruneEmptyParents(root, name, parent)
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
	if p.backup == "" && p.removedDir == 0 {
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

// protectImport は、取り込んだ版を VM のリポジトリの HEAD にコミットし、
// インデックスのそのパスも同じ版にする。エージェントが git checkout などで
// 作業ツリーを HEAD やインデックスに戻しても、取り込んだ手元の編集を戻さない
// ようにする。確かめた後にエージェントが変更をステージしていたら、それを消さない
// よう失敗する。baseline は終了時のパッチの基準で、Git の gc が消さないよう参照に
// 置く。失敗したら HEAD を元に戻す。index は使い捨ての一時インデックス。
func protectImport(ctx context.Context, checkout, baseline string, records []importRecord, index string, log io.Writer) error {
	if err := runGit(ctx, checkout, nil, log, log, "update-ref", "refs/avi/baseline", baseline); err != nil {
		return fmt.Errorf("record the VM baseline: %w", err)
	}
	head, err := gitOutput(ctx, checkout, log, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return fmt.Errorf("find the VM HEAD: %w", err)
	}
	staged, err := listStaged(ctx, checkout, log)
	if err != nil {
		return fmt.Errorf("list staged VM changes: %w", err)
	}
	for _, r := range records {
		// 確かめた後にステージされた。エージェントの変更を消さないよう、やめる。
		if staged.conflicts(r.path) {
			return fmt.Errorf("the VM staged a change to %q during the import", r.path)
		}
	}
	tree, err := treeWith(ctx, checkout, index, head, records, log)
	if err != nil {
		return fmt.Errorf("commit imported host changes in the VM: %w", err)
	}
	headTree, err := gitOutput(ctx, checkout, log, "rev-parse", "--verify", "HEAD^{tree}")
	if err != nil {
		return fmt.Errorf("find the VM HEAD: %w", err)
	}
	// ここまでに期限を過ぎたら、HEAD もインデックスも変えずにやめる。更新を始めたら
	// 期限で止めない。止めた Git が更新を済ませていたかわからず、作業ツリーだけを
	// 戻して Git の記録と食い違わせてしまう。
	if err := ctx.Err(); err != nil {
		return err
	}
	update := context.WithoutCancel(ctx)
	commit := ""
	if tree != headTree {
		if commit, err = gitOutput(ctx, checkout, log,
			"-c", "user.name=Avi", "-c", "user.email=avi@example.invalid", "-c", "commit.gpgSign=false",
			"commit-tree", tree, "-p", head, "-m", "Avi: import host changes"); err != nil {
			return fmt.Errorf("commit imported host changes in the VM: %w", err)
		}
		if err := runGit(update, checkout, nil, log, log, "-c", "user.name=Avi", "-c", "user.email=avi@example.invalid",
			"update-ref", "-m", "Avi: import host changes", "HEAD", commit, head); err != nil {
			return fmt.Errorf("commit imported host changes in the VM: %w", err)
		}
	}
	if err := runGitInput(update, checkout, nil, indexInfo(records), log, log, "update-index", "-z", "--index-info"); err != nil {
		err = fmt.Errorf("record imported host changes in the VM index: %w", err)
		if commit != "" {
			if undo := runGit(update, checkout, nil, log, log, "-c", "user.name=Avi", "-c", "user.email=avi@example.invalid",
				"update-ref", "-m", "Avi: undo import commit", "HEAD", head, commit); undo != nil {
				// HEAD とインデックスが食い違ったまま残る。
				err = errors.Join(err, fmt.Errorf("%w: restore the VM HEAD: %v", ErrImportNotRestored, undo))
			}
		}
		return err
	}
	return nil
}
