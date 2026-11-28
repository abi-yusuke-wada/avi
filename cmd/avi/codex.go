package main

import (
	"os/exec"
	"strings"
)

func codexCommand(checkout, prompt string) *exec.Cmd {
	cmd := exec.Command("codex",
		"--no-daemon", "--ask-for-approval", "never",
		"exec", "--ignore-user-config", "--ignore-rules", "--ephemeral",
		"--sandbox", "workspace-write", "--color", "never",
		"-c", "sandbox_workspace_write.network_access=false",
		"-c", "sandbox_workspace_write.exclude_slash_tmp=true",
		"-c", "sandbox_workspace_write.exclude_tmpdir_env_var=true",
		"-c", `shell_environment_policy.inherit="core"`,
		"-c", `web_search="disabled"`,
		"-",
	)
	cmd.Dir = checkout
	cmd.Stdin = strings.NewReader(
		"Work in this checkout and leave the edits on disk for review. " +
			"Do not commit or apply these edits elsewhere. Avi will run the configured test.\n\n" + prompt,
	)

	for _, variable := range cmd.Environ() {
		name, _, _ := strings.Cut(variable, "=")
		// Keep authentication and the CLI home, but avoid inheriting a parent
		// Codex session, permission profile, or Git worktree override.
		switch {
		case name == "CODEX_HOME" || name == "CODEX_API_KEY":
		case strings.HasPrefix(name, "CODEX_") || strings.HasPrefix(name, "GIT_"):
			continue
		}
		cmd.Env = append(cmd.Env, variable)
	}
	return cmd
}
