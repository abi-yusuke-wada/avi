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
	"sort"
	"strings"
	"syscall"
)

// Mirror keeps the last VM version accepted for each working-tree file.
// Its caller serializes operations.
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
	published map[string]bool // Paths shared with the host, including untracked files later ignored.
	pending   map[string]mirrorConflict
	review    hostReviewPolicy
}

type fileVersion struct {
	kind       byte // Zero denotes a missing file.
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

// A worktree's Git directory and its shared object/config directory can live
// inside the worktree under ordinary names. Exclude both from either side of
// a sync, including paths selected by a previous snapshot.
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

// readMirrorArchive validates the complete input before any worktree changes.
// The payload of each regular entry is contiguous in Avi's uncompressed tar.
// Record its physical offset so changed files can be read directly afterward.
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
	info, err := f.Stat()
	if err != nil {
		return nil, nil, err
	}
	// tar.Reader accepts EOF at a header boundary. A partial listing must not
	// be interpreted as deletions; tar.Writer.Close emits two zero blocks.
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
		// tar.Reader expands sparse entries; their logical data is not a
		// contiguous slice of the archive. Snapshot never emits these.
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
	// Require the trailer immediately after the last entry. In particular,
	// zero bytes inside a file cannot stand in for a missing trailer.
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

// Apply installs completed VM changes in the host worktree without writing to
// the Git index. A path with an overlapping local edit remains pending.
func (m *Mirror) Apply(ctx context.Context, archive string) ([]string, error) {
	conflicts, _, err := m.reconcile(ctx, archive, "", false)
	return conflicts, err
}

// Resolve accepts a user decision for the exact host and VM versions observed
// at the last conflict. Keep-host consumes only this VM change.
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

// DescribeConflict reports what happened on each side of a pending file.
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

// RequiresHostReview reports paths that host tools can execute without an
// explicit action: direnv reevaluates Nix files and .envrc, and agent, editor,
// dev container and Git hook settings can run commands. VM changes to these
// paths are reported as conflicts instead of being reflected automatically.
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
	want, held, err := readMirrorSnapshot(ctx, contents, m.excludes)
	if err != nil {
		return m.conflicts(), "", err
	}
	root, err := os.Open(m.root)
	if err != nil {
		return m.conflicts(), "", err
	}
	defer root.Close()
	if resolving != "" {
		if excludedFromSession(resolving, held) {
			return m.conflicts(), "", fmt.Errorf("the VM has %q in a submodule or nested repository, which Avi does not reflect", resolving)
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
			// Keeping a private, ignored host file must never publish it
			// to a later verification checkout. 公開済みのファイルは、後から
			// 無視対象になって自動反映できなくなっても、実在する限り検証に含める。
			// 有無を確かめられなければ、保留と共有の記録を変えずに戻る。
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

	for name := range m.pending {
		if !excludedFromSession(name, held) && m.base[name] == want[name].version {
			delete(m.pending, name)
		}
	}
	var names []string
	for name := range m.base {
		if _, ok := want[name]; !ok && !excludedFromSession(name, held) {
			names = append(names, name)
		}
	}
	// Remove old entries before additions so file/directory replacements work.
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
			// 反映はできた。退避した版の場所だけを知らせる。
			retained = append(retained, fmt.Errorf("reflect VM change to %q: %w", name, notice))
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

var errHostChanged = errors.New("host path changed")
var errRegularAncestor = fmt.Errorf("ancestor is a regular file: %w", errHostChanged)

// mirrorParent pins every ancestor without traversing symlinks and refuses to
// enter a nested checkout. The caller closes the result unless it is root.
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
		// Linux reports ENOTDIR for both a file and a symlink with these
		// flags. Only a confirmed regular file proves its child is absent.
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

// observeHostTo optionally copies regular file contents as their version is checked.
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
	// Editors can replace the directory entry while its old inode is open.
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
	// Git check-ignore consults both the current index (tracked files remain
	// eligible) and the user's global, repository and per-directory ignores.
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

// indexGitlink reports whether one of names is a gitlink in the current index.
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

// hostEntryExists reports whether a regular file or symlink is at name,
// regardless of ignore rules, without entering a nested checkout. It reports
// absence only when it is certain; permission and I/O errors are returned.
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

// plainDirectoryAt reports whether name is a directory in the host worktree
// that is not a nested checkout, without following symlinks.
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

// plainDirectory reports whether name in parent is a directory that is not a
// nested checkout. It does not follow a symlink.
func plainDirectory(parent *os.File, name string) bool {
	fd, err := syscall.Openat(int(parent.Fd()), name, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return false
	}
	dir := os.NewFile(uintptr(fd), name)
	defer dir.Close()
	return checkCheckoutBoundary(dir) == nil
}

// eligibleParent checks the host's ignore and directory boundaries before
// opening file contents. A nil parent means its directory does not exist yet.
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
	// Publication used the pinned descriptor. If an editor moved its directory,
	// the change landed there; leave the original worktree path pending.
	if err := checkMirrorParent(root, name, parent); err != nil {
		if published != nil {
			// 退避先は、移動した後の親ディレクトリの場所で示してある。保留したうえで
			// 利用者に伝えられるよう、原因を包む。
			return retained(err, "%v; the directory moved after the VM version was reflected there, so %q stays pending", published, name)
		}
		return err
	}
	if want.version.kind == 0 {
		pruneEmptyParents(root, name)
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
	// Reopen the root by name as the worktree itself may also have moved.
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

// Prepare a sibling of the destination for atomic publication. Each operation
// uses the pinned parent directly, including cleanup if copying fails.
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

// Remove only newly empty directories of a deleted file, deepest first.
// Rmdir leaves symlinks and directories containing any host-only file intact.
func pruneEmptyParents(root *os.File, name string) {
	for dir := path.Dir(name); dir != "."; dir = path.Dir(dir) {
		p, err := mirrorParent(root, dir, false)
		if err != nil {
			return
		}
		err = syscall.Rmdir(fmt.Sprintf("/proc/self/fd/%d/%s", p.Fd(), path.Base(dir)))
		if p != root {
			p.Close()
		}
		if err != nil {
			return
		}
	}
}
