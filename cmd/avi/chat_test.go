package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"avi/internal/vmproto"
)

func TestChatChecksAuthenticationBeforeReadingFirstMessage(t *testing.T) {
	// The test executable is a native binary that rejects Bubblewrap flags.
	// This gives us a failed authentication check without a running VM.
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	for _, name := range []string{"claude", "bwrap"} {
		if err := os.Symlink(self, filepath.Join(bin, name)); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	stdin := strings.NewReader("first message\n")
	var stdout, stderr bytes.Buffer
	code := chatCommand([]string{"--vm-launcher", filepath.Join(bin, "missing-vm")}, stdin, &stdout, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), "Claude authentication check") {
		t.Fatalf("expected an authentication error, got exit %d, stderr %q", code, &stderr)
	}
	if stdout.Len() != 0 || stdin.Len() != len("first message\n") {
		t.Fatalf("prompt or input consumed before authentication, stdout %q, %d bytes left", &stdout, stdin.Len())
	}
}

func TestClaudeSandboxHasBubblewrapRuntime(t *testing.T) {
	bwrap, err := exec.LookPath("bwrap")
	if err != nil {
		t.Skip("Bubblewrap is required by the Avi host integration")
	}
	ctx := context.Background()
	runtime, err := elfRuntime(ctx, bwrap)
	if err != nil {
		t.Fatal(err)
	}
	c := claudeSession{auth: "subscription", bwrap: bwrap, bwrapRuntime: runtime}
	args := c.command(ctx, "auth", "status").Args
	if !slices.Contains(args, "/avi-bin/bwrap") {
		t.Fatal("Claude Code's PATH does not contain Bubblewrap")
	}
	for _, path := range runtime {
		if _, err := os.Stat(path); err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(args, path) {
			t.Errorf("shared library is missing from the sandbox: %s", path)
		}
	}
}

func TestClaudeAuthenticationIsExplicit(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "dummy-api-key")
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "dummy-oauth-token")
	c := claudeSession{auth: "subscription", bwrap: "/usr/bin/bwrap"}
	cmd := c.command(context.Background(), "auth", "status")
	for _, value := range cmd.Env {
		if strings.HasPrefix(value, "ANTHROPIC_API_KEY=") || strings.HasPrefix(value, "CLAUDE_CODE_OAUTH_TOKEN=") {
			t.Fatal("subscription session inherited an ambient credential")
		}
	}
	c.auth = "api-key"
	cmd = c.command(context.Background(), "auth", "status")
	if !strings.Contains(strings.Join(cmd.Env, "\n"), "ANTHROPIC_API_KEY=dummy-api-key") {
		t.Fatal("explicit API key mode did not pass its credential to host Claude")
	}
	if strings.Contains(strings.Join(cmd.Args, " "), "dummy-api-key") {
		t.Fatal("API key appeared in the command line")
	}
}

func TestMCPRoutesCommandsToTheVM(t *testing.T) {
	input := strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}
{"jsonrpc":"2.0","method":"notifications/initialized"}
{"jsonrpc":"2.0","id":2,"method":"tools/list"}
{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"run","arguments":{"command":"sh ./test.sh"}}}
`)
	var replies, log bytes.Buffer
	conn := struct {
		io.Reader
		io.Writer
	}{input, &replies}
	runner := new(recordingVM)
	if err := serveMCP(context.Background(), conn, runner, &log); err != nil {
		t.Fatal(err)
	}
	decoder := json.NewDecoder(&replies)
	var result struct {
		ID     int             `json:"id"`
		Result json.RawMessage `json:"result"`
	}
	for id, want := range []string{"2025-06-18", `"name":"run"`, "vm test output"} {
		if err := decoder.Decode(&result); err != nil {
			t.Fatal(err)
		}
		if result.ID != id+1 || !bytes.Contains(result.Result, []byte(want)) {
			t.Fatalf("unexpected reply: %+v", result)
		}
	}
	if runner.command != "sh ./test.sh" || !strings.Contains(log.String(), "vm test output") {
		t.Fatalf("command %q, log %q", runner.command, log.String())
	}
}

type recordingVM struct{ command string }

func (v *recordingVM) Run(_ context.Context, command string) (vmproto.Result, error) {
	v.command = command
	return vmproto.Result{Output: "vm test output"}, nil
}

func TestReadLineLeavesLaterInputForClaude(t *testing.T) {
	stdin := strings.NewReader("first message\nsecond pasted line\n")
	line, err := readLine(stdin)
	if err != nil || line != "first message\n" {
		t.Fatalf("readLine = %q, %v", line, err)
	}
	if rest, _ := io.ReadAll(stdin); string(rest) != "second pasted line\n" {
		t.Fatalf("readLine consumed later input; %q remains", rest)
	}
}
