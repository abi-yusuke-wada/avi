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
	"slices"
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
}

// guestProcesses は、コマンドが残したプロセスの扱い。テストでは空にする。
type guestProcesses struct {
	// stop は、quiesce の要求で、コマンドが残したプロセスを止める。nil なら止めない。
	stop func() error
	// pause は、手元の変更を取り込む間、コマンドが残したプロセスを一時停止する。
	// writing は、それらが書き込み用に開いているファイルかを返す。nil なら止めない。
	pause func(ctx context.Context) (resume func(), writing func(fs.FileInfo) bool, err error)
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
		if request.Operation == "verify" || request.Operation == "import" {
			// 保存だけが失敗したら、残りのチャンクを読み切ってエラーを応答し、同じ
			// 接続で次の要求を受け付ける。
			var localErr error
			archive, localErr, err = receiveVerifyArchive(port, g.root, request.Size)
			if err != nil {
				return fmt.Errorf("read %s upload: %w", request.Operation, errors.Join(err, localErr))
			}
			if localErr != nil {
				err := writeFrame(port, frame{Operation: request.Operation, ExitCode: -1, Error: localErr.Error()}, nil)
				if err != nil {
					return fmt.Errorf("report %s upload failure: %w", request.Operation, err)
				}
				continue
			}
		} else if request.Operation == "load" {
			archive, err = receiveArchive(port, g.root, request.Size)
			if err != nil {
				return err
			}
		} else if request.Size != 0 {
			return fmt.Errorf("unexpected request body for %q", request.Operation)
		}
		// スナップショットも別の goroutine で作って送り、その間に cancel を読む。
		if request.Operation == "run" || request.Operation == "verify" || request.Operation == "import" || request.Operation == "snapshot" {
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
		if result, err = g.importHost(ctx, archive); err == nil {
			refused, staged := encodeRefused(result.Refused), encodeRefused(result.Staged)
			response.Size = int64(len(refused) + len(staged) + len(result.Patch))
			body = io.MultiReader(bytes.NewReader(refused), bytes.NewReader(staged), bytes.NewReader(result.Patch))
			response.PatchOmitted = result.PatchOmitted
		}
		response.Unrestored = errors.Is(err, gitjob.ErrImportNotRestored)
	case "run", "verify":
		var output []byte
		if request.Operation == "verify" {
			output, response.ExitCode, err = g.verify(ctx, archive, request.Command)
		} else {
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
// プロセスは止めておく。
func (g *guest) importHost(ctx context.Context, archive string) (gitjob.ImportResult, error) {
	if g.baseline == "" {
		return gitjob.ImportResult{}, errors.New("load a repository snapshot before importing host changes")
	}
	resume, writing, err := g.pause(ctx)
	if err != nil {
		return gitjob.ImportResult{}, err
	}
	defer resume()
	// 最初のスナップショットの前なら、公開するパスの集合を、取り込む前の基準から
	// 作っておく。取り込んだ後に作れなくなっても、状態を変えずに済む。
	initial := g.published
	if initial == nil {
		if initial, err = gitjob.BaselinePaths(ctx, g.checkout, g.baseline, g.log); err != nil {
			return gitjob.ImportResult{}, err
		}
	}
	result, err := gitjob.ImportHostChanges(ctx, g.checkout, g.baseline, archive, gitjob.ImportOptions{Writing: writing, PatchLimit: maxPatch}, g.log)
	if err != nil {
		return result, err
	}
	g.baseline = result.Baseline
	// 受領済みの一覧がまだなければ、スナップショットは基準のコミットから一覧を
	// 作る。新しい基準には書き込んだパスが入っている。一覧があれば、無視対象でも
	// 取り込んだ .gitignore のために無視対象になった VM のファイルは、まだホストへ
	// 反映していないかもしれない。共有済みのファイルと同じく送り続ける。
	if len(result.NewlyIgnored) != 0 {
		g.published = append(slices.Clip(initial), result.NewlyIgnored...)
	}
	// 次のスナップショットに入るよう、書き込んだパスを足す。
	// 削除したパスは、共有済みの一覧から外す。後でコマンドが同じ名前の無視対象の
	// ファイルを作っても、共有していたものとして送らない。
	if g.published != nil {
		removed := make(map[string]bool, len(result.Removed))
		for _, name := range result.Removed {
			removed[name] = true
		}
		known := make(map[string]bool, len(g.published))
		kept := make([]string, 0, len(g.published))
		for _, name := range g.published {
			if !removed[name] && !known[name] {
				known[name] = true
				kept = append(kept, name)
			}
		}
		g.published = kept
		for _, name := range result.Imported {
			if !known[name] {
				known[name] = true
				g.published = append(g.published, name)
			}
		}
	}
	return result, nil
}

// pause は、コマンドが残したプロセスを一時停止する。止める手段がなければ何もしない。
func (g *guest) pause(ctx context.Context) (resume func(), writing func(fs.FileInfo) bool, err error) {
	if g.processes.pause == nil {
		return func() {}, nil, nil
	}
	resume, writing, err = g.processes.pause(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("pause command processes: %w", err)
	}
	return resume, writing, nil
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
// 再開しない。開いているファイルを調べられないプロセスがあれば、再開して
// エラーを返す。ワーカーだけが VM の中で使う。
func pauseOwnProcesses(ctx context.Context) (resume func(), writing func(fs.FileInfo) bool, err error) {
	if os.Geteuid() == 0 {
		return nil, nil, errors.New("refusing to pause every process as root")
	}
	initial, err := ownProcessStates()
	if err != nil {
		return nil, nil, err
	}
	// SIGSTOP を送った後に見たプロセスは、止まったのを確かめていなくても、再開の
	// 対象にする。割り込めない待ちの間は、止まるのが遅れる。
	var states map[int]byte
	seen := make(map[int]bool)
	observe := func() error {
		current, err := ownProcessStates()
		if err != nil {
			return err
		}
		states = current
		for pid := range current {
			seen[pid] = true
		}
		return nil
	}
	resume = func() {
		for _, pid := range resumeTargets(initial, seen) {
			_ = syscall.Kill(pid, syscall.SIGCONT)
		}
	}
	fail := func(err error) (func(), func(fs.FileInfo) bool, error) {
		_ = observe()
		resume()
		return nil, nil, err
	}
	deadline := time.Now().Add(stopProcessesTimeout)
	for {
		// Linux の kill(-1) は、呼び出したプロセス自身と init には送らない。
		if err := syscall.Kill(-1, syscall.SIGSTOP); err != nil && !errors.Is(err, syscall.ESRCH) {
			return fail(fmt.Errorf("pause command processes: %w", err))
		}
		if err := observe(); err != nil {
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
		if err := ctx.Err(); err != nil {
			return fail(err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	open := make(map[[2]uint64]bool)
	for pid, state := range states {
		if state == 'Z' || state == 'X' {
			continue
		}
		if err := writableFiles(pid, open); err != nil {
			name, _ := os.ReadFile(fmt.Sprintf("/proc/%d/comm", pid))
			return fail(fmt.Errorf("inspect files open in process %d (%s): %w", pid, bytes.TrimSpace(name), err))
		}
	}
	return resume, func(info fs.FileInfo) bool {
		st, ok := info.Sys().(*syscall.Stat_t)
		return ok && open[[2]uint64{uint64(st.Dev), st.Ino}]
	}, nil
}

// resumeTargets は、一時停止の後に再開するプロセスを返す。SIGSTOP を送った後に
// 見たプロセスのうち、送る前から止まっていたもの（エージェントが止めたものなど）
// を除く。
func resumeTargets(initial map[int]byte, seen map[int]bool) []int {
	var pids []int
	for pid := range seen {
		if !stoppedState(initial[pid]) {
			pids = append(pids, pid)
		}
	}
	slices.Sort(pids)
	return pids
}

func stoppedState(state byte) bool {
	return state == 'T' || state == 't'
}

// writableFiles は、プロセス pid が書き込み用に開いている通常ファイルを、
// デバイスと inode の組で open に加える。gpg-agent などは自分をダンプ不可にして、
// 開いているファイルを隠す。そうしたプロセスがあれば、書き込み中のファイルが
// ないとは言えないので、エラーを返す。
func writableFiles(pid int, open map[[2]uint64]bool) error {
	// 最初のスレッドだけが終わったプロセスの /proc/PID/fd は読めないので、生きて
	// いるスレッドから調べる。
	thread, _ := liveThread(pid)
	if thread == "" {
		return nil // 調べている間に終わった
	}
	dir := thread + "/fd"
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil // 調べている間に終わった
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		info, err := os.ReadFile(thread + "/fdinfo/" + entry.Name())
		if errors.Is(err, fs.ErrNotExist) {
			continue // 調べている間に閉じた
		}
		if err != nil {
			return err
		}
		flags, ok := fdFlags(info)
		if !ok {
			return fmt.Errorf("read the flags of file descriptor %s", entry.Name())
		}
		if flags&syscall.O_ACCMODE == syscall.O_RDONLY {
			continue
		}
		file, err := os.Stat(filepath.Join(dir, entry.Name()))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !file.Mode().IsRegular() {
			continue
		}
		if st, ok := file.Sys().(*syscall.Stat_t); ok {
			open[[2]uint64{uint64(st.Dev), st.Ino}] = true
		}
	}
	// 記述子を閉じても、書き込み用の共有のメモリ割り当ては残る。
	maps, err := os.ReadFile(thread + "/smaps")
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, key := range sharedWritableMappings(maps) {
		open[key] = true
	}
	return nil
}

// sharedWritableMappings は、/proc/PID/smaps のうち、ファイルへ書き込める共有の
// 割り当てのファイルを、デバイスと inode の組で返す。今は読み取りだけの割り当て
// も、書き込み用に開いたファイルなら mprotect で書き込めるようにできるので、
// 今の権限ではなく VmFlags の sh（書き込み用に開いたファイルの共有の割り当て）と
// mw（書き込めるようにできる）で判断する。
func sharedWritableMappings(smaps []byte) [][2]uint64 {
	var keys [][2]uint64
	var current [2]uint64
	mapped := false
	for _, line := range strings.Split(string(smaps), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if fields[0] == "VmFlags:" {
			if mapped && slices.Contains(fields[1:], "sh") && slices.Contains(fields[1:], "mw") {
				keys = append(keys, current)
			}
			mapped = false
			continue
		}
		if strings.HasSuffix(fields[0], ":") {
			continue // Size: などの行
		}
		// 割り当ての行。アドレス、権限、オフセット、デバイス（16 進の主:副）、
		// inode、パス名。
		mapped = false
		if len(fields) < 5 {
			continue
		}
		major, minor, ok := strings.Cut(fields[3], ":")
		if !ok {
			continue
		}
		ma, err1 := strconv.ParseUint(major, 16, 32)
		mi, err2 := strconv.ParseUint(minor, 16, 32)
		ino, err3 := strconv.ParseUint(fields[4], 10, 64)
		if err1 != nil || err2 != nil || err3 != nil || ino == 0 {
			continue
		}
		current, mapped = [2]uint64{makeDev(ma, mi), ino}, true
	}
	return keys
}

// makeDev は、stat の st_dev と同じ形にデバイス番号を組み立てる。
func makeDev(major, minor uint64) uint64 {
	return (major&0xfffff000)<<32 | (major&0xfff)<<8 | (minor&0xffffff00)<<12 | minor&0xff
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

// ownProcessStates は、このプロセスのほかに、ワーカーがシグナルを送れる（実ユーザー
// か保存ユーザーがワーカーの実効ユーザーと同じ）プロセスの状態を返す。
// /proc/PID/status から読むので、ダンプ不可にしたプロセスも含む。
func ownProcessStates() (map[int]byte, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	self, uid := os.Getpid(), strconv.Itoa(os.Geteuid())
	states := make(map[int]byte)
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid == self {
			continue
		}
		status, err := os.ReadFile("/proc/" + entry.Name() + "/status")
		if err != nil {
			continue // 調べている間に消えた
		}
		if state, ok := processState(status, uid); ok {
			// 最初のスレッドだけが終わったプロセスもゾンビに見える。ほかの
			// スレッドが生きていれば、その状態にする。
			if state == 'Z' {
				if thread, live := liveThread(pid); thread != "" {
					state = live
				}
			}
			states[pid] = state
		}
	}
	return states, nil
}

// liveThread は、プロセス pid の終わっていないスレッドの /proc のディレクトリと状態を
// 返す。止まっていないスレッドがあれば、それを選ぶ。なければ dir は空。
func liveThread(pid int) (dir string, state byte) {
	tasks := fmt.Sprintf("/proc/%d/task", pid)
	entries, err := os.ReadDir(tasks)
	if err != nil {
		return "", 0
	}
	for _, entry := range entries {
		status, err := os.ReadFile(filepath.Join(tasks, entry.Name(), "status"))
		if err != nil {
			continue
		}
		current, _ := processState(status, "")
		if current == 0 || current == 'Z' || current == 'X' {
			continue
		}
		dir, state = filepath.Join(tasks, entry.Name()), current
		if !stoppedState(state) {
			break
		}
	}
	return dir, state
}

// processState は、/proc/PID/status から、プロセスの状態を読む。実ユーザーも
// 保存ユーザーも uid でなければ、ok は false。
func processState(status []byte, uid string) (state byte, ok bool) {
	var own bool
	for _, line := range strings.Split(string(status), "\n") {
		if value, found := strings.CutPrefix(line, "State:"); found {
			if value = strings.TrimSpace(value); value != "" {
				state = value[0]
			}
		} else if value, found := strings.CutPrefix(line, "Uid:"); found {
			// 実、実効、保存、ファイルシステムの順。
			if ids := strings.Fields(value); len(ids) == 4 {
				own = ids[0] == uid || ids[2] == uid
			}
		}
	}
	return state, own && state != 0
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
