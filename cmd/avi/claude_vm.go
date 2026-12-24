package main

import (
	"context"
	"debug/elf"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

type claudeSession struct {
	auth, self, binary, bwrap, stateRoot, profile, bridgeDir string
	bwrapRuntime                                             []string
}

func newClaudeSession(ctx context.Context, auth string) (*claudeSession, error) {
	self, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("locate Avi executable: %w", err)
	}
	binary, err := exec.LookPath("claude")
	if err != nil {
		return nil, fmt.Errorf("locate native Claude Code on PATH: %w", err)
	}
	binary, err = filepath.Abs(binary)
	if err != nil {
		return nil, err
	}
	native, err := elf.Open(binary)
	if err != nil {
		return nil, fmt.Errorf("Claude Code must be the native Linux binary for the host sandbox: %w", err)
	}
	native.Close()
	bwrap, err := exec.LookPath("bwrap")
	if err != nil {
		return nil, fmt.Errorf("locate Bubblewrap on PATH: %w", err)
	}
	bwrap, err = filepath.Abs(bwrap)
	if err != nil {
		return nil, err
	}
	bwrapRuntime, err := elfRuntime(ctx, bwrap)
	if err != nil {
		return nil, fmt.Errorf("resolve Bubblewrap runtime for Claude Code: %w", err)
	}
	configDir, err := os.UserConfigDir()
	if err != nil {
		return nil, fmt.Errorf("locate Avi configuration directory: %w", err)
	}
	root := filepath.Join(configDir, "avi")
	profile := filepath.Join(root, "claude-"+auth)
	if err := os.MkdirAll(profile, 0o700); err != nil {
		return nil, fmt.Errorf("create host Claude profile: %w", err)
	}
	return &claudeSession{
		auth: auth, self: self, binary: binary, bwrap: bwrap, bwrapRuntime: bwrapRuntime,
		stateRoot: root, profile: profile,
	}, nil
}

// elfRuntime は、実行ファイルのローダーと共有オブジェクトを列挙する。ホストの
// サンドボックスが、Nix でビルドした Bubblewrap の場合も含め、これらのファイル
// だけを見せられるようにする。
func elfRuntime(ctx context.Context, path string) ([]string, error) {
	binary, err := elf.Open(path)
	if err != nil {
		return nil, err
	}
	defer binary.Close()
	for _, program := range binary.Progs {
		if program.Type != elf.PT_INTERP {
			continue
		}
		data, err := io.ReadAll(io.LimitReader(program.Open(), 4096))
		if err != nil {
			return nil, err
		}
		loader := strings.TrimRight(string(data), "\x00")
		if !filepath.IsAbs(loader) || len(data) == 0 || data[len(data)-1] != 0 {
			return nil, errors.New("invalid ELF interpreter")
		}
		cmd := exec.CommandContext(ctx, loader, "--list", path)
		cmd.Env = []string{"LC_ALL=C"}
		output, err := cmd.Output()
		if err != nil {
			return nil, fmt.Errorf("list shared libraries: %w", err)
		}
		return sharedLibraryPaths(loader, string(output)), nil
	}
	return nil, nil // 静的リンクの実行ファイルは実行時のファイルを必要としない
}

func sharedLibraryPaths(loader, output string) []string {
	paths := []string{loader}
	seen := map[string]bool{loader: true}
	for _, line := range strings.Split(output, "\n") {
		if _, target, ok := strings.Cut(line, "=>"); ok {
			line = target
		}
		// ローダーの出力は、括弧で囲んだアドレスで終わる。
		path := strings.TrimSpace(line)
		if address := strings.LastIndex(path, " ("); address >= 0 {
			path = path[:address]
		}
		if filepath.IsAbs(path) && !seen[path] {
			seen[path] = true
			paths = append(paths, path)
		}
	}
	return paths
}

func (c *claudeSession) command(ctx context.Context, args ...string) *exec.Cmd {
	// Claude は、自身のネイティブの認証をホストで保持する。そのマウント名前空間に
	// 見せるのは、CLI、専用のプロファイル、VM のツールだけ。
	sandbox := []string{
		"--unshare-all", "--share-net", "--die-with-parent",
		"--proc", "/proc", "--dev", "/dev", "--tmpfs", "/tmp",
		"--dir", "/work", "--chdir", "/work",
		"--bind", c.profile, "/avi-home",
		"--ro-bind", c.binary, "/avi-bin/claude",
		"--ro-bind", c.self, "/avi-bin/avi",
		"--ro-bind", c.bwrap, "/avi-bin/bwrap",
	}
	for _, path := range []string{
		"/lib", "/lib64", "/usr/lib", "/usr/lib64",
		"/etc/passwd", "/etc/group", "/etc/hosts", "/etc/resolv.conf", "/etc/nsswitch.conf",
		"/etc/ssl/certs", "/etc/claude-code",
	} {
		sandbox = append(sandbox, "--ro-bind-try", path, path)
	}
	for _, path := range c.bwrapRuntime {
		sandbox = append(sandbox, "--ro-bind", path, path)
	}
	if c.bridgeDir != "" {
		sandbox = append(sandbox, "--ro-bind", c.bridgeDir, "/avi-bridge")
	}
	sandbox = append(sandbox, "--remount-ro", "/", "--", "/avi-bin/claude")
	cmd := exec.CommandContext(ctx, c.bwrap, append(sandbox, args...)...)
	cmd.Env = []string{
		"HOME=/avi-home", "CLAUDE_CONFIG_DIR=/avi-home/config", "PATH=/avi-bin", "SHELL=/bin/false",
		"LANG=C.UTF-8", "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1", "CLAUDE_CODE_SUBPROCESS_ENV_SCRUB=1",
	}
	for _, name := range []string{"TERM", "COLORTERM"} {
		if value, ok := os.LookupEnv(name); ok {
			cmd.Env = append(cmd.Env, name+"="+value)
		}
	}
	if c.auth == "api-key" {
		cmd.Env = append(cmd.Env, "ANTHROPIC_API_KEY="+os.Getenv("ANTHROPIC_API_KEY"))
	}
	return cmd
}

func (c *claudeSession) authenticate(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer) error {
	if c.auth == "api-key" {
		if strings.TrimSpace(os.Getenv("ANTHROPIC_API_KEY")) == "" {
			return errors.New("ANTHROPIC_API_KEY is required with --auth api-key")
		}
		// 公式の対話型 CLI は、新しい API キーを使う前に承認する。このモードは
		// 別のプロファイルを使うので、サブスクリプションのログインは使えない。
		return nil
	}
	loggedIn, err := c.subscriptionStatus(ctx, stderr)
	if err != nil || loggedIn {
		return err
	}
	fmt.Fprintln(stdout, "Sign in to Claude Code in the Avi host profile. Open the printed login URL in your browser.")
	login := c.command(ctx, "auth", "login")
	login.Stdin, login.Stdout, login.Stderr = stdin, stdout, stderr
	if err := login.Run(); err != nil {
		return fmt.Errorf("sign in to Claude Code: %w", err)
	}
	loggedIn, err = c.subscriptionStatus(ctx, stderr)
	if err != nil {
		return err
	}
	if !loggedIn {
		return errors.New("Claude Code did not confirm a Claude subscription login")
	}
	return nil
}

func (c *claudeSession) subscriptionStatus(ctx context.Context, stderr io.Writer) (bool, error) {
	cmd := c.command(ctx, "auth", "status")
	cmd.Stderr = stderr
	output, err := cmd.Output()
	if err != nil && len(output) == 0 {
		return false, fmt.Errorf("start Claude authentication check inside the host sandbox: %w", err)
	}
	var status struct {
		LoggedIn   bool   `json:"loggedIn"`
		AuthMethod string `json:"authMethod"`
	}
	if decodeErr := json.Unmarshal(output, &status); decodeErr != nil {
		return false, fmt.Errorf("read Claude authentication status inside the host sandbox: %w", errors.Join(err, decodeErr))
	}
	return err == nil && status.LoggedIn && status.AuthMethod == "claude.ai", nil
}

func (c *claudeSession) chat(ctx context.Context, prompt string, stdin io.Reader, stdout, stderr io.Writer) error {
	const config = `{"mcpServers":{"avi":{"type":"stdio","command":"/avi-bin/avi","args":["vm-mcp","/avi-bridge/tools.sock"],"alwaysLoad":true}}}`
	const settings = `{"disableClaudeAiConnectors":true,"disableAllHooks":true,"permissions":{"deny":["Bash"]}}`
	const instructions = "The repository and its tools are in the Avi VM. Use mcp__avi__run for repository reads, edits, and Nix package additions. Start by checking for repository instructions such as CLAUDE.md and AGENTS.md. " +
		"Avi reflects changes in the user's working tree after each command and saves a patch when the session ends. The user may edit the host files while you work. " +
		"Before each mcp__avi__run command, Avi imports the user's host edits into the VM and commits them in the VM repository. The command result lists the imported paths. Read them again in the VM before you edit them. Do not undo these commits. If the result says Avi did not import a path because you staged a change to it, commit or unstage that change. " +
		"Before reporting a task with edits complete, call mcp__avi__verify with the relevant test command to check the combined working tree. If there is no applicable test, pass an empty command to check for conflicts. " +
		"If Avi reports a file conflict, give the user the host review artifact path returned by Avi so they can open the diff. If the comparison changes, show the new artifact and ask again. For conflicts and verification failures, wait for the user's instructions before making more edits. " +
		"Use mcp__avi__resolve for each reported conflicting path only when the user expressly chooses the host or VM version. Pass the review filename from the comparison the user approved. If their choice is unclear, ask. If the user keeps the host version, Avi imports it into the VM before the next command."
	cmd := c.command(ctx,
		"--restricted", "--tools", "", "--strict-mcp-config", "--mcp-config", config,
		"--settings", settings, "--allowedTools", "mcp__avi__run", "mcp__avi__verify",
		"--append-system-prompt", instructions, "--", prompt,
	)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("run interactive Claude Code: %w", err)
	}
	return nil
}
