package vmproto

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"

	"avi/internal/gitjob"
	"avi/internal/jobexec"
)

type guest struct {
	root      string
	checkout  string
	baseline  string
	flake     string // ホストが明示した選択。空なら、チェックアウトごとに直下の flake を探す。
	log       io.Writer
	published []string
	// 送信したスナップショットに対する受領を待っている。sent は、そのスナップ
	// ショットを最後まで送れた場合だけ設定し、受領されたら published にする。
	awaitingReceipt bool
	sent            []string
	// diskSync は、最後に始めたディスクへの書き出し。終わるまで次を始めない。
	diskSync  *diskSync
	processes guestProcesses
	// unprotected は、取り込んだのに、まだ VM の HEAD とインデックスに記録できて
	// いない版。次のコマンドの前にやり直す。
	unprotected []gitjob.ImportRecord
}

// guestProcesses は、コマンドが残したプロセスの扱い。テストでは空にする。
type guestProcesses struct {
	// stop は、quiesce の要求で、コマンドが残したプロセスを止める。nil なら止めない。
	stop func() error
	// pause は、手元の変更を取り込む間、コマンドが残したプロセスを一時停止する。
	// writing は、それらが書き込み用に開いているファイルかを返す。nil なら止めない。
	pause func() (resume func(), writing func(fs.FileInfo) bool, err error)
}

// diskSync は、別の goroutine で行うディスクへの書き出し。err は done が
// 閉じた後に読む。
type diskSync struct {
	done chan struct{}
	err  error
}

// Worker は、ゲストで動き、専用の virtio シリアルポートを開く。
func Worker(ctx context.Context, devicePath string, log io.Writer) error {
	port, err := os.OpenFile(devicePath, os.O_RDWR|syscall.O_NONBLOCK, 0)
	if err != nil {
		return fmt.Errorf("open guest worker port: %w", err)
	}
	defer port.Close()
	info, err := port.Stat()
	if err != nil {
		return fmt.Errorf("inspect guest worker port: %w", err)
	}
	if info.Mode()&os.ModeCharDevice == 0 {
		return errors.New("guest worker port must be a character device")
	}
	stop := context.AfterFunc(ctx, func() { _ = port.Close() })
	defer stop()
	if err := serveGuest(ctx, port, log, guestProcesses{stop: stopOwnProcesses, pause: pauseOwnProcesses}); err != nil && ctx.Err() == nil {
		return err
	}
	return nil
}

func serve(ctx context.Context, port io.ReadWriteCloser, log io.Writer) error {
	return serveGuest(ctx, port, log, guestProcesses{})
}

// serveGuest は、ホストの要求を順に処理する。processes で、コマンドが残した
// プロセスを止める。
func serveGuest(ctx context.Context, port io.ReadWriteCloser, log io.Writer, processes guestProcesses) (err error) {
	root, err := os.MkdirTemp("", "avi-worker-")
	if err != nil {
		return err
	}
	g := guest{root: root, checkout: filepath.Join(root, "checkout"), log: log, processes: processes}
	defer func() {
		// ロード済みのチェックアウトは消さない。ホストは編集を回収できなかったとき
		// VM のディスクを残すが、ゲストには接続の終わりが正常な終了かどうか
		// 分からない。VM はセッションの後にディスクごと破棄される。
		if g.baseline == "" {
			os.RemoveAll(root)
			return
		}
		if err != nil {
			fmt.Fprintf(log, "guest session failed; retained guest checkout at %s\n", g.checkout)
		}
	}()
	if err := writeFrame(port, frame{Operation: "ready", Version: protocolVersion}, nil); err != nil {
		return fmt.Errorf("notify host worker is ready: %w", err)
	}
	var commandDone chan error
	var cancelCommand context.CancelFunc
	defer func() {
		if commandDone != nil {
			cancelCommand()
			_ = port.Close()
			<-commandDone
		}
	}()
	for ctx.Err() == nil {
		request, err := readFrame(port)
		if err == io.EOF {
			// 応答を送り終えたコマンドだけが残っていれば、正常な終了。
			if commandDone != nil {
				cancelCommand()
				_ = port.Close()
				err := <-commandDone
				commandDone = nil
				if err != nil {
					return err
				}
			}
			if g.awaitingReceipt {
				return errors.New("host closed the connection before the snapshot receipt")
			}
			return nil
		}
		if err != nil {
			return fmt.Errorf("read host request: %w", err)
		}
		if request.Operation == "cancel" {
			if request.Size != 0 {
				return errors.New("unexpected cancel request body")
			}
			if cancelCommand != nil {
				cancelCommand()
			}
			continue
		}
		if commandDone != nil {
			err := <-commandDone
			cancelCommand()
			commandDone, cancelCommand = nil, nil
			if err != nil {
				return err
			}
		}
		if g.awaitingReceipt {
			// 要求は順に処理するので、この受領は直前に送ったスナップショットの
			// ものに限られる。失敗した受領や不完全な受領では、一覧を進めない。
			g.awaitingReceipt = false
			if request.Operation != "snapshot-receipt" || request.Size != 0 {
				return fmt.Errorf("invalid snapshot receipt (operation %q, size %d)", request.Operation, request.Size)
			}
			if request.Accepted && g.sent != nil {
				g.published = g.sent
			}
			g.sent = nil
			continue
		}
		// アーカイブは、フレームを読む goroutine で受け取る。ディスクに置いた後は、
		// コマンドの実行中に取り消しのフレームを読める。
		var archive string
		if request.Operation == "verify" {
			var localErr error
			archive, localErr, err = receiveVerifyArchive(port, g.root, request.Size)
			if err != nil {
				return fmt.Errorf("read verification upload: %w", errors.Join(err, localErr))
			}
			if localErr != nil {
				err := writeFrame(port, frame{Operation: "verify", ExitCode: -1, Error: localErr.Error()}, nil)
				if err != nil {
					return fmt.Errorf("report verification upload failure: %w", err)
				}
				continue
			}
		} else if request.Operation == "load" || request.Operation == "import" {
			archive, err = receiveArchive(port, g.root, request.Size)
			if err != nil {
				return err
			}
		} else if request.Size != 0 {
			return fmt.Errorf("unexpected request body for %q", request.Operation)
		}
		// スナップショットも別の goroutine で作って送り、その間に cancel を読む。
		if request.Operation == "run" || request.Operation == "verify" || request.Operation == "snapshot" {
			commandCtx, cancel := context.WithCancel(ctx)
			cancelCommand = cancel
			commandDone = make(chan error, 1)
			go func(req frame, done chan<- error) {
				defer cancel()
				done <- g.handle(commandCtx, port, req, archive)
			}(request, commandDone)
			continue
		}
		if err := g.handle(ctx, port, request, archive); err != nil {
			return err
		}
	}
	return nil
}

func receiveArchive(r io.Reader, dir string, size int64) (string, error) {
	if size <= 0 || size > maxArchive {
		return "", fmt.Errorf("invalid snapshot size %d", size)
	}
	archive, err := os.CreateTemp(dir, "upload-")
	if err != nil {
		return "", err
	}
	err = readBody(r, archive, size, maxArchive)
	if err := errors.Join(err, archive.Close()); err != nil {
		os.Remove(archive.Name())
		return "", fmt.Errorf("receive repository snapshot: %w", err)
	}
	return archive.Name(), nil
}

func (g *guest) handle(ctx context.Context, port io.ReadWriter, request frame, archive string) error {
	if archive != "" {
		defer os.Remove(archive)
	}
	budget := 5 * time.Minute
	if request.TimeoutMillis > 0 {
		budget = time.Duration(min(request.TimeoutMillis, time.Hour.Milliseconds())) * time.Millisecond
	}
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()

	response := frame{Operation: request.Operation}
	var err error
	var body io.Reader
	var manifest []string
	switch request.Operation {
	case "load":
		err = g.load(ctx, archive, request.Flake)
	case "import":
		var result gitjob.ImportResult
		var protectErr error
		if result, protectErr, err = g.importHost(ctx, archive); err == nil {
			refused := encodeRefused(result.Refused)
			response.Size = int64(len(refused) + len(result.Patch))
			body = io.MultiReader(bytes.NewReader(refused), bytes.NewReader(result.Patch))
			response.PatchOmitted = result.PatchOmitted
			if protectErr != nil {
				response.GitError = limitNotice(protectErr.Error())
			}
		}
	case "run", "verify":
		var output []byte
		if request.Operation == "verify" {
			output, response.ExitCode, err = g.verify(ctx, archive, request.Command)
		} else {
			if len(g.unprotected) != 0 {
				if err := g.protectPaused(ctx); err != nil {
					response.Notice = limitNotice(fmt.Sprintf("Avi still could not commit the host changes it imported earlier in the VM repository, so Git commands that restore files, such as git checkout or git stash, could revert them: %v", err))
				}
			}
			output, response.ExitCode, err = g.run(ctx, g.checkout, request.Command)
			// ホストが編集を回収できずに終わると、VM のディスクだけが残る。
			// コマンドの編集をそのディスクに書き出してから応答する。
			response.Unsynced = !g.syncCheckout(ctx)
		}
		response.Size = int64(len(output))
		body = bytes.NewReader(output)
	case "quiesce":
		// ホストはこの後、終了時の成果物を取り、VM を止める。コマンドが残した
		// プロセスを止めてから書き出し、その後の書き込みで最終版が変わらない
		// ようにする。
		var stopErr error
		if g.processes.stop != nil {
			if stopErr = g.processes.stop(); stopErr != nil {
				fmt.Fprintf(g.log, "stop command processes: %v\n", stopErr)
			}
		}
		response.Running = stopErr != nil
		response.Unsynced = g.baseline == "" || !g.syncCheckout(ctx)
	case "patch", "snapshot":
		var file *os.File
		if request.Operation == "snapshot" {
			file, response.Size, manifest, err = g.snapshot(ctx)
		} else {
			file, response.Size, err = g.patch(ctx)
		}
		if file != nil {
			defer os.Remove(file.Name())
			defer file.Close()
			body = file
		}
	default:
		err = fmt.Errorf("unknown worker operation %q", request.Operation)
	}
	if err != nil {
		response.Error = err.Error()
	}
	if request.Operation == "snapshot" && err == nil {
		// 本文はチャンクで送る。中断されたら、送信中のチャンクの後に中断の印を
		// 送る。どちらの場合もホストは受領を返し、それを serve が読む。
		if err := writeHeader(port, response); err != nil {
			return fmt.Errorf("send guest snapshot response: %w", err)
		}
		g.awaitingReceipt = true
		sourceErr, wireErr := sendChunks(ctx, port, body, response.Size)
		if wireErr != nil {
			return fmt.Errorf("send guest snapshot: %w", wireErr)
		}
		if sourceErr == nil {
			g.sent = manifest
		}
		return nil
	}
	if err := writeFrame(port, response, body); err != nil {
		return fmt.Errorf("send guest %s response: %w", request.Operation, err)
	}
	return nil
}

func (g *guest) load(ctx context.Context, archive, flake string) error {
	if g.baseline != "" {
		return errors.New("a repository snapshot is already open")
	}
	baseline, err := gitjob.RestoreSnapshot(ctx, archive, g.checkout, g.log)
	if err == nil {
		_, err = checkoutFlake(g.checkout, flake)
	}
	if err != nil {
		return errors.Join(err, os.RemoveAll(g.checkout))
	}
	g.baseline = baseline
	g.flake = flake
	return nil
}

// importHost は、ホストが送った手元の変更を作業ツリーに書き込み、終了時の
// パッチの基準を、取り込んだ版を含むコミットに進める。その間、コマンドが残した
// プロセスは止めておく。取り込んだ版を VM の HEAD とインデックスに記録できな
// かった理由は protectErr で返し、次のコマンドの前にやり直す。
func (g *guest) importHost(ctx context.Context, archive string) (result gitjob.ImportResult, protectErr, err error) {
	if g.baseline == "" {
		return result, nil, errors.New("load a repository snapshot before importing host changes")
	}
	resume, writing, err := g.pause()
	if err != nil {
		return result, nil, err
	}
	defer resume()
	result, err = gitjob.ImportHostChanges(ctx, g.checkout, g.baseline, archive, gitjob.ImportOptions{Writing: writing, PatchLimit: maxPatch}, g.log)
	if err != nil {
		return result, nil, err
	}
	g.baseline = result.Baseline
	// 受領済みの一覧がまだなければ、スナップショットは基準のコミットから一覧を
	// 作る。新しい基準には書き込んだパスが入っている。一覧があれば、無視対象でも
	// 次のスナップショットに入るよう、書き込んだパスを足す。
	if g.published != nil {
		known := make(map[string]bool, len(g.published))
		for _, name := range g.published {
			known[name] = true
		}
		for _, name := range result.Imported {
			if !known[name] {
				g.published = append(g.published, name)
			}
		}
	}
	g.unprotected = append(g.unprotected, result.Records...)
	if len(g.unprotected) != 0 {
		protectErr = g.protect(ctx)
	}
	return result, protectErr, nil
}

// pause は、コマンドが残したプロセスを一時停止する。止める手段がなければ何もしない。
func (g *guest) pause() (resume func(), writing func(fs.FileInfo) bool, err error) {
	if g.processes.pause == nil {
		return func() {}, nil, nil
	}
	resume, writing, err = g.processes.pause()
	if err != nil {
		return nil, nil, fmt.Errorf("pause command processes: %w", err)
	}
	return resume, writing, nil
}

// protect は、取り込んだ版を VM の HEAD とインデックスに記録する。失敗したら
// 次の機会にやり直す。エージェントの Git と重ならないよう、プロセスは止めておくこと。
func (g *guest) protect(ctx context.Context) error {
	if err := gitjob.ProtectImported(ctx, g.checkout, g.baseline, g.unprotected, g.log); err != nil {
		return err
	}
	g.unprotected = nil
	return nil
}

// protectPaused は、プロセスを止めて protect をやり直す。
func (g *guest) protectPaused(ctx context.Context) error {
	resume, _, err := g.pause()
	if err != nil {
		return err
	}
	defer resume()
	return g.protect(ctx)
}

func (g *guest) verify(ctx context.Context, archive, command string) (output []byte, code int, err error) {
	if g.baseline == "" {
		return nil, -1, errors.New("load a repository snapshot before verification")
	}
	dir, err := os.MkdirTemp(g.root, "verify-")
	if err != nil {
		return nil, -1, err
	}
	defer func() { err = errors.Join(err, removeVerifyDir(dir)) }()
	checkout := filepath.Join(dir, "checkout")
	if _, err := gitjob.RestoreSnapshot(ctx, archive, checkout, g.log); err != nil {
		return nil, -1, err
	}
	return g.run(ctx, checkout, command)
}

// removeVerifyDir は、検証用のディレクトリを消す。検証のコマンドは、中身のある
// 読み取り専用のディレクトリ（Go のモジュールキャッシュなど）を残すことがあり、
// os.RemoveAll だけでは消せない。その場合は、dir の中でワーカーが所有する
// ディレクトリに所有者の権限を足してから消し直す。
func removeVerifyDir(dir string) error {
	if os.RemoveAll(dir) == nil {
		return nil
	}
	fixErr := makeDirsWritable(dir)
	if err := os.RemoveAll(dir); err != nil {
		return errors.Join(err, fixErr)
	}
	return nil
}

// oPath は Linux の O_PATH。amd64 の syscall パッケージは公開していない。
const oPath = 0x200000

// makeDirsWritable は、dir とその下のディレクトリのうち、ワーカーが所有するものに
// 所有者の読み書きと検索の権限を足す。シンボリックリンクはたどらない。各
// ディレクトリは、名前を引き直さず、開いた記述子を通して変える。
func makeDirsWritable(dir string) error {
	fd, err := syscall.Open(dir, oPath|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	return makeDirWritable(fd)
}

// makeDirWritable は、O_PATH で開いたディレクトリ fd とその下を処理し、fd を閉じる。
func makeDirWritable(fd int) error {
	defer syscall.Close(fd)
	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil {
		return err
	}
	if st.Uid != uint32(os.Getuid()) {
		return nil // 所有者でなければ、権限を変えられない。
	}
	// O_PATH の記述子には fchmod を使えない。/proc の記述子のリンクは、開いた
	// ディレクトリそのものを指す。
	self := fmt.Sprintf("/proc/self/fd/%d", fd)
	if st.Mode&0o700 != 0o700 {
		if err := syscall.Chmod(self, st.Mode&0o7777|0o700); err != nil {
			return err
		}
	}
	dir, err := os.OpenFile(self, os.O_RDONLY|syscall.O_DIRECTORY, 0)
	if err != nil {
		return err
	}
	defer dir.Close()
	names, err := dir.Readdirnames(-1)
	errs := []error{err}
	for _, name := range names {
		child, err := syscall.Openat(int(dir.Fd()), name, oPath|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
		if errors.Is(err, syscall.ENOTDIR) || errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.ENOENT) {
			continue // ファイルとシンボリックリンクは、親に書き込めれば消せる。
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		errs = append(errs, makeDirWritable(child))
	}
	return errors.Join(errs...)
}

func (g *guest) run(ctx context.Context, checkout, command string) ([]byte, int, error) {
	if g.baseline == "" {
		return nil, -1, errors.New("load a repository snapshot before running a command")
	}
	if len(command) == 0 || len(command) > maxCommand {
		return nil, -1, fmt.Errorf("command must contain between 1 and %d bytes", maxCommand)
	}

	args := []string{"--noprofile", "--norc", "-c", command}
	cmd := exec.Command("bash", args...)
	ref, err := checkoutFlake(checkout, g.flake)
	if err != nil {
		return nil, -1, err
	}
	if ref != "" {
		nixArgs := []string{"--extra-experimental-features", "nix-command flakes", "develop", "--no-write-lock-file", ref, "--command", "bash"}
		cmd = exec.Command("nix", append(nixArgs, args...)...)
	}
	cmd.Dir = checkout
	cmd.Env = []string{"TERM=dumb", "LANG=C.UTF-8"}
	for _, name := range []string{
		"HOME", "USER", "LOGNAME", "PATH", "TMPDIR", "NIX_PATH", "NIX_REMOTE",
		"SSL_CERT_FILE", "NIX_SSL_CERT_FILE", "HTTPS_PROXY", "https_proxy",
	} {
		if value, ok := os.LookupEnv(name); ok {
			cmd.Env = append(cmd.Env, name+"="+value)
		}
	}

	reader, writer, err := os.Pipe()
	if err != nil {
		return nil, -1, err
	}
	defer reader.Close()
	var output commandOutput
	drained := make(chan error, 1)
	go func() {
		_, err := io.Copy(&output, reader)
		drained <- err
	}()
	code, runErr := jobexec.Run(ctx, cmd, writer)
	closeErr := writer.Close()
	// 切り離されたプロセスが、出力のパイプをまだ開いていることがある。
	_ = reader.SetReadDeadline(time.Now().Add(time.Second))
	drainErr := <-drained
	if errors.Is(drainErr, os.ErrDeadlineExceeded) {
		drainErr = nil
	}
	return output.bytes(), code, errors.Join(runErr, closeErr, drainErr)
}

// snapshotStarting は、テストがスナップショットの作成中を再現するためのもの。
var snapshotStarting = func(context.Context) {}

func (g *guest) snapshot(ctx context.Context) (*os.File, int64, []string, error) {
	if g.baseline == "" {
		return nil, 0, nil, errors.New("load a repository snapshot before requesting working files")
	}
	snapshotStarting(ctx)
	path := filepath.Join(g.root, "worktree.tar")
	published, err := gitjob.SnapshotKeeping(ctx, g.checkout, path, g.baseline, g.log, g.published)
	if err != nil {
		return nil, 0, nil, err
	}
	file, size, err := openArchive(path)
	if err != nil {
		os.Remove(path)
		return nil, 0, nil, err
	}
	return file, size, published, nil
}

func (g *guest) patch(ctx context.Context) (_ *os.File, size int64, err error) {
	if g.baseline == "" {
		return nil, 0, errors.New("load a repository snapshot before requesting a patch")
	}
	file, err := os.CreateTemp(g.root, "patch-")
	if err != nil {
		return nil, 0, err
	}
	defer func() {
		if err != nil {
			_ = file.Close()
			_ = os.Remove(file.Name())
		}
	}()
	writer := patchWriter{file: file}
	// ホストと共有したファイルは、後から無視対象になっても回収用のパッチに入れる。
	// 一度も共有していない無視ファイルは入れない。
	if err := gitjob.DiffKeeping(ctx, g.checkout, "", g.baseline, g.published, &writer, g.log); err != nil {
		return nil, 0, err
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return nil, 0, err
	}
	return file, writer.size, nil
}

func checkoutFlake(checkout, ref string) (string, error) {
	if ref == "" {
		info, err := os.Lstat(filepath.Join(checkout, "flake.nix"))
		if errors.Is(err, os.ErrNotExist) {
			return "", nil
		}
		if err != nil {
			return "", err
		}
		if !info.Mode().IsRegular() {
			return "", nil
		}
		ref = "."
	}
	path, output, _ := strings.Cut(strings.TrimPrefix(ref, "path:"), "#")
	if path == "" {
		path = "."
	}
	if !filepath.IsLocal(path) || strings.ContainsAny(path, ":?\x00") ||
		strings.ContainsAny(output, "#?\x00") || strings.IndexFunc(output, unicode.IsSpace) >= 0 {
		return "", fmt.Errorf("invalid development shell reference %q; use a repository-relative path", ref)
	}
	checkout, err := filepath.EvalSymlinks(checkout)
	if err != nil {
		return "", fmt.Errorf("resolve checkout: %w", err)
	}
	target, err := filepath.EvalSymlinks(filepath.Join(checkout, path))
	if err != nil {
		return "", fmt.Errorf("resolve development shell %q: %w", ref, err)
	}
	relative, err := filepath.Rel(checkout, target)
	if err != nil || !filepath.IsLocal(relative) {
		return "", fmt.Errorf("development shell %q must stay inside the checkout", ref)
	}
	flake, err := os.Lstat(filepath.Join(target, "flake.nix"))
	if err != nil {
		return "", fmt.Errorf("find development shell %q: %w", ref, err)
	}
	if !flake.Mode().IsRegular() {
		return "", fmt.Errorf("development shell %q must contain a regular flake.nix", ref)
	}
	target = "path:" + target
	if output != "" {
		target += "#" + output
	}
	return target, nil
}

const truncatedOutput = "\n[avi: guest command output truncated]\n"

type commandOutput struct {
	buffer    bytes.Buffer
	truncated bool
}

func (o *commandOutput) Write(data []byte) (int, error) {
	size := min(maxOutput-len(truncatedOutput)-o.buffer.Len(), len(data))
	o.buffer.Write(data[:size])
	o.truncated = o.truncated || size < len(data)
	return len(data), nil
}

func (o *commandOutput) bytes() []byte {
	if o.truncated {
		o.buffer.WriteString(truncatedOutput)
	}
	return o.buffer.Bytes()
}

type patchWriter struct {
	file *os.File
	size int64
}

func (w *patchWriter) Write(data []byte) (int, error) {
	if w.size+int64(len(data)) > maxPatch {
		return 0, fmt.Errorf("patch exceeds %d bytes", maxPatch)
	}
	count, err := w.file.Write(data)
	w.size += int64(count)
	return count, err
}

// syncGrace は、コマンドの期限が過ぎた後や取り消された後に、ディスクへの
// 書き出しを待つ時間。ホストはその後も commandCancelGrace の間、応答を待つ。
const syncGrace = time.Second

// syncCheckout は、チェックアウトの書き込みをディスクに反映し、その完了を
// 確かめられたかを返す。書き出しは取り消せないので、別の goroutine で行い、
// コマンドの期限か取り消しまで待つ。待ちきれなければ確かめられなかったと返し、
// 応答を遅らせてホストとの接続を失わないようにする。書き出しはその後も続く。
// ディスクが止まっても書き出しが積み重ならないよう、同時に行うのは1件だけにする。
func (g *guest) syncCheckout(ctx context.Context) bool {
	// 期限か取り消しが来たら、待ち始める前でも待っている途中でも、そこから
	// syncGrace だけ待つ。猶予は、前の書き出しとこの書き出しを合わせて1回だけ。
	wait, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	stopGrace := context.AfterFunc(ctx, func() {
		time.AfterFunc(syncGrace, cancel)
	})
	defer stopGrace()
	// 前のコマンドの書き出しが残っていれば、終わるのを待つ。それはこのコマンドの
	// 編集より前に始まったので、終わってもこのコマンドの編集を書き出したとは
	// 限らない。この後に始める書き出しの完了だけを確かめる。
	if earlier := g.diskSync; earlier != nil && !earlier.wait(wait) {
		fmt.Fprintln(g.log, "write guest checkout to disk: an earlier write is still running")
		return false
	}
	current := &diskSync{done: make(chan struct{})}
	g.diskSync = current
	go func(dir string) {
		current.err = syncFilesystem(dir)
		close(current.done)
	}(g.checkout)
	if !current.wait(wait) {
		fmt.Fprintln(g.log, "write guest checkout to disk: not confirmed before the command's response")
		return false
	}
	if current.err != nil {
		fmt.Fprintf(g.log, "write guest checkout to disk: %v\n", current.err)
		return false
	}
	return true
}

// wait は、書き出しが終わるまで、または ctx が終わるまで待ち、終わったかを返す。
// 同時に起きたら、書き出しの完了を選ぶ。
func (s *diskSync) wait(ctx context.Context) bool {
	select {
	case <-s.done:
		return true
	case <-ctx.Done():
		select {
		case <-s.done:
			return true
		default:
			return false
		}
	}
}

// stopProcessesTimeout は、コマンドが残したプロセスが消えるのを待つ上限。
const stopProcessesTimeout = 5 * time.Second

// stopOwnProcesses は、ワーカーと同じユーザーのほかのプロセスをすべて止め、
// 消えるまで待つ。VM の中でこのユーザーで動くのはワーカーとコマンドだけなので、
// コマンドが残したバックグラウンドのプロセス（別のセッションに移ったものも
// 含む）を止められる。ワーカーだけが VM の中で使う。
func stopOwnProcesses() error {
	if os.Geteuid() == 0 {
		return errors.New("refusing to stop every process as root")
	}
	deadline := time.Now().Add(stopProcessesTimeout)
	for {
		// Linux の kill(-1) は、呼び出したプロセス自身と init には送らない。
		if err := syscall.Kill(-1, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			return fmt.Errorf("signal command processes: %w", err)
		}
		remaining, err := ownProcesses()
		if err != nil {
			return err
		}
		if len(remaining) == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%d command processes did not stop", len(remaining))
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// pauseOwnProcesses は、ワーカーと同じユーザーのほかのプロセス（コマンドが残した
// もの）を SIGSTOP で一時停止し、それらが書き込み用に開いている通常ファイルを
// 調べる。resume は、止めたプロセスを再開する。もともと止まっていたプロセスは
// 再開しない。ワーカーだけが VM の中で使う。
func pauseOwnProcesses() (resume func(), writing func(fs.FileInfo) bool, err error) {
	if os.Geteuid() == 0 {
		return nil, nil, errors.New("refusing to pause every process as root")
	}
	initial, err := ownProcessStates()
	if err != nil {
		return nil, nil, err
	}
	var states map[int]byte
	resume = func() {
		for pid, state := range states {
			if stoppedState(state) && !stoppedState(initial[pid]) {
				_ = syscall.Kill(pid, syscall.SIGCONT)
			}
		}
	}
	fail := func(err error) (func(), func(fs.FileInfo) bool, error) {
		if current, listErr := ownProcessStates(); listErr == nil {
			states = current
		}
		resume()
		return nil, nil, err
	}
	deadline := time.Now().Add(stopProcessesTimeout)
	for {
		// Linux の kill(-1) は、呼び出したプロセス自身と init には送らない。
		if err := syscall.Kill(-1, syscall.SIGSTOP); err != nil && !errors.Is(err, syscall.ESRCH) {
			return fail(fmt.Errorf("pause command processes: %w", err))
		}
		if states, err = ownProcessStates(); err != nil {
			return fail(err)
		}
		running := 0
		for _, state := range states {
			if !stoppedState(state) && state != 'Z' && state != 'X' {
				running++
			}
		}
		if running == 0 {
			break
		}
		if time.Now().After(deadline) {
			return fail(fmt.Errorf("%d command processes did not pause", running))
		}
		time.Sleep(10 * time.Millisecond)
	}
	open := make(map[[2]uint64]bool)
	for pid, state := range states {
		if state == 'Z' || state == 'X' {
			continue
		}
		if err := writableFiles(pid, open); err != nil {
			return fail(fmt.Errorf("inspect files open in process %d: %w", pid, err))
		}
	}
	return resume, func(info fs.FileInfo) bool {
		st, ok := info.Sys().(*syscall.Stat_t)
		return ok && open[[2]uint64{uint64(st.Dev), st.Ino}]
	}, nil
}

func stoppedState(state byte) bool {
	return state == 'T' || state == 't'
}

// writableFiles は、プロセス pid が書き込み用に開いている通常ファイルを、
// デバイスと inode の組で open に加える。
func writableFiles(pid int, open map[[2]uint64]bool) error {
	dir := fmt.Sprintf("/proc/%d/fd", pid)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil // 調べている間に終わった
	}
	if errors.Is(err, fs.ErrPermission) {
		// gpg-agent などは自分をダンプ不可にして、開いているファイルを隠す。
		// 作業ツリーに書き込むプロセスではないので、調べずに進める。
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		info, err := os.ReadFile(fmt.Sprintf("/proc/%d/fdinfo/%s", pid, entry.Name()))
		if err != nil {
			continue // 調べている間に閉じた
		}
		flags, ok := fdFlags(info)
		if !ok || flags&syscall.O_ACCMODE == syscall.O_RDONLY {
			continue
		}
		file, err := os.Stat(filepath.Join(dir, entry.Name()))
		if err != nil || !file.Mode().IsRegular() {
			continue
		}
		if st, ok := file.Sys().(*syscall.Stat_t); ok {
			open[[2]uint64{uint64(st.Dev), st.Ino}] = true
		}
	}
	return nil
}

// fdFlags は、/proc/PID/fdinfo/FD の flags の行を読む。
func fdFlags(info []byte) (int, bool) {
	for _, line := range strings.Split(string(info), "\n") {
		if value, ok := strings.CutPrefix(line, "flags:"); ok {
			flags, err := strconv.ParseInt(strings.TrimSpace(value), 8, 64)
			return int(flags), err == nil
		}
	}
	return 0, false
}

// ownProcesses は、このプロセスのほかに、同じ実効ユーザーで動いているプロセスの
// ID を返す。ゾンビは書き込めないので含めない。
func ownProcesses() ([]int, error) {
	states, err := ownProcessStates()
	if err != nil {
		return nil, err
	}
	var pids []int
	for pid, state := range states {
		if state != 'Z' && state != 'X' {
			pids = append(pids, pid)
		}
	}
	return pids, nil
}

// ownProcessStates は、このプロセスのほかに、同じ実効ユーザーで動いている
// プロセスの状態（/proc/PID/stat の 3 番目の項目）を返す。
func ownProcessStates() (map[int]byte, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	self, uid := os.Getpid(), uint32(os.Geteuid())
	states := make(map[int]byte)
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid == self {
			continue
		}
		info, err := os.Stat("/proc/" + entry.Name())
		if err != nil {
			continue // 調べている間に消えた
		}
		if st, ok := info.Sys().(*syscall.Stat_t); !ok || st.Uid != uid {
			continue
		}
		stat, err := os.ReadFile("/proc/" + entry.Name() + "/stat")
		if err != nil {
			continue
		}
		// 括弧で囲んだプロセス名には、空白や括弧が入りうる。
		end := bytes.LastIndexByte(stat, ')')
		if end < 0 {
			continue
		}
		if fields := strings.Fields(string(stat[end+1:])); len(fields) > 0 && len(fields[0]) == 1 {
			states[pid] = fields[0][0]
		}
	}
	return states, nil
}

// syncFilesystem は、dir があるファイルシステムの書き込みをディスクに反映する。
// テストは遅いディスクを再現するために差し替える。
// Go の syscall パッケージには syncfs の番号がないので、アーキテクチャごとに指定する。
var syncFilesystem = func(dir string) error {
	var number uintptr
	switch runtime.GOARCH {
	case "amd64":
		number = 306
	case "arm64":
		number = 267
	default:
		syscall.Sync()
		return nil
	}
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, _, e := syscall.Syscall(number, f.Fd(), 0, 0); e != 0 {
		return e
	}
	return nil
}
