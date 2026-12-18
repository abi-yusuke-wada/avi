package gitjob

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Checkout は、呼び出し側が持つ新しい workdir に、HEAD を切り離したチェック
// アウトを作る。Git の管理ディレクトリは workdir の外の新しい gitDir なので、
// workdir を編集するエージェントは、後で Diff が使う設定を変えられない。
// 呼び出し側は、準備に失敗した場合も含め、ジョブの後に両方のディレクトリを消す。
func Checkout(ctx context.Context, source, revision, workdir, gitDir string, log io.Writer) (string, error) {
	// git init はチェックアウトの中で動くので、相対パスの gitDir をそこから解決
	// し直してしまう。呼び出し元から見たパスのまま渡せるよう、絶対パスにする。
	workdir, err := filepath.Abs(workdir)
	if err != nil {
		return "", fmt.Errorf("resolve checkout directory: %w", err)
	}
	if gitDir, err = filepath.Abs(gitDir); err != nil {
		return "", fmt.Errorf("resolve Git directory: %w", err)
	}
	commit, err := gitOutput(ctx, source, log, "rev-parse", "--verify", "--end-of-options", revision+"^{commit}")
	if err != nil {
		return "", fmt.Errorf("resolve revision %q: %w", revision, err)
	}
	sourceGitDir, err := gitOutput(ctx, source, log, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return "", fmt.Errorf("resolve source object directory: %w", err)
	}
	objectFormat, err := gitOutput(ctx, source, log, "rev-parse", "--show-object-format")
	if err != nil {
		return "", fmt.Errorf("resolve source object format: %w", err)
	}
	if err := os.Mkdir(workdir, 0o700); err != nil {
		return "", fmt.Errorf("create checkout directory: %w", err)
	}
	if err := runGit(ctx, workdir, nil, log, log,
		"init", "--quiet", "--template=", "--object-format="+objectFormat, "--separate-git-dir="+gitDir,
	); err != nil {
		return "", fmt.Errorf("initialize checkout: %w", err)
	}
	env := repositoryEnv(workdir, gitDir)
	if err := runGit(ctx, workdir, env, log, log,
		"fetch", "--no-tags", "--no-recurse-submodules", "--no-auto-gc", "--no-write-fetch-head",
		"--", sourceGitDir, commit,
	); err != nil {
		return "", fmt.Errorf("fetch base commit: %w", err)
	}
	if err := runGit(ctx, workdir, env, log, log, "checkout", "--detach", "--no-recurse-submodules", commit); err != nil {
		return "", fmt.Errorf("check out base commit: %w", err)
	}
	return commit, nil
}

// Diff は、commit に対する作業ツリーの最終的な変更を、無視対象でない新しい
// ファイルも含めて書き出す。一時インデックスを使うので、チェックアウトの
// インデックスには触れない。gitDir が空でなければ、workdir にある .git が
// 何であれ、代わりに gitDir を使う。
func Diff(ctx context.Context, workdir, gitDir, commit string, patch, log io.Writer) error {
	return diff(ctx, workdir, gitDir, commit, patch, log, nil)
}

// diff は、record があれば、作業ツリーの変更を一時インデックスに加えた後に呼ぶ。
func diff(ctx context.Context, workdir, gitDir, commit string, patch, log io.Writer, record func(indexDir string, env []string) error) (err error) {
	indexDir, err := os.MkdirTemp(filepath.Dir(workdir), "avi-index-")
	if err != nil {
		return fmt.Errorf("create temporary index directory: %w", err)
	}
	defer func() {
		if cleanupErr := os.RemoveAll(indexDir); err == nil && cleanupErr != nil {
			err = fmt.Errorf("remove temporary index directory: %w", cleanupErr)
		}
	}()
	index, err := filepath.Abs(filepath.Join(indexDir, "index"))
	if err != nil {
		return fmt.Errorf("resolve temporary index path: %w", err)
	}
	env := append(repositoryEnv(workdir, gitDir), "GIT_INDEX_FILE="+index)
	if err := runGit(ctx, workdir, env, log, log, "read-tree", commit); err != nil {
		return fmt.Errorf("initialize temporary index: %w", err)
	}
	if err := runGit(ctx, workdir, env, log, log, "add", "--all", "--", "."); err != nil {
		return fmt.Errorf("record checkout changes: %w", err)
	}
	if record != nil {
		if err := record(indexDir, env); err != nil {
			return fmt.Errorf("record shared files: %w", err)
		}
	}
	if err := runGit(ctx, workdir, env, patch, log,
		"diff", "--cached", "--binary", "--full-index", "--no-ext-diff", "--no-textconv", "--no-color",
		"--src-prefix=a/", "--dst-prefix=b/", commit, "--",
	); err != nil {
		return fmt.Errorf("write checkout diff: %w", err)
	}
	return nil
}

func gitOutput(ctx context.Context, dir string, log io.Writer, args ...string) (string, error) {
	var output bytes.Buffer
	if err := runGit(ctx, dir, nil, &output, log, args...); err != nil {
		return "", err
	}
	return strings.TrimSuffix(output.String(), "\n"), nil
}

func repositoryEnv(workdir, gitDir string) []string {
	if gitDir == "" {
		return nil
	}
	// Git はチェックアウトの中で動くので、相対パスは絶対パスにして渡す。
	if abs, err := filepath.Abs(gitDir); err == nil {
		gitDir = abs
	}
	if abs, err := filepath.Abs(workdir); err == nil {
		workdir = abs
	}
	return []string{"GIT_DIR=" + gitDir, "GIT_WORK_TREE=" + workdir}
}

type gitConfigKey struct{}

// withGitConfig は、ctx で動かす Git のコマンドすべてに、設定 config（キーと値の
// 組）を足す。環境変数でキーと値を分けて渡すので、-c と違い、キーに = を含んで
// いても別のキーにならない。
func withGitConfig(ctx context.Context, config [][2]string) context.Context {
	if len(config) == 0 {
		return ctx
	}
	return context.WithValue(ctx, gitConfigKey{}, config)
}

// runGit は、呼び出し元の GIT_ 変数を無視する。使う変数は env で渡す。
func runGit(ctx context.Context, dir string, env []string, stdout, stderr io.Writer, args ...string) error {
	return runGitInput(ctx, dir, env, nil, stdout, stderr, args...)
}

// runGitInput は runGit と同じだが、stdin を Git の標準入力に渡す。
func runGitInput(ctx context.Context, dir string, env []string, stdin io.Reader, stdout, stderr io.Writer, args ...string) error {
	options := []string{
		"-c", "core.hooksPath=/dev/null",
		"-c", "core.fsmonitor=false",
		"-c", "core.attributesFile=/dev/null",
		"-c", "core.excludesFile=/dev/null",
		"-c", "protocol.allow=never",
		"-c", "protocol.file.allow=always",
	}
	cmd := exec.CommandContext(ctx, "git", append(options, args...)...)
	cmd.Dir = dir
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
	cmd.WaitDelay = time.Second
	for _, variable := range os.Environ() {
		if !strings.HasPrefix(variable, "GIT_") {
			cmd.Env = append(cmd.Env, variable)
		}
	}
	cmd.Env = append(cmd.Env,
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_ATTR_NOSYSTEM=1",
		"GIT_NO_REPLACE_OBJECTS=1",
	)
	if config, ok := ctx.Value(gitConfigKey{}).([][2]string); ok {
		cmd.Env = append(cmd.Env, fmt.Sprintf("GIT_CONFIG_COUNT=%d", len(config)))
		for i, setting := range config {
			cmd.Env = append(cmd.Env, fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", i, setting[0]), fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", i, setting[1]))
		}
	}
	cmd.Env = append(cmd.Env, env...)
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	return nil
}
