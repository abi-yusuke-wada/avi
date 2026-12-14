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
	"time"
)

type hostReviewPolicy struct {
	all   bool
	paths map[string]bool
	// ポリシーを作るときに読んだホストの direnv 設定と、その版。info が nil
	// なら、そのファイルはなかった。作業ツリーの外のファイルや、入れ子の
	// チェックアウトの中のファイルは、絶対パスで持つ。
	observed []observedHostFile
	// ポリシーを作るときに見つけた、作業ツリー内の .envrc の一覧（名前順）と、
	// その後の増減を調べるための走査の記録。
	listed []string
	scan   *envrcScan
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

// verifyEnvrcSet は、ポリシーを作った後に、ホストで .envrc が増えていないことを
// 確かめる。新しい .envrc が公開するファイルを読み込む可能性は、ほかの方法では
// 排除できない。作業ツリー全体をたどり直すと大きな作業ツリーでは遅いので、
// 変わったディレクトリだけを読み直す（envrcScan）。
func (m *Mirror) verifyEnvrcSet(ctx context.Context) error {
	p := m.review
	if p.all || p.scan == nil {
		return nil
	}
	if err := m.refreshEnvrcScan(ctx, p.scan); err != nil {
		return err
	}
	if len(p.scan.unreadable) != 0 {
		return errDirenvChanged
	}
	for name := range p.scan.names {
		if _, found := slices.BinarySearch(p.listed, name); !found {
			return errDirenvChanged
		}
	}
	return nil
}

// verifyDirenvVersions は、ポリシーを作ったときに読んだホストの direnv 設定が
// 変わっていないことを確かめる。変わっていれば、そのポリシーで通常ファイルを
// 公開できない。軽い確認なので、公開の直前に行う。
func (m *Mirror) verifyDirenvVersions(root *os.File) error {
	if m.review.all {
		return nil
	}
	for _, o := range m.review.observed {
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
		if resolved, _ := traceDir(path.Dir(o.name)); resolved != o.resolved {
			return false
		}
		info, err = lstatOutside(o.name)
	} else {
		info, err = lstatHostFile(root, o.name)
	}
	return err == nil && (info == nil) == (o.info == nil) && (info == nil || sameHostVersion(o.info, info))
}

// envrcScan は、作業ツリーにある .envrc と、たどったディレクトリの状態を記録する。
// 無視されたもの、追跡されていないもの、入れ子のチェックアウトの中にあるものも
// 含め、Git のディレクトリとセッションの成果物は除く。git ls-files は入れ子の
// リポジトリの中を列挙しないので、ディレクトリを直接たどる。シンボリックリンクの
// ディレクトリはたどらない。
//
// ディレクトリに項目を作る、消す、名前を変えると、そのディレクトリの mtime と
// ctime が変わる（POSIX の定め）。そこで2回目からは、状態が変わったディレクトリ
// だけを読み直す。
type envrcScan struct {
	names map[string]bool
	dirs  map[string]dirState
	// 中を一覧できないが、入ることはできるディレクトリ。direnv はその中の
	// .envrc を読めるので、依存先を特定できない。
	unreadable map[string]bool
	reads      int // 読んだディレクトリの数。テストで使う。
}

type dirState struct {
	dev, ino     uint64
	mtime, ctime syscall.Timespec
	// 読んだ時刻に近い時刻に変わったディレクトリは、同じ時刻のうちにさらに
	// 変わっても mtime が変わらないことがある。次回も必ず読み直す。
	racy bool
}

// racySlack は、時刻の粒度の粗いファイルシステムにも足りる余裕。
var racySlack = time.Second

func (m *Mirror) newEnvrcScan(ctx context.Context) (*envrcScan, error) {
	s := &envrcScan{names: map[string]bool{}, dirs: map[string]dirState{}, unreadable: map[string]bool{}}
	return s, m.scanTree(ctx, s, ".")
}

// sortedNames returns the .envrc names found by the scan.
func (s *envrcScan) sortedNames() []string {
	names := make([]string, 0, len(s.names))
	for name := range s.names {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// scanTree records dir and everything below it.
func (m *Mirror) scanTree(ctx context.Context, s *envrcScan, dir string) error {
	subdirs, err := m.scanDir(ctx, s, dir)
	if err != nil {
		return err
	}
	for _, sub := range subdirs {
		if err := m.scanTree(ctx, s, sub); err != nil {
			return err
		}
	}
	return nil
}

// scanDir reads one directory. It records the directory's state from before
// the read and the .envrc directly in it, and returns its subdirectories.
func (m *Mirror) scanDir(ctx context.Context, s *envrcScan, dir string) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.reads++
	delete(s.unreadable, dir)
	delete(s.names, path.Join(dir, ".envrc"))
	abs := filepath.Join(m.root, dir)
	f, err := os.OpenFile(abs, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) || errors.Is(err, syscall.ELOOP) {
		// 消えたか、ディレクトリでなくなった。親ディレクトリの状態が変わっている。
		delete(s.dirs, dir)
		return nil, nil
	}
	if err != nil && !errors.Is(err, fs.ErrPermission) {
		return nil, err
	}
	var entries []fs.DirEntry
	readStart := time.Now()
	if err == nil {
		defer f.Close()
		info, statErr := f.Stat()
		if statErr != nil {
			return nil, statErr
		}
		s.dirs[dir] = newDirState(info, readStart)
		entries, err = f.ReadDir(-1)
	}
	if errors.Is(err, fs.ErrPermission) {
		if info, statErr := os.Lstat(abs); statErr == nil {
			s.dirs[dir] = newDirState(info, readStart)
		}
		// 入ることもできなければ、direnv もその中の .envrc を読めない。
		if syscall.Access(abs, 1) == nil {
			s.unreadable[dir] = true
		}
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var subdirs []string
	for _, entry := range entries {
		name := path.Join(dir, entry.Name())
		// 同期から外した成果物の保存先なども、手元の direnv は読む。そこにある
		// .envrc は依存先をたどれないので、見つけたら全件を確認させる。
		if excludedFromSession(name, m.gitDirs) {
			continue
		}
		if entry.IsDir() {
			if entry.Name() != ".git" {
				subdirs = append(subdirs, name)
			}
		} else if entry.Name() == ".envrc" {
			s.names[name] = true
		}
	}
	return subdirs, nil
}

func newDirState(info fs.FileInfo, readStart time.Time) dirState {
	st := info.Sys().(*syscall.Stat_t)
	latest := time.Unix(st.Mtim.Unix())
	if changed := time.Unix(st.Ctim.Unix()); changed.After(latest) {
		latest = changed
	}
	return dirState{
		dev: st.Dev, ino: st.Ino, mtime: st.Mtim, ctime: st.Ctim,
		racy: !latest.Before(readStart.Add(-racySlack)),
	}
}

func (d dirState) sameDirectory(info fs.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && info.IsDir() && st.Dev == d.dev && st.Ino == d.ino
}

func (d dirState) unchanged(info fs.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return !d.racy && d.sameDirectory(info) && ok && st.Mtim == d.mtime && st.Ctim == d.ctime
}

// refreshEnvrcScan は、前回から状態が変わったディレクトリだけを読み直す。
// 別のディレクトリに置き換わったものは、その下をたどり直す。
func (m *Mirror) refreshEnvrcScan(ctx context.Context, s *envrcScan) error {
	type change struct {
		dir  string
		info fs.FileInfo
		err  error
	}
	var changed []change
	for dir, state := range s.dirs {
		if err := ctx.Err(); err != nil {
			return err
		}
		info, err := os.Lstat(filepath.Join(m.root, dir))
		if err != nil || !state.unchanged(info) {
			changed = append(changed, change{dir, info, err})
		}
	}
	// 親を先に見る。消えたか置き換わったディレクトリ（gone）の下は、その記録を
	// まとめて外すので、個別には見ない。
	slices.SortFunc(changed, func(a, b change) int { return strings.Compare(a.dir, b.dir) })
	gone := make(map[string]bool)
	var rescan []string
	var reread []change
	for _, c := range changed {
		switch {
		case underAny(gone, c.dir):
		case errors.Is(c.err, fs.ErrNotExist) || errors.Is(c.err, syscall.ENOTDIR):
			gone[c.dir] = true
		case c.err != nil:
			// 消えたとは言えない。記録を残して読めないディレクトリとし、
			// verifyEnvrcSet に、作業ツリーを走査し直したポリシーを求めさせる。
			s.unreadable[c.dir] = true
		case !s.dirs[c.dir].sameDirectory(c.info):
			gone[c.dir] = true
			if c.info.IsDir() {
				rescan = append(rescan, c.dir)
			}
		default:
			reread = append(reread, c)
		}
	}
	if err := s.forget(ctx, gone); err != nil {
		return err
	}
	for _, dir := range rescan {
		if err := m.scanTree(ctx, s, dir); err != nil {
			return err
		}
	}
	for _, c := range reread {
		subdirs, err := m.scanDir(ctx, s, c.dir)
		if err != nil {
			return err
		}
		// 分類した後に置き換わったディレクトリを読んでいたら、既知の子も別物かも
		// しれない。この公開は保留させ、作業ツリーを走査し直したポリシーを求める。
		if state, ok := s.dirs[c.dir]; !ok || !state.sameDirectory(c.info) {
			return errDirenvChanged
		}
		for _, sub := range subdirs {
			if _, known := s.dirs[sub]; !known {
				if err := m.scanTree(ctx, s, sub); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// forget は、gone のディレクトリとその下を、走査の記録から外す。多くの
// ディレクトリが消えても、記録を一度だけたどる。
func (s *envrcScan) forget(ctx context.Context, gone map[string]bool) error {
	if len(gone) == 0 {
		return nil
	}
	for _, records := range []map[string]bool{s.names, s.unreadable} {
		for name := range records {
			if err := ctx.Err(); err != nil {
				return err
			}
			if underAny(gone, name) {
				delete(records, name)
			}
		}
	}
	for name := range s.dirs {
		if err := ctx.Err(); err != nil {
			return err
		}
		if underAny(gone, name) {
			delete(s.dirs, name)
		}
	}
	return nil
}

// underAny は、name が dirs のどれか（作業ツリーの直下を表す "." を含む）か、
// その下にあるかを返す。
func underAny(dirs map[string]bool, name string) bool {
	if len(dirs) == 0 {
		return false
	}
	if dirs["."] {
		return true
	}
	for ; name != "."; name = path.Dir(name) {
		if dirs[name] {
			return true
		}
	}
	return false
}

// lstatOutside は、作業ツリーの外のファイルの情報を返す。ないときは nil。
func lstatOutside(file string) (fs.FileInfo, error) {
	info, err := os.Lstat(file)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return nil, nil
	}
	return info, err
}

// traceDir は、dir のシンボリックリンクをたどった先と、たどる途中で調べた
// パス（シンボリックリンク自体を含む）を返す。たどれなければ "" を返す。
func traceDir(dir string) (string, []string) {
	var visited []string
	rest := strings.Split(path.Clean(dir), "/")
	current := "/"
	for links := 0; len(rest) > 0; {
		part := rest[0]
		rest = rest[1:]
		switch part {
		case "", ".":
			continue
		case "..":
			current = path.Dir(current)
			continue
		}
		next := path.Join(current, part)
		visited = append(visited, next)
		info, err := os.Lstat(next)
		if err != nil {
			return "", visited
		}
		if info.Mode()&fs.ModeSymlink == 0 {
			if !info.IsDir() {
				return "", visited
			}
			current = next
			continue
		}
		if links++; links > 40 {
			return "", visited
		}
		target, err := os.Readlink(next)
		if err != nil {
			return "", visited
		}
		if path.IsAbs(target) {
			current = "/"
		}
		rest = append(strings.Split(target, "/"), rest...)
	}
	return current, visited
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
			scan, err := m.newEnvrcScan(ctx)
			if err != nil {
				return p, fmt.Errorf("locate direnv configuration: %w", err)
			}
			if len(scan.unreadable) != 0 {
				// 中を一覧できないディレクトリにも、direnv が読む .envrc があるかもしれない。
				return hostReviewPolicy{all: true}, nil
			}
			p.scan, p.listed = scan, scan.sortedNames()
			for _, name := range p.listed {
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
			resolved, visited := traceDir(path.Dir(file))
			// 参照経路のうち作業ツリーの中にあるもの（シンボリックリンクを含む）は、
			// VM が書き換えて読み込み先を変えられないよう、確認の対象にする。
			for _, v := range visited {
				if !strings.HasPrefix(v, m.root+"/") {
					continue
				}
				for part := strings.TrimPrefix(v, m.root+"/"); part != "."; part = path.Dir(part) {
					p.paths[part] = true
					if w := want[part].version; w.kind == tar.TypeSymlink && w != m.base[part] {
						return hostReviewPolicy{all: true}, nil
					}
				}
			}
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
