package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/signal"
	"syscall"
	"time"

	"avi/internal/vmproto"
)

type vmToolRunner interface {
	Run(context.Context, string) (vmproto.Result, error)
	Verify(context.Context, string) (vmproto.Result, error)
	Resolve(ctx context.Context, path string, keepHost bool, reviewID string) (vmproto.Result, error)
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
			// MCP の通知には応答しない。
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
		commandSchema := map[string]any{
			"type": "object", "properties": map[string]any{"command": map[string]string{"type": "string"}},
			"required": []string{"command"}, "additionalProperties": false,
		}
		return map[string]any{"tools": []map[string]any{
			{
				"name": "run", "inputSchema": commandSchema,
				"description": "Run a shell command at the repository root in the persistent Avi VM. Each call gets a fresh shell. Before the command, Avi imports the user's host edits into the VM where it can, and the result lists the imported paths and conflicting or otherwise refused ones. Completed file changes are reflected in the working tree after each command; conflicts are reported.",
			},
			{
				"name": "verify", "inputSchema": commandSchema,
				"description": "Run tests in a temporary VM checkout of the current host working tree, including the user's edits. An empty command checks for file conflicts only.",
			},
			{
				"name": "resolve", "description": "Resolve one reported conflict using the host or VM version explicitly chosen by the user. Avi tries to import a kept host version into the VM before the next command. The VM keeps its own version if the session excludes the path, or if the path is ignored by Git on the host and was not shared; the result says so.",
				"inputSchema": map[string]any{
					"type": "object", "properties": map[string]any{
						"path":   map[string]string{"type": "string", "description": "Conflicting path relative to the repository root"},
						"choice": map[string]any{"type": "string", "enum": []string{"host", "vm"}},
						"review": map[string]string{"type": "string", "description": "Review filename returned by Avi for the exact diff the user approved"},
					},
					"required": []string{"path", "choice", "review"}, "additionalProperties": false,
				},
			},
		}}, nil
	case "tools/call":
		return callVMTool(ctx, runner, request.Params, log)
	default:
		return nil, &mcpError{-32601, "method not found"}
	}
}

func callVMTool(ctx context.Context, runner vmToolRunner, raw json.RawMessage, log io.Writer) (any, *mcpError) {
	var params struct {
		Name      string `json:"name"`
		Arguments struct {
			Command *string `json:"command"`
			Path    string  `json:"path"`
			Choice  string  `json:"choice"`
			Review  string  `json:"review"`
		} `json:"arguments"`
	}
	if err := json.Unmarshal(raw, &params); err != nil {
		return nil, &mcpError{-32602, "invalid tool arguments"}
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	var result vmproto.Result
	var err error
	args := params.Arguments
	switch params.Name {
	case "run":
		if args.Command == nil || *args.Command == "" {
			return nil, &mcpError{-32602, "run requires a nonempty command"}
		}
		fmt.Fprintf(log, "$ %s\n", *args.Command)
		result, err = runner.Run(ctx, *args.Command)
	case "verify":
		if args.Command == nil {
			return nil, &mcpError{-32602, "verify requires a command string"}
		}
		fmt.Fprintf(log, "Verify working tree: %s\n", *args.Command)
		result, err = runner.Verify(ctx, *args.Command)
	case "resolve":
		if !fs.ValidPath(args.Path) || args.Path == "." || (args.Choice != "host" && args.Choice != "vm") || args.Review == "" {
			return nil, &mcpError{-32602, "resolve requires a repository-relative path, a choice of host or vm, and the approved review filename"}
		}
		fmt.Fprintf(log, "Resolve %q: keep %s (review %q)\n", args.Path, args.Choice, args.Review)
		result, err = runner.Resolve(ctx, args.Path, args.Choice == "host", args.Review)
	default:
		return nil, &mcpError{-32602, "unknown VM tool"}
	}
	text := fmt.Sprintf("Exit code: %d\n%s", result.ExitCode, result.Output)
	if err != nil {
		text = fmt.Sprintf("Avi %s failed: %v\n%s", params.Name, err, result.Output)
	}
	fmt.Fprintln(log, text)
	return map[string]any{
		"content": []map[string]string{{"type": "text", "text": text}},
		"isError": err != nil || result.ExitCode != 0,
	}, nil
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
