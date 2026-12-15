package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"avi/internal/gitjob"
	"avi/internal/qemuvm"
	"avi/internal/vmproto"
)

type chatOptions struct {
	auth, flake, out, launcher string
}

func chatCommand(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	var opts chatOptions
	flags := flag.NewFlagSet("avi", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.StringVar(&opts.auth, "auth", "subscription", "Claude authentication: subscription or api-key")
	flags.StringVar(&opts.flake, "flake", "", "flake directory relative to the repository root (default: detect a root flake)")
	flags.StringVar(&opts.out, "out", "", "new directory for session artifacts")
	flags.StringVar(&opts.launcher, "vm-launcher", "", "path to avi-vm (default: next to avi or on PATH)")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if flags.NArg() != 0 || (opts.auth != "subscription" && opts.auth != "api-key") {
		usage(stderr)
		return 2
	}

	authCtx, stopAuth := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	claude, err := newClaudeSession(authCtx, opts.auth)
	if err == nil {
		err = claude.authenticate(authCtx, stdin, stdout, stderr)
	}
	authInterrupted := authCtx.Err() != nil
	stopAuth()
	if authInterrupted {
		return 130
	}
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 130 {
			return 130
		}
		fmt.Fprintln(stderr, "avi:", err)
		return 1
	}

	fmt.Fprint(stdout, "avi> ")
	prompt, err := readLine(stdin)
	if err != nil && !errors.Is(err, io.EOF) {
		fmt.Fprintln(stderr, "avi: read first message:", err)
		return 1
	}
	prompt = strings.TrimSpace(prompt)
	if prompt == "" {
		return 0
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := runChat(ctx, opts, claude, prompt, stdin, stdout, stderr); err != nil {
		fmt.Fprintln(stderr, "avi:", err)
		if ctx.Err() != nil {
			return 130
		}
		return 1
	}
	return 0
}

func runChat(ctx context.Context, opts chatOptions, claude *claudeSession, prompt string, stdin io.Reader, stdout, stderr io.Writer) (jobErr error) {
	launcher := opts.launcher
	if launcher == "" {
		launcher = filepath.Join(filepath.Dir(claude.self), "avi-vm")
		if _, err := os.Stat(launcher); errors.Is(err, os.ErrNotExist) {
			launcher = "avi-vm"
		}
	}
	launcher, err := exec.LookPath(launcher)
	if err != nil {
		return fmt.Errorf("locate avi-vm (build it with make vm): %w", err)
	}
	scratch, err := os.MkdirTemp("", "avi-chat-")
	if err != nil {
		return fmt.Errorf("create session workspace: %w", err)
	}
	defer func() { jobErr = errors.Join(jobErr, os.RemoveAll(scratch)) }()
	archive := filepath.Join(scratch, "checkout.tar")
	if err := gitjob.Snapshot(ctx, ".", archive, stderr, scratch); err != nil {
		return err
	}
	out, err := chatOutputDir(opts.out, claude.stateRoot)
	if err != nil {
		return err
	}
	fmt.Fprintln(stdout, "Artifacts:", out)
	runLog, err := createArtifact(out, "run.log")
	if err != nil {
		return err
	}
	defer func() { jobErr = errors.Join(jobErr, runLog.Close()) }()
	commandsLog, err := createArtifact(out, "commands.log")
	if err != nil {
		return err
	}
	defer func() { jobErr = errors.Join(jobErr, commandsLog.Close()) }()
	mirror, err := gitjob.NewMirror(ctx, ".", archive, runLog, scratch, out)
	if err != nil {
		return err
	}

	fmt.Fprintln(stdout, "Starting the work VM…")
	bootCtx, cancelBoot := context.WithTimeout(ctx, 3*time.Minute)
	vm, err := qemuvm.Start(bootCtx, launcher, claude.self, runLog)
	if err != nil {
		cancelBoot()
		return err
	}
	client := vmproto.NewClient(vm.Conn)
	// VM の編集をパッチとして保存できなかったら、または終了時の VM の作業ファイルを
	// すべては取得できなかったら（サブモジュールや入れ子のリポジトリの中身を含む）、
	// VM のディスクを消さずに残す。
	// ゲストはコマンドごとに作業ツリーをディスクへ書き出しているので、接続が
	// 切れても、そこから編集を取り出せる。
	keepDisk := false
	defer func() {
		if !keepDisk {
			jobErr = errors.Join(jobErr, vm.Close())
			return
		}
		// VM を止めると、ディスクに書き出していない編集は失われる。止める前に、
		// コマンドが残したプロセスをゲストに止めさせ、作業ツリーの最終版を
		// ディスクに書き出させる。接続が切れていれば頼めないので、確かめられた
		// 範囲を伝える。
		quiesceCtx, cancelQuiesce := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		onDisk, quiesceErr := client.Quiesce(quiesceCtx)
		cancelQuiesce()
		if quiesceErr != nil {
			fmt.Fprintf(runLog, "quiesce VM before keeping its disk: %v\n", quiesceErr)
		}
		disk, err := vm.CloseKeepingDisk(out)
		unsynced := ""
		switch {
		case onDisk:
		case client.EditsOnDisk():
			unsynced = " The VM confirmed writing its last command's edits to that disk, but not later writes by processes the commands left running, so those may be missing."
		default:
			unsynced = " The VM did not confirm writing its last command's edits to that disk, so they may be missing."
		}
		switch {
		case disk != "" && err == nil:
			fmt.Fprintf(stderr, "Some VM changes could not be saved. The VM disk is kept at %s, with vm-disk-base next to it keeping its base image; the VM worktree is under /tmp/avi-worker-*/checkout on that disk.%s\n", disk, unsynced)
		case disk != "":
			// ベースイメージを GC から守れたかは分からない。その旨も伝える。
			fmt.Fprintf(stderr, "Some VM changes could not be saved. The VM disk is kept at %s, but its base image may not be protected from garbage collection; the VM worktree is under /tmp/avi-worker-*/checkout on that disk.%s\n", disk, unsynced)
		}
		if err != nil {
			jobErr = errors.Join(jobErr, fmt.Errorf("keep VM disk with unsaved changes: %w", err))
		}
	}()
	err = client.Ready(bootCtx)
	cancelBoot()
	if err != nil {
		return fmt.Errorf("wait for work VM: %w", err)
	}
	if err := client.Load(ctx, archive, opts.flake); err != nil {
		return fmt.Errorf("load repository in VM: %w", err)
	}
	worktree := &liveWorktree{guest: client, mirror: mirror, scratch: scratch, out: out}
	defer func() {
		publishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		captured, notice, err := worktree.publishFinal(publishCtx)
		if !captured {
			// changes.patch の後に VM のプロセスが変えた版は、ディスクにしか残らない。
			keepDisk = true
		}
		if notice != "" {
			fmt.Fprintf(stderr, "Note: %s.\n", notice)
		}
		jobErr = errors.Join(jobErr, err)
	}()
	// 中断されたツールが反映すべき編集を残していても、終了時の作業ツリーの転送が
	// 時間切れになっても、レビュー用の成果物を先に保存する。
	defer func() {
		patchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		path, err := saveVMPatch(patchCtx, client, out)
		if err != nil {
			keepDisk = true
			jobErr = errors.Join(jobErr, fmt.Errorf("save VM changes: %w", err))
			return
		}
		fmt.Fprintln(stdout, "Changes:", path)
	}()

	bridgeDir := filepath.Join(scratch, "mcp")
	if err := os.Mkdir(bridgeDir, 0o700); err != nil {
		return fmt.Errorf("create VM tool directory: %w", err)
	}
	closeTools, err := serveVMTools(ctx, filepath.Join(bridgeDir, "tools.sock"), worktree, commandsLog)
	if err != nil {
		return err
	}
	defer closeTools()
	claude.bridgeDir = bridgeDir

	return claude.chat(ctx, prompt, stdin, stdout, stderr)
}

// readLine は、1 バイトずつ読み、複数行の貼り付けなど、最初の行より後の入力を
// Claude Code のために端末に残す。元のファイルを渡せば、Claude の標準入力は
// 端末のままになる。
func readLine(r io.Reader) (string, error) {
	var line []byte
	var b [1]byte
	for {
		n, err := r.Read(b[:])
		if n == 1 {
			line = append(line, b[0])
			if b[0] == '\n' {
				return string(line), nil
			}
		}
		if err != nil {
			return string(line), err
		}
	}
}

func chatOutputDir(requested, stateRoot string) (string, error) {
	if requested != "" {
		return makeOutputDir(requested)
	}
	parent := filepath.Join(stateRoot, "sessions")
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return "", fmt.Errorf("create session artifact parent: %w", err)
	}
	return os.MkdirTemp(parent, "session-")
}

func saveVMPatch(ctx context.Context, client *vmproto.Client, out string) (string, error) {
	file, err := os.CreateTemp(out, ".changes-")
	if err != nil {
		return "", err
	}
	defer os.Remove(file.Name())
	patchErr := client.Patch(ctx, file)
	if err := errors.Join(patchErr, file.Close()); err != nil {
		return "", err
	}
	path := filepath.Join(out, "changes.patch")
	return path, os.Rename(file.Name(), path)
}
