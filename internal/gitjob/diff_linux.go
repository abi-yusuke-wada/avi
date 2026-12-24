package gitjob

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"
	"syscall"
)

// DiffKeeping は Diff と同じだが、keep のうち作業ツリーに今もあるファイルを、
// 無視対象になっていても差分に含める。取り込みで進めた基準と同じ版になるよう、
// リポジトリに設定された外部のフィルターは動かさない。
func DiffKeeping(ctx context.Context, workdir, gitDir, commit string, keep []string, patch, log io.Writer) error {
	filters, err := disabledFilters(ctx, workdir, repositoryEnv(workdir, gitDir), log)
	if err != nil {
		return fmt.Errorf("read Git filters: %w", err)
	}
	ctx = withGitConfig(ctx, filters)
	return diff(ctx, workdir, gitDir, commit, patch, log, func(_ string, env []string) error {
		return forceAdd(ctx, workdir, env, keep, log)
	})
}

// forceAdd は、names のうち作業ツリーに通常ファイルかシンボリックリンクとして
// あるものを、無視規則にかかわらず一時インデックスに加える。親ディレクトリの
// シンボリックリンクの先や、入れ子のチェックアウトの中にあるものは加えない。
func forceAdd(ctx context.Context, workdir string, env, names []string, log io.Writer) error {
	if len(names) == 0 {
		return nil
	}
	root, err := os.Open(workdir)
	if err != nil {
		return err
	}
	defer root.Close()
	for attempt := 1; ; attempt++ {
		listed, err := presentWorktreeEntries(root, names)
		if err != nil || len(listed) == 0 {
			return err
		}
		var list bytes.Buffer
		for _, name := range listed {
			list.WriteString(name)
			list.WriteByte(0)
		}
		// git add --force は、確かめた後にディレクトリに置き換わったパスの下の、
		// 共有していない無視ファイルまで加える。update-index は無視規則を見ず、
		// ディレクトリもたどらないので、一覧のパスだけを加える。パスが多くても
		// コマンドラインの上限にかからないよう、標準入力で渡す。
		err = runGitInput(ctx, workdir, env, &list, log, log, "update-index", "--add", "-z", "--stdin")
		if err == nil {
			return dropGitlinks(ctx, workdir, env, listed, log)
		}
		if ctx.Err() != nil || attempt == forceAddAttempts {
			return err
		}
		// 一覧を作った後に、VM のプロセスがファイルを消すか、ディレクトリに
		// 置き換えると、update-index は失敗する。失敗した update-index は
		// インデックスを書き換えないので、使えなくなったパスを除いてやり直す。
		// そのようなパスがなければ、権限や I/O の失敗として返す。
		current, checkErr := presentWorktreeEntries(root, listed)
		if checkErr != nil {
			return errors.Join(err, checkErr)
		}
		if len(current) == len(listed) {
			return err
		}
	}
}

// dropGitlinks は、確かめた後に入れ子のチェックアウトに置き換わったため、
// update-index が Gitlink として加えた共有済みのパスを、一時インデックスから外す。
// そのパスに共有したファイルはもうないので、パッチには入れない。
func dropGitlinks(ctx context.Context, workdir string, env, listed []string, log io.Writer) error {
	var entries bytes.Buffer
	if err := runGit(ctx, workdir, env, &entries, log, "ls-files", "--stage", "-z"); err != nil {
		return err
	}
	shared := make(map[string]bool, len(listed))
	for _, name := range listed {
		shared[name] = true
	}
	var drop bytes.Buffer
	for _, entry := range strings.Split(strings.TrimSuffix(entries.String(), "\x00"), "\x00") {
		metadata, name, ok := strings.Cut(entry, "\t")
		if ok && shared[name] && strings.HasPrefix(metadata, "160000 ") {
			drop.WriteString(name)
			drop.WriteByte(0)
		}
	}
	if drop.Len() == 0 {
		return nil
	}
	return runGitInput(ctx, workdir, env, &drop, log, log, "update-index", "--force-remove", "-z", "--stdin")
}

// forceAddAttempts は、共有済みのファイルが消えたときに git add をやり直す回数の上限。
const forceAddAttempts = 3

// presentWorktreeEntries は、names のうち worktreeEntry が今あると判定するものを返す。
func presentWorktreeEntries(root *os.File, names []string) ([]string, error) {
	var present []string
	for _, name := range names {
		if excludedSnapshotPath(name) || checkSnapshotPath(name) != nil {
			continue
		}
		// 有無を判定できないファイルを黙って外すと、VM の編集がパッチから抜ける。
		ok, err := worktreeEntry(root, name)
		if err != nil {
			return nil, fmt.Errorf("check shared file %q: %w", name, err)
		}
		if ok {
			present = append(present, name)
		}
	}
	return present, nil
}

// worktreeEntry は、シンボリックリンクのディレクトリをたどらず、入れ子の
// チェックアウトにも入らずにたどり着いた name が、通常ファイルかシンボリック
// リンクかを返す。項目がないのはエラーではないが、権限のエラーはエラーとする。
func worktreeEntry(root *os.File, name string) (bool, error) {
	parent, err := openSnapshotParent(root, name)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) || errors.Is(err, syscall.ELOOP) || errors.Is(err, errNestedCheckout) {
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
