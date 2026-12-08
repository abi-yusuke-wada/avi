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
	// なら、そのファイルはなかった。作業ツリーの外のファイルや、入れ子の
	// チェックアウトの中のファイルは、絶対パスで持つ。
	observed []observedHostFile
	// ポリシーを作るときに見つけた、作業ツリー内の .envrc の一覧。
	listed []string
}

type observedHostFile struct {
	name string
	info fs.FileInfo
	// 絶対パスで持つファイルでは、親ディレクトリのシンボリックリンクをたどった
	// 先も記録する。リンクを付け替えて読み込み先を変えたことに気づけるようにする。
	resolved string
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
// 可能性を、ほかの方法では排除できない。時間のかかる一覧を先に取り、版の照合を
// 公開の直前に置く。
func (m *Mirror) verifyDirenv(ctx context.Context, root *os.File, listing bool) error {
	p := m.review
	if p.all {
		return nil
	}
	if listing {
		listed, err := m.envrcFiles(ctx)
		if err != nil {
			return err
		}
		if !slices.Equal(listed, p.listed) {
			return errDirenvChanged
		}
	}
	for _, o := range p.observed {
		if !o.unchanged(root) {
			return errDirenvChanged
		}
	}
	return nil
}

func (o observedHostFile) unchanged(root *os.File) bool {
	var info fs.FileInfo
	var err error
	if path.IsAbs(o.name) {
		if resolvedDir(o.name) != o.resolved {
			return false
		}
		info, err = lstatOutside(o.name)
	} else {
		info, err = lstatHostFile(root, o.name)
	}
	return err == nil && (info == nil) == (o.info == nil) && (info == nil || sameHostVersion(o.info, info))
}

// envrcFiles は、作業ツリー内の .envrc を名前順に返す。無視されたもの、追跡されて
// いないもの、入れ子のチェックアウトの中にあるものも含める。Git のディレクトリと
// セッションの成果物は除く。git ls-files は入れ子のリポジトリの中を列挙しない
// ので、ディレクトリを直接たどる。シンボリックリンクのディレクトリはたどらない。
func (m *Mirror) envrcFiles(ctx context.Context) ([]string, error) {
	var names []string
	err := filepath.WalkDir(m.root, func(file string, entry fs.DirEntry, err error) error {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if file == m.root {
			return err
		}
		name := strings.TrimPrefix(file, m.root+"/")
		if err != nil {
			// 中を一覧できないディレクトリでも、direnv は .envrc を読めることがある。
			if entry != nil && entry.IsDir() {
				if _, statErr := os.Lstat(path.Join(file, ".envrc")); statErr == nil {
					names = append(names, path.Join(name, ".envrc"))
				}
				return filepath.SkipDir
			}
			return nil
		}
		if entry.IsDir() {
			if entry.Name() == ".git" || excludedFromSession(name, m.excludes) {
				return filepath.SkipDir
			}
			return nil
		}
		if entry.Name() == ".envrc" && !excludedFromSession(name, m.excludes) {
			names = append(names, name)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("locate direnv configuration: %w", err)
	}
	slices.Sort(names)
	return names, nil
}

// lstatOutside は、作業ツリーの外のファイルの情報を返す。ないときは nil。
func lstatOutside(file string) (fs.FileInfo, error) {
	info, err := os.Lstat(file)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return nil, nil
	}
	return info, err
}

// resolvedDir は、file の親ディレクトリのシンボリックリンクをたどった先を返す。
// たどれなければ "" を返す。
func resolvedDir(file string) string {
	dir, err := filepath.EvalSymlinks(path.Dir(file))
	if err != nil {
		return ""
	}
	return dir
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

// direnvReview は、ホストの direnv が読み込みうるファイルを調べ、VM の変更を
// 自動で反映してはいけないパスを決める。作業ツリーの中のファイルは名前（todo）で、
// 作業ツリーの外のファイルと入れ子のチェックアウトの中のファイルは絶対パス
// （outside）でたどる。direnv は作業ツリーに .envrc がなければ親ディレクトリの
// .envrc を使い、親ディレクトリにいるときもそれを読み込むので、親ディレクトリの
// .envrc もたどる。
func (m *Mirror) direnvReview(ctx context.Context, root, archive *os.File, want map[string]mirrorEntry) (hostReviewPolicy, error) {
	var todo, outside []string
	for name := range want {
		if path.Base(name) == ".envrc" {
			todo = append(todo, name)
		}
	}
	// Most projects have just a root .envrc. If it's dynamic (for example
	// use flake), decide immediately without walking ignored build trees.
	todo = append(todo, ".envrc")
	for dir := path.Dir(m.root); dir != m.DirenvSearchStop; dir = path.Dir(dir) {
		outside = append(outside, path.Join(dir, ".envrc"))
		if dir == "/" || dir == "." {
			break
		}
	}
	p := hostReviewPolicy{paths: make(map[string]bool)}
	seen := make(map[string]bool)
	for listedHost := false; len(todo) > 0 || len(outside) > 0 || !listedHost; {
		if err := ctx.Err(); err != nil {
			return p, err
		}
		if len(seen) > 128 {
			return hostReviewPolicy{all: true}, nil
		}
		if len(todo) == 0 && len(outside) == 0 {
			// Ignored and untracked .envrc files on the host can load tracked
			// code. Session artifacts and Git's own directories are separate.
			// 一覧はキャッシュせず、毎回取り直す。キャッシュすると、ホストで追加された
			// .envrc を見落とす。
			listed, err := m.envrcFiles(ctx)
			if err != nil {
				return p, err
			}
			p.listed = listed
			for _, name := range listed {
				if inNestedCheckout(root, name) {
					outside = append(outside, path.Join(m.root, name))
				} else {
					todo = append(todo, name)
				}
			}
			listedHost = true
			continue
		}
		if len(todo) == 0 {
			file := outside[len(outside)-1]
			outside = outside[:len(outside)-1]
			if seen[file] {
				continue
			}
			seen[file] = true
			resolved := resolvedDir(file)
			if name, ok := m.sessionName(root, file, resolved); ok {
				// シンボリックリンクをたどって作業ツリーに入る参照は、作業ツリー内の
				// 名前として扱い、VM の版もそちらで確かめる。たどった経路も記録する。
				info, err := lstatOutside(file)
				if err != nil {
					return hostReviewPolicy{all: true}, nil
				}
				p.observed = append(p.observed, observedHostFile{file, info, resolved})
				todo = append(todo, name)
				continue
			}
			text, info, ok := readEnvrcFile(file)
			if !ok {
				return hostReviewPolicy{all: true}, nil
			}
			p.observed = append(p.observed, observedHostFile{file, info, resolved})
			refs, ok := literalSources(text)
			if !ok {
				return hostReviewPolicy{all: true}, nil
			}
			// direnv は読み込むファイルのディレクトリ（シンボリックリンクをたどった
			// 先）を基準に、相対パスを解決する。
			dir := resolved
			if dir == "" {
				dir = path.Dir(file)
			}
			for _, ref := range refs {
				outside = append(outside, path.Join(dir, ref))
			}
			continue
		}
		name := todo[len(todo)-1]
		todo = todo[:len(todo)-1]
		if seen[name] {
			continue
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
		if excludedSnapshotPath(name) || excludedFromSession(name, m.excludes) {
			return hostReviewPolicy{all: true}, nil
		}
		if inNestedCheckout(root, name) {
			// 入れ子のチェックアウトの中は、作業ツリーの外のファイルとしてたどる。
			outside = append(outside, path.Join(m.root, name))
			continue
		}
		hostText, info, ok := readHostEnvrc(root, name)
		if !ok {
			return hostReviewPolicy{all: true}, nil
		}
		p.observed = append(p.observed, observedHostFile{name: name, info: info})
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

// sessionName は、絶対パス file が、セッションで扱う作業ツリー内のファイルを
// 指していれば、作業ツリーからの相対パスを返す。resolved は file の親ディレクトリ
// のシンボリックリンクをたどった先（たどれなければ ""）。入れ子のチェックアウトや
// セッションから除いたディレクトリの中は、作業ツリーの外として扱う。
func (m *Mirror) sessionName(root *os.File, file, resolved string) (string, bool) {
	target := file
	if resolved != "" {
		target = path.Join(resolved, path.Base(file))
	}
	if !strings.HasPrefix(target, m.root+"/") {
		return "", false
	}
	name := strings.TrimPrefix(target, m.root+"/")
	if excludedFromSession(name, m.excludes) || inNestedCheckout(root, name) {
		return "", false
	}
	return name, true
}

// inNestedCheckout reports whether name is inside a nested checkout.
func inNestedCheckout(root *os.File, name string) bool {
	parent, err := openSnapshotParent(root, name)
	if err == nil && parent != root {
		parent.Close()
	}
	return errors.Is(err, errNestedCheckout)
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
