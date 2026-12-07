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
	"regexp"
	"strings"
	"syscall"
)

type hostReviewPolicy struct {
	all   bool
	paths map[string]bool
	// ポリシーを作るときに読んだホストの direnv 設定と、その版。info が nil
	// なら、そのファイルはなかった。
	observed []observedHostFile
}

type observedHostFile struct {
	name string
	info fs.FileInfo
}

func (p hostReviewPolicy) requires(name string) bool {
	return p.all || p.paths[name] || RequiresHostReview(name)
}

var errDirenvChanged = fmt.Errorf("direnv configuration changed: %w", errHostChanged)

// verify は、ポリシーを作ったときに読んだホストの direnv 設定が変わっていない
// ことを確かめる。変わっていれば、そのポリシーで通常ファイルを公開できない。
func (p hostReviewPolicy) verify(root *os.File) error {
	if p.all {
		return nil
	}
	for _, o := range p.observed {
		info, err := lstatHostFile(root, o.name)
		if err != nil || (info == nil) != (o.info == nil) || (info != nil && !sameHostVersion(o.info, info)) {
			return errDirenvChanged
		}
	}
	return nil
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
	seen := make(map[string]bool)
	for listedHost := false; len(todo) > 0 || !listedHost; {
		if len(todo) == 0 {
			// Ignored and untracked .envrc files on the host can load tracked
			// code. Session artifacts and Git's own directories are separate.
			// 一覧はキャッシュせず、毎回取り直す。キャッシュすると、ホストで追加された
			// .envrc を見落とす。無視された 10 万ファイルを含む作業ツリーでも、
			// 計測では 1 回 0.1 秒未満で済む。--exclude-standard は付けない。
			args := []string{"ls-files", "--cached", "--others", "-z", "--", ":(glob)**/.envrc"}
			for _, dir := range m.excludes {
				args = append(args, ":(exclude,top,literal)"+dir)
			}
			list, err := gitOutput(ctx, m.root, m.log, args...)
			if err != nil {
				return p, fmt.Errorf("locate direnv configuration: %w", err)
			}
			for _, name := range strings.Split(list, "\x00") {
				if name != "" && !excludedFromSession(name, m.excludes) {
					todo = append(todo, name)
				}
			}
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
			for _, line := range strings.Split(source, "\n") {
				line = strings.Trim(line, " \t")
				if line == "" || strings.HasPrefix(line, "#") || line == ":" {
					continue
				}
				match := literalSource.FindStringSubmatch(line)
				if match == nil {
					return hostReviewPolicy{all: true}, nil
				}
				ref := strings.Trim(match[1], "'\"")
				if path.IsAbs(ref) || strings.Contains("/"+ref+"/", "/../") || path.Clean(ref) == "." {
					return hostReviewPolicy{all: true}, nil
				}
				todo = append(todo, path.Join(path.Dir(name), ref))
			}
		}
	}
	return p, nil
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
	file := fmt.Sprintf("/proc/self/fd/%d/%s", parent.Fd(), path.Base(name))
	selected, err := os.Lstat(file)
	if errors.Is(err, fs.ErrNotExist) {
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
