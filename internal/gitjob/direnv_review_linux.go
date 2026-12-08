package gitjob

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
)

type hostReviewPolicy struct {
	all   bool
	paths map[string]bool
	// ポリシーを作るときに読んだホストの direnv 設定と、その版。info が nil
	// なら、そのファイルはなかった。作業ツリーの外のファイルは絶対パスで持つ。
	observed []observedHostFile
	// ポリシーを作るときに見つけた、作業ツリー内の .envrc の一覧。
	listed []string
}

type observedHostFile struct {
	name string
	info fs.FileInfo
}

func (p hostReviewPolicy) requires(name string) bool {
	return p.all || p.paths[name] || RequiresHostReview(name)
}

var errDirenvChanged = fmt.Errorf("direnv configuration changed: %w", errHostChanged)

// verifyDirenv は、ポリシーを作ったときに読んだホストの direnv 設定が変わって
// いないことを確かめる。変わっていれば、そのポリシーで通常ファイルを公開できない。
// listing が true なら、.envrc の一覧も取り直し、ホストで .envrc が増えたり
// 減ったりしていないことも確かめる。一覧の取得は、無視された大きな作業ツリー
// では 1 回 0.1 秒ほどかかるが、新しい .envrc が公開するファイルを読み込む
// 可能性を、ほかの方法では排除できない。
func (m *Mirror) verifyDirenv(ctx context.Context, root *os.File, listing bool) error {
	p := m.review
	if p.all {
		return nil
	}
	for _, o := range p.observed {
		var info fs.FileInfo
		var err error
		if path.IsAbs(o.name) {
			info, err = lstatOutside(o.name)
		} else {
			info, err = lstatHostFile(root, o.name)
		}
		if err != nil || (info == nil) != (o.info == nil) || (info != nil && !sameHostVersion(o.info, info)) {
			return errDirenvChanged
		}
	}
	if !listing {
		return nil
	}
	listed, err := m.hostEnvrcFiles(ctx)
	if err != nil {
		return err
	}
	if !slices.Equal(listed, p.listed) {
		return errDirenvChanged
	}
	return nil
}

// hostEnvrcFiles は、作業ツリー内の .envrc を名前順に返す。無視されたもの、
// 追跡されていないものも含める。セッションの成果物と Git のディレクトリは除く。
func (m *Mirror) hostEnvrcFiles(ctx context.Context) ([]string, error) {
	args := []string{"ls-files", "--cached", "--others", "-z", "--", ":(glob)**/.envrc"}
	for _, dir := range m.excludes {
		args = append(args, ":(exclude,top,literal)"+dir)
	}
	list, err := gitOutput(ctx, m.root, m.log, args...)
	if err != nil {
		return nil, fmt.Errorf("locate direnv configuration: %w", err)
	}
	var names []string
	for _, name := range strings.Split(list, "\x00") {
		if name != "" && !excludedFromSession(name, m.excludes) {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return slices.Compact(names), nil
}

// lstatOutside は、作業ツリーの外のファイルの情報を返す。ないときは nil。
func lstatOutside(file string) (fs.FileInfo, error) {
	info, err := os.Lstat(file)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return nil, nil
	}
	return info, err
}

// lstatHostFile returns nil when name or one of its directories is absent.
func lstatHostFile(root *os.File, name string) (fs.FileInfo, error) {
	parent, err := openSnapshotParent(root, name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if parent != root {
		defer parent.Close()
	}
	info, err := os.Lstat(fmt.Sprintf("/proc/self/fd/%d/%s", parent.Fd(), path.Base(name)))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return info, err
}

const maxEnvrcSize = 64 << 10

// Recognize only direct direnv source directives with literal relative paths.
// Any other shell program can compute filenames or execute arbitrary project
// files, so its dependencies are the entire worktree. Never evaluate it here.
var literalSource = regexp.MustCompile(`^source_env(?:_if_exists)?[ \t]+("[a-zA-Z0-9_./-]+"|'[a-zA-Z0-9_./-]+'|[a-zA-Z0-9_./-]+)(?:[ \t]+#.*)?$`)

func (m *Mirror) direnvReview(ctx context.Context, root, archive *os.File, want map[string]mirrorEntry) (hostReviewPolicy, error) {
	var todo []string
	for name := range want {
		if path.Base(name) == ".envrc" {
			todo = append(todo, name)
		}
	}
	// Most projects have just a root .envrc. If it's dynamic (for example
	// use flake), decide immediately without walking ignored build trees.
	todo = append(todo, ".envrc")
	p := hostReviewPolicy{paths: make(map[string]bool)}
	inside, ok := m.ancestorEnvrc(&p)
	if !ok {
		return hostReviewPolicy{all: true}, nil
	}
	todo = append(todo, inside...)
	seen := make(map[string]bool)
	for listedHost := false; len(todo) > 0 || !listedHost; {
		if len(todo) == 0 {
			// Ignored and untracked .envrc files on the host can load tracked
			// code. Session artifacts and Git's own directories are separate.
			// 一覧はキャッシュせず、毎回取り直す。キャッシュすると、ホストで追加された
			// .envrc を見落とす。無視された 10 万ファイルを含む作業ツリーでも、
			// 計測では 1 回 0.1 秒未満で済む。--exclude-standard は付けない。
			listed, err := m.hostEnvrcFiles(ctx)
			if err != nil {
				return p, err
			}
			p.listed = listed
			todo = append(todo, listed...)
			listedHost = true
			continue
		}
		name := todo[len(todo)-1]
		todo = todo[:len(todo)-1]
		if seen[name] {
			continue
		}
		if err := ctx.Err(); err != nil {
			return p, err
		}
		seen[name] = true
		// An approved dependency can also be redirected by replacing a
		// directory on its path. A VM symlink requires a fresh review even
		// when its target is a different ordinary file in this worktree.
		for part := name; part != "."; part = path.Dir(part) {
			p.paths[part] = true
			if v := want[part].version; v.kind == tar.TypeSymlink && v != m.base[part] {
				return hostReviewPolicy{all: true}, nil
			}
		}
		if len(seen) > 128 || excludedSnapshotPath(name) || excludedFromSession(name, m.excludes) {
			return hostReviewPolicy{all: true}, nil
		}
		hostText, info, ok := readHostEnvrc(root, name)
		if !ok {
			return hostReviewPolicy{all: true}, nil
		}
		p.observed = append(p.observed, observedHostFile{name, info})
		sources := []string{hostText}
		// Include proposed scripts: approving an .envrc later must not
		// silently authorize another file already published in this batch.
		if e, exists := want[name]; exists && e.version != m.base[name] {
			if e.version.kind != tar.TypeReg || e.size > maxEnvrcSize {
				return hostReviewPolicy{all: true}, nil
			}
			buf := make([]byte, e.size)
			if _, err := archive.ReadAt(buf, e.offset); err != nil {
				return p, err
			}
			sources = append(sources, string(buf))
		}
		for _, source := range sources {
			refs, ok := literalSources(source)
			if !ok {
				return hostReviewPolicy{all: true}, nil
			}
			for _, ref := range refs {
				todo = append(todo, path.Join(path.Dir(name), ref))
			}
		}
	}
	return p, nil
}

// literalSources は、direnv の設定が読み込む相対パスを返す。読み込み先を
// 特定できない行があれば false を返す。
func literalSources(source string) ([]string, bool) {
	var refs []string
	for _, line := range strings.Split(source, "\n") {
		line = strings.Trim(line, " \t")
		if line == "" || strings.HasPrefix(line, "#") || line == ":" {
			continue
		}
		match := literalSource.FindStringSubmatch(line)
		if match == nil {
			return nil, false
		}
		ref := strings.Trim(match[1], "'\"")
		if path.IsAbs(ref) || strings.Contains("/"+ref+"/", "/../") || path.Clean(ref) == "." {
			return nil, false
		}
		refs = append(refs, ref)
	}
	return refs, true
}

// ancestorEnvrc は、作業ツリーの外にある親ディレクトリの .envrc と、それらが
// 読み込むファイルをたどる。direnv は、作業ツリーに .envrc がなければ親
// ディレクトリの .envrc を使い、親ディレクトリにいるときもそれを読み込む。
// その設定が読み込む作業ツリー内のパスを返す。読み込み先を特定できなければ
// false を返す。読んだファイルとその版は p.observed に記録する。
func (m *Mirror) ancestorEnvrc(p *hostReviewPolicy) ([]string, bool) {
	var todo, inside []string
	for dir := path.Dir(m.root); dir != m.DirenvSearchStop; dir = path.Dir(dir) {
		todo = append(todo, path.Join(dir, ".envrc"))
		if dir == "/" || dir == "." {
			break
		}
	}
	seen := make(map[string]bool)
	for len(todo) > 0 {
		file := todo[len(todo)-1]
		todo = todo[:len(todo)-1]
		if seen[file] {
			continue
		}
		seen[file] = true
		if len(seen) > 128 {
			return nil, false
		}
		// 途中のシンボリックリンクをたどって作業ツリーに入る参照は、作業ツリー
		// 内のパスとして扱う。VM の版の確認もそちらで行う。
		if name, ok := m.insideWorktree(file); ok {
			inside = append(inside, name)
			continue
		}
		text, info, ok := readEnvrcFile(file)
		if !ok {
			return nil, false
		}
		p.observed = append(p.observed, observedHostFile{file, info})
		refs, ok := literalSources(text)
		if !ok {
			return nil, false
		}
		for _, ref := range refs {
			todo = append(todo, path.Join(path.Dir(file), ref))
		}
	}
	return inside, true
}

// insideWorktree は、絶対パス file が作業ツリー内を指していれば、作業ツリーからの
// 相対パスを返す。親ディレクトリのシンボリックリンクはたどる。
func (m *Mirror) insideWorktree(file string) (string, bool) {
	relative := func(p string) (string, bool) {
		if !strings.HasPrefix(p, m.root+"/") {
			return "", false
		}
		return strings.TrimPrefix(p, m.root+"/"), true
	}
	if name, ok := relative(file); ok {
		return name, true
	}
	dir, err := filepath.EvalSymlinks(path.Dir(file))
	if err != nil {
		return "", false
	}
	if dir == m.root {
		return path.Base(file), true
	}
	return relative(path.Join(dir, path.Base(file)))
}

// An absent optional source is still a protected path if it is created later.
// Anything we cannot inspect safely (including symlinks) needs full review.
// The returned info identifies the version read, or is nil for an absent file.
func readHostEnvrc(root *os.File, name string) (string, fs.FileInfo, bool) {
	parent, err := openSnapshotParent(root, name)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil, true
	}
	if err != nil {
		return "", nil, false
	}
	if parent != root {
		defer parent.Close()
	}
	return readEnvrcFile(fmt.Sprintf("/proc/self/fd/%d/%s", parent.Fd(), path.Base(name)))
}

// readEnvrcFile reads a regular direnv file. A missing file or directory is
// reported as absent; any other problem requires full review.
func readEnvrcFile(file string) (string, fs.FileInfo, bool) {
	selected, err := os.Lstat(file)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return "", nil, true
	}
	if err != nil || !selected.Mode().IsRegular() || selected.Size() > maxEnvrcSize {
		return "", nil, false
	}
	f, err := os.OpenFile(file, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", nil, false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !sameHostVersion(info, selected) {
		return "", nil, false
	}
	b, err := io.ReadAll(io.LimitReader(f, maxEnvrcSize+1))
	ok := err == nil && int64(len(b)) == info.Size() && stillHostVersion(file, info) == nil
	return string(b), selected, ok
}
