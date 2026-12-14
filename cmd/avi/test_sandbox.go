package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
)

// sandboxedTest runs the job's test with Bubblewrap. The agent can edit the
// checkout, including the test itself, so the test gets the same boundary as
// the agent: no network, no writes outside the checkout, and no view of the
// user's home, sockets under /run or /var, or Windows drives under /mnt.
func sandboxedTest(checkout, gitDir string, test []string) (*exec.Cmd, error) {
	if len(test) == 0 {
		return nil, errors.New("missing test command")
	}
	bwrap, err := exec.LookPath("bwrap")
	if err != nil {
		return nil, fmt.Errorf("locate Bubblewrap for the test sandbox: %w", err)
	}
	checkout, err = filepath.Abs(checkout)
	if err != nil {
		return nil, err
	}
	gitDir, err = filepath.Abs(gitDir)
	if err != nil {
		return nil, err
	}
	// git init --separate-git-dir は、チェックアウトの .git にシンボリックリンクを
	// たどった先のパスを書く。TMPDIR がリンクを含んでも、そのパスにマウントする。
	gitDir, err = filepath.EvalSymlinks(gitDir)
	if err != nil {
		return nil, fmt.Errorf("resolve job Git directory: %w", err)
	}
	args := []string{
		"--unshare-all", "--die-with-parent", "--cap-drop", "ALL",
		"--proc", "/proc", "--dev", "/dev", "--tmpfs", "/tmp", "--tmpfs", "/var/tmp",
	}
	// Expose Nix packages and system profiles individually. Runtime state
	// under /nix/var includes the host daemon socket even on a read-only mount.
	for _, dir := range []string{"/usr", "/bin", "/sbin", "/lib", "/lib32", "/lib64", "/etc", "/opt", "/nix/store", "/nix/var/nix/profiles/default", "/run/current-system"} {
		args = append(args, "--ro-bind-try", dir, dir)
	}
	// The checkout's .git points here. Use only the path created by runJob.
	args = append(args, "--ro-bind", gitDir, gitDir, "--bind", checkout, checkout, "--chdir", checkout, "--")
	cmd := exec.Command(bwrap, append(args, test...)...)
	cmd.Dir = checkout
	cmd.Env = []string{"HOME=/tmp", "TMPDIR=/tmp"}
	for _, name := range []string{"PATH", "LANG", "LANGUAGE", "LC_ALL", "LC_CTYPE", "LC_COLLATE", "LC_MESSAGES", "LC_MONETARY", "LC_NUMERIC", "LC_TIME"} {
		if value, ok := os.LookupEnv(name); ok {
			cmd.Env = append(cmd.Env, name+"="+value)
		}
	}
	return cmd, nil
}
