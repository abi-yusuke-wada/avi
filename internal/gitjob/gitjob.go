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

// Checkout creates a detached checkout at a new, caller-owned workdir. The
// caller removes the job directory after the job, including on setup failure.
func Checkout(ctx context.Context, source, revision, workdir string, log io.Writer) (string, error) {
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
	if err := runGit(ctx, workdir, "", log, log, "init", "--quiet", "--template=", "--object-format="+objectFormat); err != nil {
		return "", fmt.Errorf("initialize checkout: %w", err)
	}
	if err := runGit(ctx, workdir, "", log, log,
		"fetch", "--no-tags", "--no-recurse-submodules", "--no-auto-gc", "--no-write-fetch-head",
		"--", sourceGitDir, commit,
	); err != nil {
		return "", fmt.Errorf("fetch base commit: %w", err)
	}
	if err := runGit(ctx, workdir, "", log, log, "checkout", "--detach", "--no-recurse-submodules", commit); err != nil {
		return "", fmt.Errorf("check out base commit: %w", err)
	}
	return commit, nil
}

// Diff writes the final working tree changes against commit, including new
// nonignored files. A temporary index leaves the checkout's index untouched.
func Diff(ctx context.Context, workdir, commit string, patch, log io.Writer) (err error) {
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
	if err := runGit(ctx, workdir, index, log, log, "read-tree", commit); err != nil {
		return fmt.Errorf("initialize temporary index: %w", err)
	}
	if err := runGit(ctx, workdir, index, log, log, "add", "--all", "--", "."); err != nil {
		return fmt.Errorf("record checkout changes: %w", err)
	}
	if err := runGit(ctx, workdir, index, patch, log,
		"diff", "--cached", "--binary", "--full-index", "--no-ext-diff", "--no-textconv", "--no-color",
		"--src-prefix=a/", "--dst-prefix=b/", commit, "--",
	); err != nil {
		return fmt.Errorf("write checkout diff: %w", err)
	}
	return nil
}

func gitOutput(ctx context.Context, dir string, log io.Writer, args ...string) (string, error) {
	var output bytes.Buffer
	if err := runGit(ctx, dir, "", &output, log, args...); err != nil {
		return "", err
	}
	return strings.TrimSuffix(output.String(), "\n"), nil
}

func runGit(ctx context.Context, dir, index string, stdout, stderr io.Writer, args ...string) error {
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
	cmd.Stdout, cmd.Stderr = stdout, stderr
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
	if index != "" {
		cmd.Env = append(cmd.Env, "GIT_INDEX_FILE="+index)
	}
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	return nil
}
