package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"syscall"
	"time"

	"avi/internal/vmproto"
)

type vmToolRunner interface {
	Run(context.Context, string) (vmproto.Result, error)
}

func serveVMTools(ctx context.Context, socket string, runner vmToolRunner, log io.Writer) (func(), error) {
	listener, err := net.Listen("unix", socket)
	if err != nil {
		return nil, fmt.Errorf("listen for VM tools: %w", err)
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			stop := context.AfterFunc(ctx, func() { conn.Close() })
			if err := serveMCP(ctx, conn, runner, log); err != nil && ctx.Err() == nil {
				fmt.Fprintln(log, "VM tools:", err)
			}
			stop()
			conn.Close()
		}
	}()
	return func() {
		cancel()
		listener.Close()
		<-done
	}, nil
}

type mcpRequest struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

type mcpError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func serveMCP(ctx context.Context, conn io.ReadWriter, runner vmToolRunner, log io.Writer) error {
	input, output := bufio.NewScanner(conn), json.NewEncoder(conn)
	input.Buffer(make([]byte, 4096), 1<<20)
	for input.Scan() {
		var request mcpRequest
		if err := json.Unmarshal(input.Bytes(), &request); err != nil {
			return err
		}
		if len(request.ID) == 0 {
			// MCP notifications do not get responses.
			continue
		}
		result, rpcErr := vmToolRequest(ctx, request, runner, log)
		response := struct {
			Version string          `json:"jsonrpc"`
			ID      json.RawMessage `json:"id"`
			Result  any             `json:"result,omitempty"`
			Error   *mcpError       `json:"error,omitempty"`
		}{Version: "2.0", ID: request.ID, Result: result, Error: rpcErr}
		if err := output.Encode(response); err != nil {
			return err
		}
	}
	return input.Err()
}

func vmToolRequest(ctx context.Context, request mcpRequest, runner vmToolRunner, log io.Writer) (any, *mcpError) {
	switch request.Method {
	case "initialize":
		var params struct {
			Version string `json:"protocolVersion"`
		}
		if err := json.Unmarshal(request.Params, &params); err != nil {
			return nil, &mcpError{-32602, "invalid initialize parameters"}
		}
		switch params.Version {
		case "2024-11-05", "2025-03-26", "2025-06-18", "2025-11-25":
		default:
			params.Version = "2025-11-25"
		}
		return map[string]any{
			"protocolVersion": params.Version,
			"capabilities":    map[string]any{"tools": struct{}{}},
			"serverInfo":      map[string]string{"name": "avi", "version": "0.1.0"},
		}, nil
	case "ping":
		return struct{}{}, nil
	case "tools/list":
		return map[string]any{"tools": []map[string]any{{
			"name":        "run",
			"description": "Run a shell command in the Avi VM, starting from the repository root. Use it to read and edit files and run builds or tests. Add missing tools with Nix, for example nix shell nixpkgs#jq --command jq --version. Shell state is fresh for each call. File changes and the Nix store persist for the chat.",
			"inputSchema": map[string]any{
				"type": "object", "properties": map[string]any{"command": map[string]string{"type": "string"}},
				"required": []string{"command"}, "additionalProperties": false,
			},
		}}}, nil
	case "tools/call":
		var params struct {
			Name      string `json:"name"`
			Arguments struct {
				Command string `json:"command"`
			} `json:"arguments"`
		}
		if err := json.Unmarshal(request.Params, &params); err != nil || params.Name != "run" || params.Arguments.Command == "" {
			return nil, &mcpError{-32602, "expected the run tool and a nonempty command"}
		}
		return runVMTool(ctx, runner, params.Arguments.Command, log), nil
	default:
		return nil, &mcpError{-32601, "method not found"}
	}
}

func runVMTool(ctx context.Context, runner vmToolRunner, command string, log io.Writer) any {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	fmt.Fprintf(log, "$ %s\n", command)
	result, err := runner.Run(ctx, command)
	text := fmt.Sprintf("Exit code: %d\n%s", result.ExitCode, result.Output)
	if err != nil {
		text = fmt.Sprintf("VM command failed: %v\n%s", err, result.Output)
	}
	fmt.Fprintln(log, text)
	return map[string]any{
		"content": []map[string]string{{"type": "text", "text": text}},
		"isError": err != nil || result.ExitCode != 0,
	}
}

func vmHelper(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) != 2 {
		return 2
	}
	var err error
	if args[0] == "vm-worker" {
		if args[1] != "/dev/virtio-ports/org.avi.worker" {
			fmt.Fprintln(stderr, "avi: vm-worker requires the Avi guest virtio port")
			return 2
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		err = vmproto.Worker(ctx, args[1], stderr)
	} else {
		err = forwardMCP(args[1], stdin, stdout)
	}
	if err != nil {
		fmt.Fprintln(stderr, "avi:", err)
		return 1
	}
	return 0
}

func forwardMCP(socket string, stdin io.Reader, stdout io.Writer) error {
	conn, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		return fmt.Errorf("connect to Avi VM tools: %w", err)
	}
	defer conn.Close()
	go func() {
		io.Copy(conn, stdin)
		conn.CloseWrite()
	}()
	_, err = io.Copy(stdout, conn)
	return err
}
