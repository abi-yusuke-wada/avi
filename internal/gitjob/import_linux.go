package gitjob

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
)

// 手元の変更を VM に取り込むアーカイブでは、項目ごとに、VM の今の版がこの版と
// 同じときだけ書き換えることを PAX レコードで示す。VM 側も変えていたパスは
// 書き換えず、コマンドの後の反映で競合として扱う。削除は、ディレクトリの項目に
// importDeleteRecord を付けて表す。
const (
	importExpectRecord = "AVI.expect"
	importDeleteRecord = "AVI.delete"
)

// HostChange は、VM に取り込む手元の変更の 1 つ。
type HostChange struct {
	Path   string
	Change string // "added"、"edited"、"deleted"
}

// HostImport は、VM のコマンドの前に VM に取り込む手元の変更と、VM に送る
// アーカイブ。使い終えたら Close で作業用のファイルを消す。
type HostImport struct {
	Archive  string
	Changes  []HostChange
	dir      string
	versions map[string]fileVersion
}

func (h *HostImport) Close() error {
	return os.RemoveAll(h.dir)
}

// PrepareImport は、最後に手元と VM で一致した版（記録した版）から手元だけが
// 変えたパスを調べ、その手元の版を、VM に送るアーカイブに書く。対象と除外は
// 検証用のコピーと同じ。競合として保留中のパスは含めない。変更がなければ
// nil を返す。作業用のディレクトリは dir の下に作る。
func (m *Mirror) PrepareImport(ctx context.Context, dir string) (_ *HostImport, err error) {
	work, err := os.MkdirTemp(dir, "import-")
	if err != nil {
		return nil, err
	}
	imp := &HostImport{Archive: filepath.Join(work, "import.tar"), dir: work, versions: make(map[string]fileVersion)}
	defer func() {
		if err != nil || len(imp.Changes) == 0 {
			os.RemoveAll(work)
		}
	}()
	snapshotPath := filepath.Join(work, "host.tar")
	omitted, err := m.SnapshotWorktree(ctx, snapshotPath)
	if err != nil {
		return nil, err
	}
	// 送るのは変わったファイルだけなので、作業ツリー全体の写しは書き終えたら消す。
	defer os.Remove(snapshotPath)
	snapshot, err := os.Open(snapshotPath)
	if err != nil {
		return nil, err
	}
	defer snapshot.Close()
	entries, err := readMirrorArchive(ctx, snapshot, m.excludes)
	if err != nil {
		return nil, err
	}
	root, err := os.Open(m.root)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	var deletes, changes []string
	for name, e := range entries {
		if _, pending := m.pending[name]; !pending && m.base[name] != e.version {
			changes = append(changes, name)
		}
	}
	for name := range m.base {
		if _, listed := entries[name]; listed {
			continue
		}
		// 手元の無視対象の私的なファイル（手元の版を選んだもの）や、手元で入れ子の
		// リポジトリになったパスは、コピーにないだけで消えてはいない。
		if _, pending := m.pending[name]; pending || excludedFromSession(name, m.excludes) || excludedFromSession(name, omitted) {
			continue
		}
		exists, err := hostEntryExists(root, name)
		if err != nil {
			return nil, err
		}
		if !exists {
			deletes = append(deletes, name)
		}
	}
	if len(deletes)+len(changes) == 0 {
		return nil, ctx.Err()
	}
	// ファイルとディレクトリを置き換えられるよう、VM でも追加の前に削除する。
	sort.Sort(sort.Reverse(sort.StringSlice(deletes)))
	sort.Strings(changes)
	out, err := os.OpenFile(imp.Archive, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, err
	}
	writer := tar.NewWriter(out)
	err = func() error {
		for _, name := range deletes {
			if err := writer.WriteHeader(&tar.Header{
				Name: name, Typeflag: tar.TypeDir, Mode: 0o700, Format: tar.FormatPAX,
				PAXRecords: map[string]string{importDeleteRecord: "1", importExpectRecord: importVersion(m.base[name])},
			}); err != nil {
				return err
			}
			imp.Changes = append(imp.Changes, HostChange{Path: name, Change: "deleted"})
			imp.versions[name] = fileVersion{}
		}
		for _, name := range changes {
			e := entries[name]
			header := &tar.Header{
				Name: name, Format: tar.FormatPAX,
				PAXRecords: map[string]string{importExpectRecord: importVersion(m.base[name])},
			}
			if e.version.kind == tar.TypeSymlink {
				header.Typeflag, header.Mode, header.Linkname = tar.TypeSymlink, 0o777, e.version.target
			} else {
				header.Typeflag, header.Mode, header.Size = tar.TypeReg, int64(0o600|e.version.executable), e.size
			}
			if err := writer.WriteHeader(header); err != nil {
				return err
			}
			if header.Typeflag == tar.TypeReg {
				if _, err := io.Copy(writer, snapshotReader{ctx, io.NewSectionReader(snapshot, e.offset, e.size)}); err != nil {
					return err
				}
			}
			change := "edited"
			if m.base[name].kind == 0 {
				change = "added"
			}
			imp.Changes = append(imp.Changes, HostChange{Path: name, Change: change})
			imp.versions[name] = e.version
		}
		return nil
	}()
	if err := errors.Join(err, writer.Close(), out.Close()); err != nil {
		imp.Changes = nil
		return nil, fmt.Errorf("write host import archive: %w", err)
	}
	if err := ctx.Err(); err != nil {
		imp.Changes = nil
		return nil, err
	}
	return imp, nil
}

// FinishImport は、VM が書き込んだパス（refused 以外）の手元の版を、手元と VM で
// 一致した版として記録する。
func (m *Mirror) FinishImport(imp *HostImport, refused []string) {
	skip := make(map[string]bool, len(refused))
	for _, name := range refused {
		skip[name] = true
	}
	for _, c := range imp.Changes {
		if !skip[c.Path] {
			v := imp.versions[c.Path]
			m.record(c.Path, v, v.kind != 0)
		}
	}
}

// importVersion は、取り込むアーカイブで、VM に求める今の版を表す。
func importVersion(v fileVersion) string {
	switch v.kind {
	case 0:
		return "none"
	case tar.TypeSymlink:
		return fmt.Sprintf("link %x", v.target)
	default:
		return fmt.Sprintf("file %o %x", v.executable, v.digest)
	}
}

// ImportResult は、VM で手元の変更を取り込んだ結果。
type ImportResult struct {
	// Baseline は、取り込んだ版を元の基準に足したコミット。Diff の基準にすると、
	// 取り込んだ差分は VM の変更に含まれない。
	Baseline string
	Imported []string // 書き込んだパス
	Refused  []string // VM の版が記録と違ったなどの理由で書き込まなかったパス
	Patch    []byte   // 取り込む前の VM の版から、取り込んだ手元の版への差分
}

type importItem struct {
	name, expect string
	deleted      bool
}

// ImportHostChanges は、PrepareImport が作ったアーカイブを、VM のチェックアウトに
// 書き込む。各パスは、VM の今の版がアーカイブの示す版と同じときだけ書き換える。
// 書き込んだ版を baseline に足したコミットを、新しい基準として返す。エージェントが
// Git の操作で取り込んだ版を戻してしまわないよう、HEAD にも同じ変更を
// コミットし、インデックスのそのパスも更新する。
func ImportHostChanges(ctx context.Context, checkout, baseline, archivePath string, log io.Writer) (ImportResult, error) {
	result := ImportResult{Baseline: baseline}
	items, err := readImportArchive(ctx, archivePath)
	if err != nil {
		return result, err
	}
	root, err := os.Open(checkout)
	if err != nil {
		return result, err
	}
	defer root.Close()
	// 1 回目は、VM の版を確かめるだけで書き込まない。書き込む前の版は、取り込んだ
	// 差分を作るために一時インデックスに記録する。
	accepted := make(map[string]bool)
	deleted := make(map[string]bool)
	var present []string // VM にファイルがあるパス
	for _, item := range items {
		deleted[item.name] = item.deleted
		if checkoutHasVersion(ctx, root, item.name, item.expect) {
			accepted[item.name] = true
			if item.expect != importVersion(fileVersion{}) {
				present = append(present, item.name)
			}
		} else {
			result.Refused = append(result.Refused, item.name)
		}
	}
	if len(accepted) == 0 {
		return result, ctx.Err()
	}
	indexDir, err := os.MkdirTemp(filepath.Dir(checkout), "avi-import-")
	if err != nil {
		return result, fmt.Errorf("create temporary index directory: %w", err)
	}
	defer os.RemoveAll(indexDir)
	index := func(name string) []string {
		return []string{"GIT_INDEX_FILE=" + filepath.Join(indexDir, name)}
	}
	// 取り込む前にないパスは、記録しないでおく。その位置がディレクトリのことも
	// あるので、作業ツリーの今の版は記録できない。
	before := index("before")
	if err := runGit(ctx, checkout, before, log, log, "read-tree", "--empty"); err != nil {
		return result, fmt.Errorf("record VM versions before import: %w", err)
	}
	if len(present) != 0 {
		if err := updateIndex(ctx, checkout, before, present, log); err != nil {
			return result, fmt.Errorf("record VM versions before import: %w", err)
		}
	}
	// 2 回目に書き込む。確かめた後に VM のプロセスが書き換えていたら、書き込まない。
	archive, err := os.Open(archivePath)
	if err != nil {
		return result, err
	}
	defer archive.Close()
	reader := tar.NewReader(snapshotReader{ctx, archive})
	var skipped []string
	for {
		h, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return result, err
		}
		if !accepted[h.Name] {
			continue
		}
		if !checkoutHasVersion(ctx, root, h.Name, h.PAXRecords[importExpectRecord]) {
			skipped = append(skipped, h.Name)
			continue
		}
		if err := writeImportEntry(ctx, root, h, reader); err != nil {
			fmt.Fprintf(log, "import host version of %q: %v\n", h.Name, err)
			skipped = append(skipped, h.Name)
			continue
		}
		result.Imported = append(result.Imported, h.Name)
	}
	result.Refused = append(result.Refused, skipped...)
	sort.Strings(result.Refused)
	if len(result.Imported) == 0 {
		return result, ctx.Err()
	}
	if len(skipped) != 0 {
		if err := runGitInput(ctx, checkout, before, nulList(skipped), log, log, "update-index", "--force-remove", "-z", "--stdin"); err != nil {
			return result, fmt.Errorf("record VM versions before import: %w", err)
		}
	}
	treeBefore, err := gitOutputEnv(ctx, checkout, before, log, "write-tree")
	if err != nil {
		return result, fmt.Errorf("record VM versions before import: %w", err)
	}
	after := index("after")
	if err := runGit(ctx, checkout, after, log, log, "read-tree", "--empty"); err != nil {
		return result, fmt.Errorf("record imported versions: %w", err)
	}
	if err := recordImported(ctx, checkout, after, result.Imported, deleted, log); err != nil {
		return result, fmt.Errorf("record imported versions: %w", err)
	}
	treeAfter, err := gitOutputEnv(ctx, checkout, after, log, "write-tree")
	if err != nil {
		return result, fmt.Errorf("record imported versions: %w", err)
	}
	var patch bytes.Buffer
	if err := runGit(ctx, checkout, nil, &patch, log,
		"diff", "--binary", "--full-index", "--no-ext-diff", "--no-textconv", "--no-color",
		"--src-prefix=a/", "--dst-prefix=b/", treeBefore, treeAfter, "--",
	); err != nil {
		return result, fmt.Errorf("write imported host changes: %w", err)
	}
	result.Patch = patch.Bytes()
	next, err := commitImport(ctx, checkout, baseline, result.Imported, deleted, index("baseline"), log)
	if err != nil {
		return result, fmt.Errorf("advance VM baseline: %w", err)
	}
	result.Baseline = next
	// 基準のコミットは、どの参照からもたどれない。エージェントの git gc が消さない
	// よう、参照を置く。
	if err := runGit(ctx, checkout, nil, log, log, "update-ref", "refs/avi/baseline", next); err != nil {
		return result, fmt.Errorf("record VM baseline: %w", err)
	}
	// ここからはエージェントの見え方を合わせるだけ。失敗しても取り込みは済んでいる。
	if err := commitImportToHead(ctx, checkout, baseline, next, result.Imported, deleted, index("head"), log); err != nil {
		fmt.Fprintf(log, "commit imported host changes to the VM HEAD: %v\n", err)
	}
	return result, nil
}

// readImportArchive は、書き込む前にアーカイブ全体を検証し、項目を順に返す。
func readImportArchive(ctx context.Context, archivePath string) ([]importItem, error) {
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
		expect := h.PAXRecords[importExpectRecord]
		if expect == "" {
			return nil, fmt.Errorf("import entry %q has no expected VM version", h.Name)
		}
		switch {
		case h.Typeflag == tar.TypeDir && h.PAXRecords[importDeleteRecord] != "":
		case h.Typeflag == tar.TypeReg:
		case h.Typeflag == tar.TypeSymlink:
			if err := checkSnapshotLink(h.Name, h.Linkname); err != nil {
				return nil, err
			}
		default:
			return nil, fmt.Errorf("unsupported import entry type %d for %q", h.Typeflag, h.Name)
		}
		items = append(items, importItem{name: h.Name, expect: expect, deleted: h.Typeflag == tar.TypeDir})
	}
}

// checkoutHasVersion は、シンボリックリンクの親や入れ子のチェックアウトに
// 入らずに、チェックアウトの name の今の版が expect かを返す。ディレクトリは、
// ファイルがないものとして扱う。手元でディレクトリをファイルに置き換えた場合、
// 中のファイルを消した後に空のディレクトリを片付けて、ファイルを書き込む。
func checkoutHasVersion(ctx context.Context, root *os.File, name, expect string) bool {
	parent, err := mirrorParent(root, name, false)
	var current fileVersion
	switch {
	case errors.Is(err, fs.ErrNotExist) || errors.Is(err, errRegularAncestor):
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

// writeImportEntry は、手元の版を、隣に用意してから置き換えて書き込む。
func writeImportEntry(ctx context.Context, root *os.File, h *tar.Header, contents io.Reader) error {
	if h.Typeflag == tar.TypeDir {
		parent, err := mirrorParent(root, h.Name, false)
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, errRegularAncestor) {
			return nil
		}
		if err != nil {
			return err
		}
		if parent != root {
			defer parent.Close()
		}
		err = syscall.Unlinkat(int(parent.Fd()), path.Base(h.Name))
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err == nil {
			pruneEmptyParents(root, h.Name, parent)
		}
		return err
	}
	parent, err := mirrorParent(root, h.Name, true)
	if err != nil {
		return err
	}
	if parent != root {
		defer parent.Close()
	}
	dir := fmt.Sprintf("/proc/self/fd/%d", parent.Fd())
	// 空のディレクトリだけを片付ける。中にファイルがあれば失敗し、続く名前の
	// 変更も失敗するので、書き込まない。
	_ = syscall.Rmdir(path.Join(dir, path.Base(h.Name)))
	var staged string
	if h.Typeflag == tar.TypeSymlink {
		var nonce [16]byte
		if _, err := rand.Read(nonce[:]); err != nil {
			return err
		}
		staged = path.Join(dir, fmt.Sprintf(".avi-sync-%x", nonce))
		if err := os.Symlink(h.Linkname, staged); err != nil {
			return err
		}
	} else {
		f, err := os.CreateTemp(dir, ".avi-sync-")
		if err != nil {
			return err
		}
		staged = f.Name()
		_, err = io.Copy(f, snapshotReader{ctx, contents})
		err = errors.Join(err, f.Chmod(fs.FileMode(archivedMode(fs.FileMode(h.Mode)))), f.Close())
		if err != nil {
			os.Remove(staged)
			return err
		}
	}
	if err := os.Rename(staged, path.Join(dir, path.Base(h.Name))); err != nil {
		os.Remove(staged)
		return err
	}
	return nil
}

// commitImport は、parent のツリーに、names の作業ツリーの今の版を足したコミットを
// 作る。env は、使い捨ての一時インデックスを指す。
func commitImport(ctx context.Context, checkout, parent string, names []string, deleted map[string]bool, env []string, log io.Writer) (string, error) {
	if err := runGit(ctx, checkout, env, log, log, "read-tree", parent); err != nil {
		return "", err
	}
	if err := recordImported(ctx, checkout, env, names, deleted, log); err != nil {
		return "", err
	}
	tree, err := gitOutputEnv(ctx, checkout, env, log, "write-tree")
	if err != nil {
		return "", err
	}
	return gitOutputEnv(ctx, checkout, nil, log,
		"-c", "user.name=Avi", "-c", "user.email=avi@example.invalid", "-c", "commit.gpgSign=false",
		"commit-tree", tree, "-p", parent, "-m", "Avi: import host changes")
}

// commitImportToHead は、取り込んだ版を HEAD にもコミットし、インデックスの
// そのパスを更新する。エージェントがコミットしていなければ、HEAD は基準と同じ
// なので、新しい基準のコミットをそのまま使う。
func commitImportToHead(ctx context.Context, checkout, baseline, next string, names []string, deleted map[string]bool, env []string, log io.Writer) error {
	head, err := gitOutput(ctx, checkout, log, "rev-parse", "--verify", "HEAD")
	if err != nil {
		return err
	}
	commit := next
	if head != baseline {
		if commit, err = commitImport(ctx, checkout, head, names, deleted, env, log); err != nil {
			return err
		}
	}
	if err := runGit(ctx, checkout, nil, log, log,
		"-c", "user.name=Avi", "-c", "user.email=avi@example.invalid",
		"update-ref", "-m", "Avi: import host changes", "HEAD", commit, head); err != nil {
		return err
	}
	return recordImported(ctx, checkout, nil, names, deleted, log)
}

// recordImported は、取り込んだパスをインデックスに記録する。削除したパスは外す。
// その位置に手元のディレクトリを書き込んだこともあるので、作業ツリーは見ない。
// ほかのパスは、作業ツリーの今の版を、無視規則にかかわらず記録する。
func recordImported(ctx context.Context, checkout string, env, names []string, deleted map[string]bool, log io.Writer) error {
	var removed, written []string
	for _, name := range names {
		if deleted[name] {
			removed = append(removed, name)
		} else {
			written = append(written, name)
		}
	}
	if len(removed) != 0 {
		if err := runGitInput(ctx, checkout, env, nulList(removed), log, log, "update-index", "--force-remove", "-z", "--stdin"); err != nil {
			return err
		}
	}
	if len(written) == 0 {
		return nil
	}
	return runGitInput(ctx, checkout, env, nulList(written), log, log, "update-index", "--add", "--replace", "-z", "--stdin")
}

// updateIndex は、names の作業ツリーの今の版を、無視規則にかかわらずインデックスに
// 記録する。ないパスはインデックスから外す。
func updateIndex(ctx context.Context, checkout string, env, names []string, log io.Writer) error {
	return runGitInput(ctx, checkout, env, nulList(names), log, log, "update-index", "--add", "--remove", "--replace", "-z", "--stdin")
}

func nulList(names []string) io.Reader {
	return strings.NewReader(strings.Join(names, "\x00") + "\x00")
}

func gitOutputEnv(ctx context.Context, dir string, env []string, log io.Writer, args ...string) (string, error) {
	var output bytes.Buffer
	if err := runGit(ctx, dir, env, &output, log, args...); err != nil {
		return "", err
	}
	return strings.TrimSuffix(output.String(), "\n"), nil
}
