package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
)

// sandboxedTest は、ジョブのテストを Bubblewrap で動かす。エージェントは
// テスト自体を含めてチェックアウトを編集できるので、テストにもエージェントと
// 同じ境界を設ける。ネットワークはなく、チェックアウトの外には書き込めず、
// 利用者のホーム、/run や /var の下のソケット、/mnt の下の Windows のドライブも
// 見えない。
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
	// Nix のパッケージとシステムのプロファイルは、個別に見せる。/nix/var の下の
	// 実行時の状態には、読み取り専用でマウントしても、ホストのデーモンの
	// ソケットが含まれる。
	for _, dir := range []string{"/usr", "/bin", "/sbin", "/lib", "/lib32", "/lib64", "/etc", "/opt", "/nix/store", "/nix/var/nix/profiles/default", "/run/current-system"} {
		args = append(args, "--ro-bind-try", dir, dir)
	}
	// チェックアウトの .git はここを指す。runJob が作ったパスだけを使う。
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
