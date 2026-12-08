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
	"path/filepath"
	"syscall"
)

// DiffKeeping は Diff と同じだが、keep のうち作業ツリーに今もあるファイルを、
// 無視対象になっていても差分に含める。
func DiffKeeping(ctx context.Context, workdir, gitDir, commit string, keep []string, patch, log io.Writer) error {
	return diff(ctx, workdir, gitDir, commit, patch, log, func(indexDir string, env []string) error {
		return forceAdd(ctx, workdir, indexDir, env, keep, log)
	})
}

// forceAdd は、names のうち作業ツリーに通常ファイルかシンボリックリンクとして
// あるものを、無視規則にかかわらず一時インデックスに加える。親ディレクトリの
// シンボリックリンクの先や、入れ子のチェックアウトの中にあるものは加えない。
func forceAdd(ctx context.Context, workdir, tempDir string, env, names []string, log io.Writer) error {
	if len(names) == 0 {
		return nil
	}
	root, err := os.Open(workdir)
	if err != nil {
		return err
	}
	defer root.Close()
	var list bytes.Buffer
	for _, name := range names {
		if excludedSnapshotPath(name) || checkSnapshotPath(name) != nil {
			continue
		}
		// 有無を判定できないファイルを黙って外すと、VM の編集がパッチから抜ける。
		present, err := worktreeEntry(root, name)
		if err != nil {
			return fmt.Errorf("check shared file %q: %w", name, err)
		}
		if !present {
			continue
		}
		list.WriteString(name)
		list.WriteByte(0)
	}
	if list.Len() == 0 {
		return nil
	}
	// パスが多くてもコマンドラインの上限にかからないよう、ファイルで渡す。
	pathspecs := filepath.Join(tempDir, "keep")
	if err := os.WriteFile(pathspecs, list.Bytes(), 0o600); err != nil {
		return err
	}
	env = append(env, "GIT_LITERAL_PATHSPECS=1")
	return runGit(ctx, workdir, env, log, log, "add", "--force", "--pathspec-from-file="+pathspecs, "--pathspec-file-nul")
}

// worktreeEntry reports whether name is a regular file or symlink reached
// without following symlinked directories or entering a nested checkout. A
// missing entry is not an error; a permission error is.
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
