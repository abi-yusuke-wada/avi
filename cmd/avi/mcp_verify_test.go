package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"avi/internal/vmproto"
)

func (v *recordingVM) Verify(_ context.Context, command string) (vmproto.Result, error) {
	v.command = command
	if command == "" {
		return vmproto.Result{Output: "no conflicts"}, nil
	}
	return vmproto.Result{ExitCode: 1, Output: "test failed in combined tree"}, nil
}

func (v *recordingVM) Resolve(_ context.Context, path string, keepHost bool, reviewID string) (vmproto.Result, error) {
	v.command = path + " " + reviewID
	if keepHost {
		return vmproto.Result{Output: "kept host version"}, nil
	}
	return vmproto.Result{Output: "applied VM version"}, nil
}

func TestMCPVerification(t *testing.T) {
	runner := &recordingVM{}
	var log bytes.Buffer
	list, rpcErr := vmToolRequest(context.Background(), mcpRequest{Method: "tools/list"}, runner, &log)
	if rpcErr != nil {
		t.Fatal(rpcErr)
	}
	tools, err := json.Marshal(list)
	if err != nil || !bytes.Contains(tools, []byte(`"name":"verify"`)) || !bytes.Contains(tools, []byte(`"name":"resolve"`)) {
		t.Fatalf("missing tool in list: %s (%v)", tools, err)
	}

	for _, tc := range []struct {
		name, command, message string
		failed                 bool
	}{
		{"combined tests", "sh ./test.sh", "test failed in combined tree", true},
		{"conflicts only", "", "no conflicts", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			params, err := json.Marshal(map[string]any{
				"name": "verify", "arguments": map[string]string{"command": tc.command},
			})
			if err != nil {
				t.Fatal(err)
			}
			raw, rpcErr := vmToolRequest(context.Background(), mcpRequest{Method: "tools/call", Params: params}, runner, &log)
			if rpcErr != nil {
				t.Fatal(rpcErr)
			}
			result := raw.(map[string]any)
			message := result["content"].([]map[string]string)[0]["text"]
			if runner.command != tc.command || result["isError"] != tc.failed || !strings.Contains(message, tc.message) {
				t.Fatalf("command %q, result %v", runner.command, result)
			}
			if !strings.Contains(log.String(), tc.message) {
				t.Errorf("verification missing from commands.log: %q", log.String())
			}
		})
	}
}

func TestMCPResolvesOneConflict(t *testing.T) {
	for _, tc := range []struct{ choice, want string }{
		{"host", "kept host version"},
		{"vm", "applied VM version"},
	} {
		t.Run(tc.choice, func(t *testing.T) {
			runner := &recordingVM{}
			params, err := json.Marshal(map[string]any{
				"name": "resolve", "arguments": map[string]string{"path": "docs/file", "choice": tc.choice, "review": "review-example.diff"},
			})
			if err != nil {
				t.Fatal(err)
			}
			raw, rpcErr := vmToolRequest(context.Background(), mcpRequest{Method: "tools/call", Params: params}, runner, io.Discard)
			if rpcErr != nil {
				t.Fatal(rpcErr)
			}
			result := raw.(map[string]any)
			message := result["content"].([]map[string]string)[0]["text"]
			if runner.command != "docs/file review-example.diff" || result["isError"] != false || !strings.Contains(message, tc.want) {
				t.Fatalf("path %q, result %v", runner.command, result)
			}
		})
	}
}

func TestMCPRejectsInvalidToolArguments(t *testing.T) {
	for _, params := range []string{
		`{"name":"verify","arguments":{}}`,
		`{"name":"verify","arguments":{"command":null}}`,
		`{"name":"run","arguments":{"command":""}}`,
		`{"name":"resolve","arguments":{"path":"../other","choice":"host","review":"r"}}`,
		`{"name":"resolve","arguments":{"path":"/path","choice":"vm","review":"r"}}`,
		`{"name":"resolve","arguments":{"path":"file","review":"r"}}`,
		`{"name":"resolve","arguments":{"path":"file","choice":"either","review":"r"}}`,
		`{"name":"resolve","arguments":{"path":"file","choice":"host"}}`,
	} {
		_, err := vmToolRequest(context.Background(), mcpRequest{Method: "tools/call", Params: json.RawMessage(params)}, &recordingVM{}, io.Discard)
		if err == nil || err.Code != -32602 {
			t.Errorf("invalid tool request %s returned error %+v", params, err)
		}
	}
}

func TestClaudeChatLetsUserApproveConflictResolution(t *testing.T) {
	// Capture the exact Claude CLI argument vector passed through Bubblewrap.
	capture := filepath.Join(t.TempDir(), "capture")
	if err := os.WriteFile(capture, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	claude := claudeSession{bwrap: capture}
	if err := claude.chat(context.Background(), "hello", nil, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	args := strings.Split(out.String(), "\n")
	i := slices.Index(args, "--allowedTools")
	if i < 0 {
		t.Fatal("missing tool approval list")
	}
	var allowed []string
	for _, arg := range args[i+1:] {
		if strings.HasPrefix(arg, "--") {
			break
		}
		allowed = append(allowed, arg)
	}
	if !slices.Contains(allowed, "mcp__avi__run") || !slices.Contains(allowed, "mcp__avi__verify") || slices.Contains(allowed, "mcp__avi__resolve") {
		t.Errorf("unexpected auto-approved tools: %q", allowed)
	}
}
