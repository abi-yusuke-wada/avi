package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestJobTestSandboxConfiguration(t *testing.T) {
	// Constructing the command must be testable even on hosts without Bubblewrap.
	tools := t.TempDir()
	if err := os.WriteFile(filepath.Join(tools, "bwrap"), nil, 0700); err != nil {
		t.Fatal(err)
	}
	path := tools + string(os.PathListSeparator) + os.Getenv("PATH")
	t.Setenv("PATH", path)
	t.Setenv("LC_ALL", "C")
	t.Setenv("CODEX_API_KEY", "dummy")
	t.Setenv("AVI_UNLISTED", "dummy")
	t.Setenv("GIT_DIR", "/dummy-parent-git")

	root := t.TempDir()
	// TMPDIR がシンボリックリンクを含む場合。Git は .git にリンク先のパスを書く。
	if err := os.Mkdir(filepath.Join(root, "real"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "real", "git"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real", filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	checkout := filepath.Join(root, "checkout")
	gitDir, err := filepath.EvalSymlinks(filepath.Join(root, "real", "git"))
	if err != nil {
		t.Fatal(err)
	}
	cmd, err := sandboxedTest(checkout, filepath.Join(root, "link", "git"), []string{"git", "rev-parse", "HEAD"})
	if err != nil {
		t.Fatal(err)
	}
	for _, variable := range cmd.Env {
		name, _, _ := strings.Cut(variable, "=")
		switch name {
		case "CODEX_API_KEY", "AVI_UNLISTED", "GIT_DIR":
			t.Errorf("test inherited %s", name)
		}
	}
	for _, want := range []string{"PATH=" + path, "LC_ALL=C", "HOME=/tmp", "TMPDIR=/tmp"} {
		if !slices.Contains(cmd.Env, want) {
			t.Errorf("missing test environment entry %q", strings.SplitN(want, "=", 2)[0])
		}
	}
	mount := slices.Index(cmd.Args, "--ro-bind")
	if mount < 0 || len(cmd.Args) < mount+3 || !slices.Equal(cmd.Args[mount+1:mount+3], []string{gitDir, gitDir}) {
		t.Error("missing read-only mount of the trusted job Git directory")
	}
	const socket = "/nix/var/nix/daemon-socket/socket"
	for i, arg := range cmd.Args {
		if arg == "--ro-bind-try" || arg == "--ro-bind" || arg == "--bind" {
			src := cmd.Args[i+1]
			if rel, err := filepath.Rel(src, socket); err == nil && filepath.IsLocal(rel) {
				t.Fatalf("mount %q includes the host Nix daemon socket", src)
			}
		}
	}
	if !slices.Contains(cmd.Args, "/nix/store") {
		t.Error("missing Nix store for the job toolchain")
	}
}

func TestJobTestRunsInSandbox(t *testing.T) {
	probe := exec.Command("bwrap", "--unshare-all", "--ro-bind", "/", "/", "--", "true")
	probe.Env = append(os.Environ(), "LC_ALL=C")
	if output, err := probe.CombinedOutput(); err != nil {
		message := string(output)
		if strings.Contains(message, "No permissions to create a new namespace") ||
			strings.Contains(message, "Creating new namespace failed: Operation not permitted") ||
			strings.Contains(message, "Failed to make / slave: Permission denied") ||
			strings.Contains(message, "Failed to create NETLINK_ROUTE socket: Operation not permitted") ||
			strings.Contains(message, "bwrap: loopback: Failed RTM_NEWADDR: Operation not permitted") {
			t.Skipf("test namespace unavailable: %s", message)
		}
		t.Fatalf("Bubblewrap probe: %v\n%s", err, output)
	}

	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.WriteFile(filepath.Join(home, "secret"), []byte("dummy"), 0600); err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(t.TempDir(), "shipping")
	base, err := exec.Command("sh", "../../examples/create-sample.sh", repo).Output()
	if err != nil {
		t.Fatal(err)
	}
	fakeAgent := t.TempDir()
	if err := os.WriteFile(filepath.Join(fakeAgent, "codex"), []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", fakeAgent+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("AVI_UNLISTED", "dummy")
	outside := t.TempDir()
	script := `set -eu
test "$(git rev-parse HEAD)" = "$1"
git ls-files --error-unmatch shipping.sh
gitdir=$(git rev-parse --absolute-git-dir)
test ! -w "$gitdir"
echo inside > inside.txt
test -s inside.txt
test ! -e "$2"
test ! -e "$3/secret"
test -z "${AVI_UNLISTED+x}"
test ! -e /nix/var/nix/daemon-socket
awk -F: 'NR > 2 && $1 !~ /^ *lo$/ {exit 1}' /proc/net/dev
go version
make --version
`
	commit := strings.TrimSpace(string(base))
	out := t.TempDir()
	result, err := runJob(context.Background(), options{
		repo: repo, commit: commit, prompt: "no edits",
		test: []string{"sh", "-c", script, "test", commit, outside, home},
	}, out)
	log, readErr := os.ReadFile(filepath.Join(out, "test.log"))
	if readErr != nil {
		t.Fatal(readErr)
	}
	if err != nil || result.Test.Status != "succeeded" {
		t.Fatalf("job: %v, test: %+v\n%s", err, result.Test, log)
	}
}
