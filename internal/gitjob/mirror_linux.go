package gitjob

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
)

// Mirror は、作業ツリーのファイルごとに、最後に受け入れた VM の版を持つ。
// 呼び出し側は、操作を順に行う。
type Mirror struct {
	// DirenvSearchStop は、作業ツリーの外の .envrc をたどるのをやめるディレクトリ。
	// このディレクトリとそれより上の .envrc は見ない。空なら / までたどる。
	// テストが、実行環境の親ディレクトリにある .envrc に左右されないようにする。
	DirenvSearchStop string

	root     string
	log      io.Writer
	excludes []string
	// gitDirs は、excludes のうち Git の管理ディレクトリ。direnv の設定の探索は、
	// 成果物の保存先などには入り、管理ディレクトリには入らない。
	gitDirs   []string
	base      map[string]fileVersion
	published map[string]bool // ホストと共有したパス。後で無視対象になった未追跡のファイルも含む
	pending   map[string]mirrorConflict
	review    hostReviewPolicy
	// unreflected は、最後の Apply で、除外したパスの下にあるために反映しなかった
	// VM の版のパス（名前順）。記録した版と同じものは含めない。
	unreflected []string
}

type fileVersion struct {
	kind       byte // 0 はファイルがないことを表す
	executable fs.FileMode
	digest     [sha256.Size]byte
	target     string
}

type mirrorConflict struct{ host, guest fileVersion }

type mirrorEntry struct {
	version      fileVersion
	offset, size int64
}

func NewMirror(ctx context.Context, dir, baselineArchive string, log io.Writer, reservedDirs ...string) (*Mirror, error) {
	root, err := gitOutput(ctx, dir, log, "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, err
	}
	gitDirs, err := gitDirExclusions(ctx, root, log)
	if err != nil {
		return nil, err
	}
	excludes, err := snapshotExclusions(root, reservedDirs)
	if err != nil {
		return nil, err
	}
	excludes = append(excludes, gitDirs...)
	archive, err := os.Open(baselineArchive)
	if err != nil {
		return nil, err
	}
	defer archive.Close()
	entries, err := readMirrorArchive(ctx, archive, excludes)
	if err != nil {
		return nil, err
	}
	base := make(map[string]fileVersion, len(entries))
	published := make(map[string]bool, len(entries))
	for name, entry := range entries {
		base[name] = entry.version
		published[name] = true
	}
	return &Mirror{root: root, log: log, excludes: excludes, gitDirs: gitDirs, base: base, published: published, pending: make(map[string]mirrorConflict)}, nil
}

// 作業ツリーの Git の管理ディレクトリと、オブジェクトや設定を収める共有の
// ディレクトリは、普通の名前で作業ツリーの中に置かれることがある。前の
// スナップショットが選んだパスも含め、同期のどちら側からも両方を除く。
func repositoryExclusions(ctx context.Context, root string, log io.Writer, reserved []string) ([]string, error) {
	gitDirs, err := gitDirExclusions(ctx, root, log)
	if err != nil {
		return nil, err
	}
	excludes, err := snapshotExclusions(root, reserved)
	return append(excludes, gitDirs...), err
}

// gitDirExclusions は、作業ツリーの中にある Git の管理ディレクトリを返す。
func gitDirExclusions(ctx context.Context, root string, log io.Writer) ([]string, error) {
	var dirs []string
	for _, option := range []string{"--git-dir", "--git-common-dir"} {
		dir, err := gitOutput(ctx, root, log, "rev-parse", "--path-format=absolute", option)
		if err != nil {
			return nil, fmt.Errorf("locate %s: %w", option, err)
		}
		dirs = append(dirs, dir)
	}
	return snapshotExclusions(root, dirs)
}

// refreshGitDirs は、Git の管理ディレクトリの今の場所を除外に加える。セッション
// 中に作業ツリーの中の別の名前へ移されても、その中身を VM に送らず、VM の版も
// 反映しない。前の場所も除外のまま残す。
func (m *Mirror) refreshGitDirs(ctx context.Context) error {
	current, err := gitDirExclusions(ctx, m.root, m.log)
	if err != nil {
		return err
	}
	for _, dir := range current {
		if !excludedFromSession(dir, m.excludes) {
			m.excludes = append(m.excludes, dir)
			m.gitDirs = append(m.gitDirs, dir)
		}
	}
	return nil
}

// readMirrorArchive は、作業ツリーを変える前に入力全体を検証する。Avi の
// 圧縮しない tar では、通常ファイルの項目の中身は連続している。その物理的な
// 位置を記録し、変わったファイルを後から直接読めるようにする。
func readMirrorArchive(ctx context.Context, f *os.File, excludes []string) (map[string]mirrorEntry, error) {
	entries, held, err := readMirrorSnapshot(ctx, f, excludes)
	if err == nil && len(held) != 0 {
		err = fmt.Errorf("unexpected held path %q in snapshot", held[0])
	}
	return entries, err
}

// readMirrorSnapshot は、readMirrorArchive と同じく検証したうえで、VM の同期用
// スナップショットが保留したパスも返す。保留したパスの下に項目があれば拒否する。
func readMirrorSnapshot(ctx context.Context, f *os.File, excludes []string) (_ map[string]mirrorEntry, held []string, err error) {
	return readMirrorSnapshotTo(ctx, f, excludes, nil)
}

// readMirrorSnapshotTo は readMirrorSnapshot と同じだが、excluded が nil でなければ、
// excludes の下にあるため反映しない通常ファイルとシンボリックリンクの版も記録する。
// その項目は、ほかの項目との整合を確かめない。
func readMirrorSnapshotTo(ctx context.Context, f *os.File, excludes []string, excluded map[string]fileVersion) (_ map[string]mirrorEntry, held []string, err error) {
	info, err := f.Stat()
	if err != nil {
		return nil, nil, err
	}
	// tar.Reader は、ヘッダーの境目での EOF を受け入れる。途中までの一覧を削除と
	// 解釈してはならない。tar.Writer.Close は、0 のブロックを 2 つ書き出す。
	var trailer [1024]byte
	if info.Size() < int64(len(trailer)) || info.Size()%512 != 0 {
		return nil, nil, errors.New("incomplete worktree snapshot")
	}
	if _, err := f.ReadAt(trailer[:], info.Size()-int64(len(trailer))); err != nil {
		return nil, nil, err
	}
	if trailer != [1024]byte{} {
		return nil, nil, errors.New("missing worktree snapshot trailer")
	}
	source := io.NewSectionReader(f, 0, info.Size())
	t := tar.NewReader(snapshotReader{ctx, source})
	entries := make(map[string]mirrorEntry)
	heldSet := make(map[string]bool)
	var payloadEnd int64
	for {
		h, err := t.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, nil, err
		}
		if err := checkSnapshotPath(h.Name); err != nil {
			return nil, nil, err
		}
		// tar.Reader は、スパースな項目を展開する。その論理的なデータは、
		// アーカイブの連続した一部分ではない。Snapshot がこれを書き出すことは
		// ない。
		for key := range h.PAXRecords {
			if strings.HasPrefix(key, "GNU.sparse.") || key == "SCHILY.realsize" {
				return nil, nil, fmt.Errorf("sparse snapshot file %q is unsupported", h.Name)
			}
		}
		offset, err := source.Seek(0, io.SeekCurrent)
		if err != nil {
			return nil, nil, err
		}
		if h.Size < 0 || h.Size > info.Size()-int64(len(trailer))-offset {
			return nil, nil, fmt.Errorf("archive file %q exceeds snapshot size", h.Name)
		}
		payloadEnd = offset + h.Size
		if excludedFromSession(h.Name, excludes) {
			if excluded != nil && !isHeldHeader(h) {
				switch h.Typeflag {
				case tar.TypeReg, tar.TypeRegA:
					v := fileVersion{kind: tar.TypeReg, executable: fs.FileMode(h.Mode) & 0111}
					hash := sha256.New()
					if _, err := io.Copy(hash, t); err != nil {
						return nil, nil, err
					}
					copy(v.digest[:], hash.Sum(nil))
					excluded[h.Name] = v
				case tar.TypeSymlink:
					excluded[h.Name] = fileVersion{kind: tar.TypeSymlink, target: h.Linkname}
				}
			}
			continue
		}
		if _, dup := entries[h.Name]; dup || heldSet[h.Name] {
			return nil, nil, fmt.Errorf("duplicate archive path %q", h.Name)
		}
		if isHeldHeader(h) {
			heldSet[h.Name] = true
			held = append(held, h.Name)
			continue
		}
		e := mirrorEntry{offset: offset}
		switch h.Typeflag {
		case tar.TypeReg, tar.TypeRegA:
			e.version.kind = tar.TypeReg
			e.version.executable = fs.FileMode(h.Mode) & 0111
			hash := sha256.New()
			e.size, err = io.Copy(hash, t)
			if err != nil {
				return nil, nil, err
			}
			copy(e.version.digest[:], hash.Sum(nil))
			if e.size != h.Size {
				return nil, nil, fmt.Errorf("incomplete payload for %q", h.Name)
			}
		case tar.TypeSymlink:
			if err := checkSnapshotLink(h.Name, h.Linkname); err != nil {
				return nil, nil, err
			}
			e.version.kind = tar.TypeSymlink
			e.version.target = h.Linkname
		default:
			return nil, nil, fmt.Errorf("unsupported archive entry type %d for %q", h.Typeflag, h.Name)
		}
		entries[h.Name] = e
	}
	// 最後の項目の直後に終端のブロックを求める。特に、ファイルの中の 0 の
	// バイトを、欠けた終端の代わりにはさせない。
	trailerOffset := (payloadEnd + 511) / 512 * 512
	if trailerOffset+int64(len(trailer)) != info.Size() {
		return nil, nil, errors.New("invalid worktree snapshot trailer position")
	}
	for name := range entries {
		for dir := path.Dir(name); dir != "."; dir = path.Dir(dir) {
			if _, ok := entries[dir]; ok {
				return nil, nil, fmt.Errorf("archive file %q also used as a directory", dir)
			}
			if heldSet[dir] {
				return nil, nil, fmt.Errorf("archive file %q is under held path %q", name, dir)
			}
		}
	}
	sort.Strings(held)
	return entries, held, ctx.Err()
}

// Apply は、完了した VM の変更を、Git のインデックスに書き込まずにホストの
// 作業ツリーへ反映する。手元の編集と重なるパスは保留のままにする。反映できた
// うえで知らせること（退避した版の場所や、ホストが同期から外したために反映
// しなかった VM のファイル）は、エラーとは分けて notice に返す。途中で失敗
// しても、それまでの notice は返す。
func (m *Mirror) Apply(ctx context.Context, archive string) (conflicts []string, notice string, err error) {
	return m.reconcile(ctx, archive, "", false)
}

// Unreflected は、最後の Apply で、ホストが同期から外したパス（Git の管理
// ディレクトリや成果物の保存先）の下にあるために反映しなかった VM の版の
// パスを返す。その版は VM のスナップショットにしかない。
func (m *Mirror) Unreflected() []string {
	return slices.Clone(m.unreflected)
}

// Resolve は、最後の競合で見たホストの版と VM の版そのものに対する、利用者の
// 判断を受け付ける。ホストの版を残す選択（keepHost）が消費するのは、この VM の
// 変更だけ。
// VM の版を反映できたうえで知らせること（退避した版の場所など）は、notice に
// 返す。その場合 err は nil で、選んだパスはもう保留されていない。
func (m *Mirror) Resolve(ctx context.Context, archive, name string, keepHost bool) (pending []string, notice string, err error) {
	if _, ok := m.pending[name]; !ok {
		return m.conflicts(), "", fmt.Errorf("no pending conflict for %q", name)
	}
	return m.reconcile(ctx, archive, name, keepHost)
}

func (m *Mirror) HasConflicts() bool {
	return len(m.pending) != 0
}

func (m *Mirror) conflicts() []string {
	var names []string
	for name := range m.pending {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// DescribeConflict は、保留中のファイルのそれぞれの側で起きたことを返す。
func (m *Mirror) DescribeConflict(name string) string {
	c := m.pending[name]
	change := func(v fileVersion) string {
		switch {
		case v.kind == '!':
			return "path unavailable for reflection"
		case v == m.base[name]:
			return "unchanged"
		case v.kind == 0:
			return "deleted"
		case m.base[name].kind == 0:
			return "added"
		default:
			return "edited"
		}
	}
	description := fmt.Sprintf("%q (worktree: %s, VM: %s", name, change(c.host), change(c.guest))
	if m.review.requires(name) {
		description += "; host tools may run this file, so the user must review the VM version"
	}
	if c.host.kind == '!' {
		// 無視規則などでホストがこのパスを使えない間は、VM の版を選んでも反映できない。
		description += "; the VM version cannot be reflected while the host ignores or cannot use this path, so keep the host version, or make the path usable on the host (for example, remove the ignore rule) and ask again"
	}
	return description + ")"
}

// RequiresHostReview は、name が、明示的な操作なしにホストのツールが実行しうる
// パスかを返す。direnv は Nix のファイルと .envrc を評価し直し、エージェント、
// エディター、dev container、Git フックの設定はコマンドを実行できる。これらの
// パスへの VM の変更は、自動で反映せず、競合として報告する。
func RequiresHostReview(name string) bool {
	parts := strings.Split(strings.ToLower(name), "/")
	// 保護するディレクトリの名前そのもの（シンボリックリンクなど）も対象にする。
	for _, dir := range parts {
		switch dir {
		case ".claude", ".codex", ".gemini", ".cursor", ".vscode", ".idea", ".devcontainer", ".direnv", ".husky", ".githooks":
			return true
		}
	}
	base := parts[len(parts)-1]
	switch base {
	case ".mcp.json", "devenv.yaml", "devenv.lock", "flake.lock", ".pre-commit-config.yaml",
		"lefthook.yml", "lefthook.yaml", ".lefthook.yml", ".lefthook.yaml", "mise.toml", ".mise.toml", ".tool-versions":
		return true
	}
	return strings.HasPrefix(base, ".envrc") || strings.HasSuffix(base, ".nix")
}

func (m *Mirror) record(name string, version fileVersion, published bool) {
	if published {
		m.published[name] = true
	} else {
		delete(m.published, name)
	}
	delete(m.pending, name)
	if version.kind == 0 {
		delete(m.base, name)
	} else {
		m.base[name] = version
	}
}

func (m *Mirror) reconcile(ctx context.Context, archive, resolving string, keepHost bool) (_ []string, notice string, err error) {
	// 競合として保留したうえで、退避先に残したホストの版を利用者に伝える。
	var retained []error
	defer func() { err = errors.Join(err, errors.Join(retained...)) }()
	if err := m.refreshGitDirs(ctx); err != nil {
		return m.conflicts(), "", err
	}
	contents, err := os.Open(archive)
	if err != nil {
		return m.conflicts(), "", err
	}
	defer contents.Close()
	// VM が保留したパス（サブモジュールや入れ子のリポジトリ）とその下は、
	// スナップショットに中身がない。手元の版も、記録した版も変えない。
	excluded := make(map[string]fileVersion)
	want, held, err := readMirrorSnapshotTo(ctx, contents, m.excludes, excluded)
	if err != nil {
		return m.conflicts(), "", err
	}
	root, err := os.Open(m.root)
	if err != nil {
		return m.conflicts(), "", err
	}
	defer root.Close()
	if resolving != "" {
		if excludedFromSession(resolving, m.excludes) {
			// 競合を報告した後に、ホストがこのパスを同期から外した。VM の版は
			// 反映できない。手元の版を選べば、競合だけを外す。
			if !keepHost {
				return m.conflicts(), "", fmt.Errorf("the host now excludes %q from the session (Git metadata or Avi's session files), so Avi cannot reflect the VM version", resolving)
			}
			delete(m.pending, resolving)
			return m.conflicts(), "", nil
		}
		if excludedFromSession(resolving, held) {
			if !keepHost {
				return m.conflicts(), "", fmt.Errorf("the VM has %q in a submodule or nested repository, which Avi does not reflect", resolving)
			}
			// VM の版はスナップショットにないので、受け入れたとは記録しない。後続の
			// コマンドを止めている競合だけを外す。VM の版が後で届き、なお手元と
			// 異なれば、改めて競合になる。VM はこのパスへの取り込みも断るので、
			// VM の版はそのまま残る。
			delete(m.pending, resolving)
			return m.conflicts(), "the VM keeps its version because it has this path in a submodule or nested repository, which Avi does not import into", nil
		}
		guest := want[resolving]
		host, err := m.observeHost(ctx, root, resolving)
		if err != nil {
			return m.conflicts(), "", err
		}
		current := mirrorConflict{host, guest.version}
		if current != m.pending[resolving] {
			m.pending[resolving] = current
			return m.conflicts(), "", fmt.Errorf("%q changed since the conflict was reported; review it again", resolving)
		}
		var reflected string
		if !keepHost {
			err := m.applyFile(ctx, root, resolving, host, guest, contents, false)
			var published *publishedNotice
			if errors.As(err, &published) {
				// 反映はできた。失敗とは分けて、退避した版の場所だけを知らせる。
				reflected = published.Error()
				err = nil
			}
			if err != nil {
				return m.conflicts(), "", fmt.Errorf("resolve %q: %w", resolving, err)
			}
		}
		shared := guest.version.kind != 0
		if keepHost {
			// ホストの無視対象の私的なファイルを残しても、後の検証用の
			// チェックアウトにそれを決して公開してはならない。公開済みの
			// ファイルは、後から無視対象になって自動反映できなくなっても、
			// 実在する限り検証に含める。有無を確かめられなければ、保留と
			// 共有の記録を変えずに戻る。
			shared = false
			if m.published[resolving] {
				exists, err := hostEntryExists(root, resolving)
				if err != nil {
					return m.conflicts(), "", fmt.Errorf("resolve %q: %w", resolving, err)
				}
				shared = exists
			}
		}
		m.record(resolving, guest.version, shared)
		return m.conflicts(), reflected, nil
	}

	// ホストが同期から外したパス（セッション中に移された Git の管理ディレクトリ
	// など）は、アーカイブを読むときに除いた。VM 側の削除として扱わず、既存の
	// 競合からも外す。VM の版が記録した版と異なれば、反映しなかった版として
	// 知らせる。
	m.unreflected = m.unreflected[:0]
	for name, version := range excluded {
		if m.base[name] != version {
			m.unreflected = append(m.unreflected, name)
		}
	}
	sort.Strings(m.unreflected)
	var notices []string
	// 途中で失敗しても、それまでに反映して知らせること（退避した版の場所など）は
	// 返す。反映した版は記録したので、やり直しても同じ通知は出ない。
	defer func() { notice = strings.Join(notices, "; ") }()
	if len(m.unreflected) != 0 {
		notices = append(notices, fmt.Sprintf("Avi did not reflect the VM version of %s to the host worktree: the host excludes these paths from the session (Git metadata or Avi's session files)", quoteNames(m.unreflected)))
	}
	for name := range m.pending {
		if excludedFromSession(name, m.excludes) || (!excludedFromSession(name, held) && m.base[name] == want[name].version) {
			delete(m.pending, name)
		}
	}
	var names []string
	for name := range m.base {
		if _, ok := want[name]; !ok && !excludedFromSession(name, held) && !excludedFromSession(name, m.excludes) {
			names = append(names, name)
		}
	}
	// ファイルとディレクトリを置き換えられるよう、追加の前に古い項目を消す。
	sort.Sort(sort.Reverse(sort.StringSlice(names)))
	deletes := len(names)
	for name, e := range want {
		if m.base[name] != e.version {
			names = append(names, name)
		}
	}
	sort.Strings(names[deletes:])
	if len(names) > 0 {
		m.review, err = m.direnvReview(ctx, root, contents, want)
		if err != nil {
			return m.conflicts(), "", err
		}
	}
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return m.conflicts(), "", err
		}
		e := want[name]
		if m.review.requires(name) {
			host, err := m.observeHost(ctx, root, name)
			if err != nil {
				return m.conflicts(), "", err
			}
			if host.kind == '!' && e.version.kind == 0 && plainDirectoryAt(root, name) {
				// ホストでもファイルを消し、同じ位置を通常のディレクトリにした。
				// applyFile と同じく、削除は反映済みとする。
				host = fileVersion{}
			}
			if host == e.version {
				m.record(name, e.version, e.version.kind != 0)
			} else {
				m.pending[name] = mirrorConflict{host, e.version}
			}
			continue
		}
		err := m.applyFile(ctx, root, name, m.base[name], e, contents, true)
		if errors.Is(err, errDirenvChanged) {
			// ポリシーを作った後に、ホストの direnv 設定が変わった。このパスは
			// 保留し、残りのパスは作り直したポリシーで判定する。
			review, reviewErr := m.direnvReview(ctx, root, contents, want)
			if reviewErr != nil {
				return m.conflicts(), "", reviewErr
			}
			m.review = review
		}
		var notice *publishedNotice
		if errors.As(err, &notice) {
			// 反映はできた。失敗とは分けて、退避した版の場所だけを知らせる。
			notices = append(notices, fmt.Sprintf("reflected the VM change to %q; %v", name, notice))
			err = nil
		}
		var kept *retainedError
		if errors.As(err, &kept) {
			retained = append(retained, fmt.Errorf("reflect VM change to %q: %w", name, kept))
		}
		if errors.Is(err, errHostChanged) {
			host, err := m.observeHost(ctx, root, name)
			if err != nil {
				return m.conflicts(), "", err
			}
			m.pending[name] = mirrorConflict{host, e.version}
			continue
		}
		if err != nil {
			return m.conflicts(), "", fmt.Errorf("reflect VM change to %q: %w", name, err)
		}
		m.record(name, e.version, e.version.kind != 0)
	}
	return m.conflicts(), "", nil
}

func quoteNames(names []string) string {
	quoted := make([]string, len(names))
	for i, name := range names {
		quoted[i] = strconv.Quote(name)
	}
	return strings.Join(quoted, ", ")
}

var errHostChanged = errors.New("host path changed")
var errRegularAncestor = fmt.Errorf("ancestor is a regular file: %w", errHostChanged)

// mirrorParent は、シンボリックリンクをたどらずに祖先をすべて固定し、入れ子の
// チェックアウトに入るのは拒む。呼び出し側は、結果が root でなければ閉じる。
func mirrorParent(root *os.File, name string, create bool) (*os.File, error) {
	parent := root
	if path.Dir(name) == "." {
		return parent, nil
	}
	for _, part := range strings.Split(path.Dir(name), "/") {
		fd, err := syscall.Openat(int(parent.Fd()), part, syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
		if create && errors.Is(err, fs.ErrNotExist) {
			e := syscall.Mkdirat(int(parent.Fd()), part, 0755)
			if e == nil || errors.Is(e, fs.ErrExist) {
				fd, err = syscall.Openat(int(parent.Fd()), part, syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
			} else {
				err = e
			}
		}
		// このフラグでは、Linux はファイルにもシンボリックリンクにも ENOTDIR を
		// 返す。子がないと言えるのは、通常ファイルだと確かめられたときだけ。
		if errors.Is(err, syscall.ENOTDIR) {
			entry, statErr := os.Lstat(fmt.Sprintf("/proc/self/fd/%d/%s", parent.Fd(), part))
			if statErr == nil && entry.Mode().IsRegular() {
				err = errRegularAncestor
			}
		}
		if parent != root {
			parent.Close()
		}
		if errors.Is(err, syscall.ENOTDIR) || errors.Is(err, syscall.ELOOP) {
			return nil, errHostChanged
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

func (m *Mirror) observeHost(ctx context.Context, root *os.File, name string) (fileVersion, error) {
	return m.observeHostTo(ctx, root, name, nil)
}

// observeHostTo は、通常ファイルの版を確かめながら、その中身を写すこともできる。
func (m *Mirror) observeHostTo(ctx context.Context, root *os.File, name string, out io.Writer) (fileVersion, error) {
	parent, err := m.eligibleParent(ctx, root, name)
	var current fileVersion
	if errors.Is(err, errRegularAncestor) {
		return current, nil
	}
	if err == nil && parent != nil {
		if parent != root {
			defer parent.Close()
		}
		current, _, err = hostVersionTo(ctx, fmt.Sprintf("/proc/self/fd/%d/%s", parent.Fd(), path.Base(name)), out)
		if err == nil {
			err = checkMirrorParent(root, name, parent)
		}
	}
	if errors.Is(err, errHostChanged) {
		return fileVersion{kind: '!'}, nil
	}
	return current, err
}

func hostVersion(ctx context.Context, file string) (fileVersion, fs.FileMode, error) {
	return hostVersionTo(ctx, file, nil)
}

func hostVersionTo(ctx context.Context, file string, out io.Writer) (fileVersion, fs.FileMode, error) {
	var v fileVersion
	info, err := os.Lstat(file)
	if errors.Is(err, fs.ErrNotExist) {
		return v, 0, nil
	}
	if err != nil {
		return v, 0, err
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		v.kind = tar.TypeSymlink
		v.target, err = os.Readlink(file)
		if changed := stillHostVersion(file, info); changed != nil {
			return v, 0, changed
		}
		return v, info.Mode(), err
	}
	if !info.Mode().IsRegular() {
		return v, 0, errHostChanged
	}
	f, err := os.OpenFile(file, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ELOOP) {
		return v, 0, errHostChanged
	}
	if err != nil {
		return v, 0, err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil {
		return v, 0, err
	}
	if !sameHostVersion(info, opened) || !opened.Mode().IsRegular() {
		return v, 0, errHostChanged
	}
	h := sha256.New()
	var dst io.Writer = h
	if out != nil {
		dst = io.MultiWriter(h, out)
	}
	if _, err := io.Copy(dst, snapshotReader{ctx, f}); err != nil {
		return v, 0, err
	}
	after, err := f.Stat()
	if err != nil {
		return v, 0, err
	}
	if !sameHostVersion(opened, after) {
		return v, 0, errHostChanged
	}
	// 古い inode を開いている間に、エディターがディレクトリの項目を置き換える
	// ことがある。
	if err := stillHostVersion(file, opened); err != nil {
		return v, 0, err
	}
	v.kind = tar.TypeReg
	v.executable = opened.Mode().Perm() & 0111
	copy(v.digest[:], h.Sum(nil))
	return v, opened.Mode().Perm(), nil
}

func sameHostVersion(a, b fs.FileInfo) bool {
	before := a.Sys().(*syscall.Stat_t)
	after := b.Sys().(*syscall.Stat_t)
	return os.SameFile(a, b) && before.Size == after.Size && before.Mtim == after.Mtim && before.Ctim == after.Ctim
}

func stillHostVersion(name string, expected fs.FileInfo) error {
	current, err := os.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return errHostChanged
	}
	if err != nil {
		return err
	}
	if !sameHostVersion(expected, current) {
		return errHostChanged
	}
	return nil
}

func (m *Mirror) ignored(ctx context.Context, name string) (bool, error) {
	// git check-ignore は、現在のインデックス（追跡しているファイルは反映の
	// 対象のまま）と、利用者のグローバル、リポジトリ、ディレクトリごとの
	// 無視規則の両方を見る。
	cmd := exec.CommandContext(ctx, "git", "-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false", "check-ignore", "--quiet", "--", "./"+name)
	cmd.Dir, cmd.Stderr = m.root, m.log
	for _, v := range os.Environ() {
		if !strings.HasPrefix(v, "GIT_") || strings.HasPrefix(v, "GIT_CONFIG_GLOBAL=") {
			cmd.Env = append(cmd.Env, v)
		}
	}
	err := cmd.Run()
	if err == nil {
		return true, nil
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		// Git は Gitlink そのものを無視対象とは判定しない。セッション中にホストで
		// ステージされた Gitlink の位置には、VM のファイルを反映しない。
		gitlink, err := m.indexGitlink(ctx, []string{name})
		if err == nil && gitlink {
			err = fmt.Errorf("path is a submodule: %w", errHostChanged)
		}
		return false, err
	}
	// Git は Gitlink の配下のパスを判定できない。セッション中にホストで
	// ステージされた Gitlink の配下だけを、反映できないパスとして保留する。
	var dirs []string
	for dir := path.Dir(name); dir != "."; dir = path.Dir(dir) {
		dirs = append(dirs, dir)
	}
	if under, gitlinkErr := m.indexGitlink(ctx, dirs); gitlinkErr != nil {
		return false, errors.Join(err, gitlinkErr)
	} else if under {
		return false, fmt.Errorf("path is inside a submodule: %w", errHostChanged)
	}
	return false, err
}

// indexGitlink は、names のどれかが現在のインデックスで Gitlink かを返す。
func (m *Mirror) indexGitlink(ctx context.Context, names []string) (bool, error) {
	if len(names) == 0 {
		return false, nil
	}
	args := []string{"ls-files", "--stage", "-z", "--"}
	wanted := make(map[string]bool)
	for _, name := range names {
		args = append(args, ":(literal,top)"+name)
		wanted[name] = true
	}
	list, err := gitOutput(ctx, m.root, m.log, args...)
	if err != nil {
		return false, err
	}
	for _, entry := range strings.Split(list, "\x00") {
		metadata, entryName, ok := strings.Cut(entry, "\t")
		if ok && strings.HasPrefix(metadata, "160000 ") && wanted[entryName] {
			return true, nil
		}
	}
	return false, nil
}

// hostEntryExists は、無視規則にかかわらず、入れ子のチェックアウトに入らずに、
// name に通常ファイルかシンボリックリンクがあるかを返す。ないと返すのは確かな
// ときだけで、権限や I/O のエラーはエラーとして返す。
func hostEntryExists(root *os.File, name string) (bool, error) {
	parent, err := mirrorParent(root, name, false)
	// 親がない、ファイルやリンクに置き換わった、入れ子のチェックアウトの中にある、
	// のいずれも、作業ツリーのファイルとしてはない。
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, errHostChanged) {
		return false, nil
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
	return info.Mode().IsRegular() || info.Mode()&fs.ModeSymlink != 0, nil
}

// plainDirectoryAt は、シンボリックリンクをたどらずに、name がホストの作業
// ツリーにある、入れ子のチェックアウトではないディレクトリかを返す。
func plainDirectoryAt(root *os.File, name string) bool {
	parent, err := mirrorParent(root, name, false)
	if err != nil {
		return false
	}
	if parent != root {
		defer parent.Close()
	}
	return plainDirectory(parent, path.Base(name))
}

// plainDirectory は、parent の中の name が、入れ子のチェックアウトではない
// ディレクトリかを返す。シンボリックリンクはたどらない。
func plainDirectory(parent *os.File, name string) bool {
	fd, err := syscall.Openat(int(parent.Fd()), name, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return false
	}
	dir := os.NewFile(uintptr(fd), name)
	defer dir.Close()
	return checkCheckoutBoundary(dir) == nil
}

// eligibleParent は、ファイルの中身を開く前に、ホストの無視規則とディレクトリの
// 境界を確かめる。親が nil なら、そのディレクトリはまだない。
func (m *Mirror) eligibleParent(ctx context.Context, root *os.File, name string) (*os.File, error) {
	if excludedFromSession(name, m.excludes) {
		return nil, errHostChanged
	}
	parent, err := mirrorParent(root, name, false)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	ignored, err := m.ignored(ctx, name)
	if err == nil && ignored {
		err = errHostChanged
	}
	if err != nil {
		if parent != nil && parent != root {
			parent.Close()
		}
		return nil, err
	}
	return parent, nil
}

// checkDirenv は、ホストの direnv 設定がポリシーを作ったときのままであることを
// 公開の直前に確かめる。利用者が選んだ版を反映するときは false にする。
func (m *Mirror) applyFile(ctx context.Context, root *os.File, name string, base fileVersion, want mirrorEntry, contents *os.File, checkDirenv bool) error {
	parent, err := m.eligibleParent(ctx, root, name)
	if errors.Is(err, errRegularAncestor) && want.version.kind == 0 {
		return nil
	}
	if err != nil {
		return err
	}
	if parent != nil && parent != root {
		defer parent.Close()
	}
	var current fileVersion
	var perm fs.FileMode
	var dest string
	if parent != nil {
		dest = fmt.Sprintf("/proc/self/fd/%d/%s", parent.Fd(), path.Base(name))
		current, perm, err = hostVersion(ctx, dest)
		if errors.Is(err, errHostChanged) && want.version.kind == 0 && plainDirectory(parent, path.Base(name)) {
			// 削除するファイルの位置に、通常のディレクトリがある。ファイルはすでに
			// ないので、ディレクトリとその内容には触れずに削除を反映済みにする。
			current, err = fileVersion{}, nil
		}
		if err != nil {
			return err
		}
	}
	if current == want.version {
		if parent != nil {
			return checkMirrorParent(root, name, parent)
		}
		return nil
	}
	if current != base {
		return errHostChanged
	}
	if parent == nil {
		parent, err = mirrorParent(root, name, true)
		if err != nil {
			return err
		}
		defer parent.Close()
		dest = fmt.Sprintf("/proc/self/fd/%d/%s", parent.Fd(), path.Base(name))
	}
	var staged string
	if want.version.kind != 0 {
		staged, err = stageMirrorFile(ctx, path.Dir(dest), current, perm, want, contents)
		if err != nil {
			return err
		}
		defer syscall.Unlink(staged)
	}
	var checked *checkedHostFile
	var published *publishedNotice
	if base.kind != 0 {
		checked, err = pinHostVersion(ctx, dest, base, perm)
		if err != nil {
			return err
		}
		defer checked.file.Close()
	}
	if err := checkMirrorParent(root, name, parent); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := m.checkBeforePublishing(ctx, root, name, want.version.kind != 0, checkDirenv); err != nil {
		return err
	}
	// 除外の一覧は、checkBeforePublishing が Git の管理ディレクトリの今の場所で
	// 更新してある。
	if want.version.kind == tar.TypeSymlink {
		target := path.Clean(path.Join(path.Dir(name), want.version.target))
		if excludedSnapshotPath(target) || excludedFromSession(target, m.excludes) {
			return errHostChanged
		}
	}
	if base.kind == 0 {
		stagedInfo, err := os.Lstat(staged)
		if err != nil {
			return err
		}
		if err := linkNewFile(staged, dest); err != nil {
			if errors.Is(err, fs.ErrExist) {
				return errHostChanged
			}
			return err
		}
		// リンクした直後に利用者が公開名を消したか置き換えたら、VM の版を反映済み
		// として記録しない。利用者の変更はそのまま残し、競合として保留する。
		visible, err := os.Lstat(dest)
		if errors.Is(err, fs.ErrNotExist) || (err == nil && !sameMovedFile(stagedInfo, visible)) {
			return errHostChanged
		}
		if err != nil {
			return err
		}
	} else if err := publishExisting(ctx, dest, path.Join(m.root, path.Dir(name)), checked, staged, want.version.digest, func() error {
		// 親ディレクトリが移動していたら、取り出したホストの版を移動先で戻す。
		return checkMirrorParent(root, name, parent)
	}, m.log); err != nil {
		var notice *publishedNotice
		if !errors.As(err, &notice) {
			return err
		}
		published = notice
	}
	// 公開には固定した記述子を使った。エディターがそのディレクトリを移して
	// いたら、変更は移動先に入っている。元の作業ツリーのパスは保留のままにする。
	if err := checkMirrorParent(root, name, parent); err != nil {
		if published != nil {
			// 退避先は、移動した後の親ディレクトリの場所で示してある。保留したうえで
			// 利用者に伝えられるよう、原因を包む。
			return retained(err, "%v; the directory moved after the VM version was reflected there, so %q stays pending", published, name)
		}
		return err
	}
	if want.version.kind == 0 {
		pruneEmptyParents(root, name, parent)
	}
	if published != nil {
		return published
	}
	return nil
}

// linkNewFile は、新しいファイルを公開する。テストは、公開した直後の利用者の
// 操作を再現するために差し替える。
var linkNewFile = os.Link

// checkBeforePublishing は、公開の直前の確認をまとめる。時間のかかる .envrc の
// 増減の確認を先に行い、Git の管理ディレクトリの場所の取り直し、無視の判定と
// Gitlink の確認、direnv の設定の版の照合を公開の直前に置く。checkDirenv は、
// 利用者が選んだ版を反映するときは false。
func (m *Mirror) checkBeforePublishing(ctx context.Context, root *os.File, name string, adding, checkDirenv bool) error {
	// 削除はコードを持ち込めないので、.envrc の増減までは確かめない。
	if checkDirenv && adding {
		if err := m.verifyEnvrcSet(ctx); err != nil {
			return err
		}
	}
	// 同期の途中で Git の管理ディレクトリが作業ツリーの中の別の名前へ移されて
	// いたら、その中へ公開しない。前の場所も除外のまま残る。
	if err := m.refreshGitDirs(ctx); err != nil {
		return err
	}
	if excludedFromSession(name, m.excludes) {
		return errHostChanged
	}
	// コピーの間に、利用者がこのパスを無視対象にしたり、Gitlink としてステージ
	// したりしたかもしれない。最初の判定で保留されたはずの更新が手元の版を
	// 上書きしないよう、取り直す。
	if ignored, err := m.ignored(ctx, name); err != nil {
		return err
	} else if ignored {
		return errHostChanged
	}
	if checkDirenv {
		return m.verifyDirenvVersions(root)
	}
	return nil
}

func checkMirrorParent(root *os.File, name string, pinned *os.File) error {
	// 作業ツリー自体も移動したかもしれないので、ルートを名前で開き直す。
	publicRoot, err := os.OpenFile(root.Name(), syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) || errors.Is(err, syscall.ELOOP) {
		return errHostChanged
	}
	if err != nil {
		return err
	}
	defer publicRoot.Close()
	visible, err := mirrorParent(publicRoot, name, false)
	if errors.Is(err, fs.ErrNotExist) {
		return errHostChanged
	}
	if err != nil {
		return err
	}
	if visible != publicRoot {
		defer visible.Close()
	}
	pinnedInfo, err := pinned.Stat()
	if err != nil {
		return err
	}
	visibleInfo, err := visible.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(pinnedInfo, visibleInfo) {
		return errHostChanged
	}
	return nil
}

// 公開先の隣に、不可分に公開するためのファイルを用意する。各操作は、コピーに
// 失敗したときの後始末も含め、固定した親を直接使う。
func stageMirrorFile(ctx context.Context, dir string, current fileVersion, perm fs.FileMode, want mirrorEntry, contents *os.File) (string, error) {
	if want.version.kind == tar.TypeSymlink {
		var nonce [16]byte
		if _, err := rand.Read(nonce[:]); err != nil {
			return "", err
		}
		staged := path.Join(dir, fmt.Sprintf(".avi-sync-%x", nonce))
		return staged, os.Symlink(want.version.target, staged)
	}
	f, err := os.CreateTemp(dir, ".avi-sync-")
	if err != nil {
		return "", err
	}
	mode := perm & 0666
	if current.kind != tar.TypeReg {
		mode = 0600
	}
	hash := sha256.New()
	_, err = io.Copy(io.MultiWriter(f, hash), snapshotReader{ctx, io.NewSectionReader(contents, want.offset, want.size)})
	if err == nil && !bytes.Equal(hash.Sum(nil), want.version.digest[:]) {
		err = errors.New("snapshot contents changed during reflection")
	}
	err = errors.Join(err, f.Chmod(mode|want.version.executable), f.Close())
	if err != nil {
		_ = syscall.Unlink(f.Name())
		return "", err
	}
	return f.Name(), nil
}

// 消したファイルのディレクトリのうち、新たに空になったものだけを、深い順に
// 消す。Rmdir は、シンボリックリンクと、ホストにしかないファイルを含む
// ディレクトリには手を付けない。pinned は、削除に使った親ディレクトリ。各段で、
// その名前の今の項目が、pinned か、その前の段で消したディレクトリを含んでいた
// ディレクトリと同じときだけ消す。利用者が親を移して同じ名前に作った別の空の
// ディレクトリは残す。
func pruneEmptyParents(root *os.File, name string, pinned *os.File) {
	expected, err := pinned.Stat()
	if err != nil {
		return
	}
	for dir := path.Dir(name); dir != "."; dir = path.Dir(dir) {
		p, err := mirrorParent(root, dir, false)
		if err != nil {
			return
		}
		entry := fmt.Sprintf("/proc/self/fd/%d/%s", p.Fd(), path.Base(dir))
		removed := false
		if current, err := os.Lstat(entry); err == nil && os.SameFile(current, expected) {
			removed = syscall.Rmdir(entry) == nil
		}
		expected, err = p.Stat()
		if p != root {
			p.Close()
		}
		if !removed || err != nil {
			return
		}
	}
}
