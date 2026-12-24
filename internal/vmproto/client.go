package vmproto

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const commandCancelGrace = 4 * time.Second

// ErrConnectionBroken は、ゲストとの通信がもう使えないことを表す。終了時の
// スナップショットやパッチの取得にも使えない。
var ErrConnectionBroken = errors.New("guest connection lost")

// Client は、1 つのゲストのワーカーと要求を順にやり取りする。
type Client struct {
	conn   net.Conn
	gate   chan struct{}
	ready  bool
	broken error
	// unsynced は、最後のコマンドの編集をゲストがディスクに書き出したと
	// 確かめられていないことを表す。
	unsynced atomic.Bool
}

type Result struct {
	Output   string
	ExitCode int
}

func NewClient(conn net.Conn) *Client {
	return &Client{conn: conn, gate: make(chan struct{}, 1)}
}

func (c *Client) Ready(ctx context.Context) error {
	return c.useConn(ctx, func() error {
		if c.ready {
			return nil
		}
		return c.withDeadline(ctx, func() error {
			f, err := readFrame(c.conn)
			if err != nil {
				return fmt.Errorf("wait for guest worker: %w", err)
			}
			if f.Operation != "ready" || f.Version != protocolVersion || f.Size != 0 {
				return fmt.Errorf("unexpected guest worker greeting (operation %q, version %d)", f.Operation, f.Version)
			}
			c.ready = true
			return nil
		})
	})
}

func (c *Client) Load(ctx context.Context, archivePath, flake string) error {
	if len(flake) > 4096 {
		return errors.New("development shell reference exceeds 4096 bytes")
	}
	file, size, err := openArchive(archivePath)
	if err != nil {
		return err
	}
	defer file.Close()
	_, err = c.exchange(ctx, frame{Operation: "load", Size: size, Flake: flake}, file, io.Discard, 0, nil)
	return err
}

func openArchive(path string) (*os.File, int64, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, 0, fmt.Errorf("open repository snapshot: %w", err)
	}
	info, err := file.Stat()
	if err == nil && (!info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > maxArchive) {
		err = fmt.Errorf("repository snapshot must be a regular file between 1 and %d bytes", maxArchive)
	}
	if err != nil {
		file.Close()
		return nil, 0, err
	}
	return file, info.Size(), nil
}

func (c *Client) Run(ctx context.Context, command string) (Result, error) {
	return c.command(ctx, frame{Operation: "run", Command: command}, nil)
}

// ImportResult は、手元の変更を VM に取り込んだ結果。
type ImportResult struct {
	// Refused は、アーカイブの項目と同じ順で、VM 側も変えていたなどの理由で
	// 書き込まなかった項目を示す。
	Refused []bool
	// Staged は、Refused のうち、VM でステージした変更があるために書き込まな
	// かった項目を示す。
	Staged []bool
	// Patch は、取り込む前の VM の版から、取り込んだ手元の版への差分。
	Patch []byte
	// PatchOmitted は、差分が大きすぎて受け取らなかったことを表す。
	PatchOmitted bool
}

// ErrImportNotRestored は、取り込みに失敗した後、ゲストが書き換えた VM の版を
// 元に戻せなかったことを表す。戻せなかった版は VM のディスクにだけ残る。
var ErrImportNotRestored = errors.New("the VM could not restore the files it changed during the import")

// Import は、gitjob の PrepareImport が作ったアーカイブを、ゲストの作業ツリーに
// 書き込ませる。entries はアーカイブの項目の数。ゲストは、取り込んだ版を終了時の
// パッチの基準に足す。応答の本文は、項目ごとに 1 ビットで書き込まなかったかを
// 示す列、同じ形でステージした変更のために書き込まなかったかを示す列、その後の
// 差分。アーカイブは検証と同じくチャンクで送るので、ctx が
// 終わったら転送や取り込みを中断し、ゲストが取り込みを終えるか元に戻すのを
// 猶予の間だけ待つ。
func (c *Client) Import(ctx context.Context, archivePath string, entries int) (ImportResult, error) {
	if entries <= 0 {
		return ImportResult{}, errors.New("import archive has no entries")
	}
	file, size, err := openArchive(archivePath)
	if err != nil {
		return ImportResult{}, err
	}
	defer file.Close()
	refusedSize := (entries + 7) / 8
	var body bytes.Buffer
	response, err := c.exchange(ctx, frame{Operation: "import", Size: size}, file, &body, 2*int64(refusedSize)+maxPatch, nil)
	if err != nil {
		if response.Unrestored {
			err = errors.Join(ErrImportNotRestored, err)
		}
		return ImportResult{}, err
	}
	data := body.Bytes()
	if len(data) < 2*refusedSize {
		return ImportResult{}, fmt.Errorf("guest import response has %d bytes, fewer than the %d-byte lists of refused entries", len(data), 2*refusedSize)
	}
	result := ImportResult{
		Refused:      decodeRefused(data[:refusedSize], entries),
		Staged:       decodeRefused(data[refusedSize:2*refusedSize], entries),
		PatchOmitted: response.PatchOmitted,
	}
	if len(data) > 2*refusedSize {
		result.Patch = data[2*refusedSize:]
	}
	return result, nil
}

func encodeRefused(refused []bool) []byte {
	bits := make([]byte, (len(refused)+7)/8)
	for i, r := range refused {
		if r {
			bits[i/8] |= 1 << (i % 8)
		}
	}
	return bits
}

func decodeRefused(bits []byte, entries int) []bool {
	refused := make([]bool, entries)
	for i := range refused {
		refused[i] = bits[i/8]&(1<<(i%8)) != 0
	}
	return refused
}

// Quiesce は、ゲストに、コマンドが残したプロセスを止めさせてから、作業ツリーを
// ディスクに書き出させる。終了時の成果物を取る前に呼び、この後はゲストで
// コマンドを動かさないこと。stopped は、プロセスを止めきれたか。synced は、
// その後に作業ツリーをディスクに書き出せたと確かめられたか。
func (c *Client) Quiesce(ctx context.Context) (stopped, synced bool, err error) {
	response, err := c.exchange(ctx, frame{Operation: "quiesce"}, nil, io.Discard, 0, nil)
	if err != nil {
		return false, false, err
	}
	return !response.Running, !response.Unsynced, nil
}

// EditsOnDisk は、最後のコマンドの編集をゲストがディスクに書き出したと確かめられたか
// を返す。コマンドを実行する前は true。VM を止めるとゲストのページキャッシュは
// 失われるので、残した VM のディスクにその編集がないかもしれないことを伝えるのに使う。
func (c *Client) EditsOnDisk() bool {
	return !c.unsynced.Load()
}

// Verify は、渡された作業ツリーの使い捨てのチェックアウトでコマンドを実行する。
func (c *Client) Verify(ctx context.Context, hostArchive, command string) (Result, error) {
	file, size, err := openArchive(hostArchive)
	if err != nil {
		return Result{ExitCode: -1}, err
	}
	defer file.Close()
	return c.command(ctx, frame{Operation: "verify", Size: size, Command: command}, file)
}

func (c *Client) command(ctx context.Context, request frame, body io.Reader) (Result, error) {
	if len(request.Command) == 0 || len(request.Command) > maxCommand {
		return Result{ExitCode: -1}, fmt.Errorf("command must contain between 1 and %d bytes", maxCommand)
	}
	var output bytes.Buffer
	f, err := c.exchange(ctx, request, body, &output, maxOutput, nil)
	code := f.ExitCode
	if err != nil && f.Operation == "" {
		code = -1
	}
	return Result{Output: output.String(), ExitCode: code}, errors.Join(ctx.Err(), err)
}

// Snapshot は、どの経路でも出力先を閉じる。閉じるのに成功したことも受領の
// 条件で、受領によって、送ったパスがゲストの一覧に確定する。出力先が ctx の
// 終わりまで止まっていたら、Snapshot は待たずに戻り、止まった書き込みと close は
// 後ろで終わる。
func (c *Client) Snapshot(ctx context.Context, w io.WriteCloser) error {
	_, err := c.exchange(ctx, frame{Operation: "snapshot"}, nil, w, maxArchive, w.Close)
	return err
}

func (c *Client) Patch(ctx context.Context, w io.Writer) error {
	_, err := c.exchange(ctx, frame{Operation: "patch"}, nil, w, maxPatch, nil)
	return err
}

func (c *Client) exchange(ctx context.Context, request frame, body io.Reader, w io.Writer, limit int64, closeSnapshot func() error) (response frame, err error) {
	// スナップショットの出力先への保存は別の goroutine で行う。出力先が止まっても、
	// 取り消しや期限で保存を打ち切り、残りの本文を読み捨てて接続をそろえる。
	// 本文を受け取る前に終わっても、出力先を閉じ終えるのは期限付きで待つ。
	var save *snapshotSave
	saveDone := false
	if closeSnapshot != nil {
		save = startSnapshotSave(ctx, w, closeSnapshot)
		defer func() {
			if !saveDone {
				err = errors.Join(err, save.discard())
			}
		}()
	}
	if err := c.Ready(ctx); err != nil {
		return frame{}, err
	}
	var sourceErr error
	sink := drainingWriter{dst: w}
	err = c.useConn(ctx, func() error {
		if deadline, ok := ctx.Deadline(); ok {
			remaining := time.Until(deadline)
			// 期限を過ぎたコマンドをワーカーが終わらせ、応答するための時間を残す。
			if remaining > 3*time.Second {
				remaining -= 3 * time.Second
			}
			request.TimeoutMillis = max(1, remaining.Milliseconds())
		}
		send := func() error {
			if err := writeFrame(c.conn, request, body); err != nil {
				return fmt.Errorf("send %s to guest: %w", request.Operation, err)
			}
			return nil
		}
		receive := func() error {
			f, err := readFrame(c.conn)
			if err != nil {
				return fmt.Errorf("read guest %s response: %w", request.Operation, err)
			}
			if f.Operation != request.Operation {
				return fmt.Errorf("received guest %q response for %q", f.Operation, request.Operation)
			}
			if err := readBody(c.conn, &sink, f.Size, limit); err != nil {
				return fmt.Errorf("read guest %s response body: %w", request.Operation, err)
			}
			response = f
			return nil
		}
		if request.Operation == "verify" || request.Operation == "import" {
			// 取り消されたら、送信中のチャンクを送り終えてから中断の印を送る。
			// 猶予を過ぎても書き込めなければ、接続の故障とする。
			err := c.commandIO(ctx, func() error {
				return c.conn.SetWriteDeadline(time.Now().Add(commandCancelGrace))
			}, func() error {
				if err := writeHeader(c.conn, request); err != nil {
					return err
				}
				var wireErr error
				sourceErr, wireErr = sendChunks(ctx, c.conn, body, request.Size)
				return wireErr
			})
			if err != nil {
				return fmt.Errorf("send verification snapshot: %w", err)
			}
			return c.finishRun(ctx, receive)
		}
		if request.Operation == "run" {
			// 応答で確かめるまで、コマンドの編集がゲストのディスクにあるとは言えない。
			c.unsynced.Store(true)
			if err := c.sendRequest(ctx, send); err != nil {
				return err
			}
			if err := c.finishRun(ctx, receive); err != nil {
				return err
			}
			c.unsynced.Store(response.Unsynced)
			return nil
		}
		if save == nil {
			return c.withDeadline(ctx, func() error {
				if err := send(); err != nil {
					return err
				}
				return receive()
			})
		}
		if err := c.sendRequest(ctx, send); err != nil {
			return err
		}
		// スナップショットの本文はチャンクで届く。中断されたらワーカーに cancel を
		// 送る。ワーカーは送信中のチャンクの後に中断の印を送るので、本文の大きさに
		// よらず、猶予の間に接続をそろえたまま受信を終えられる。
		var localErr error
		err := c.finishRun(ctx, func() error {
			f, err := readFrame(c.conn)
			if err != nil {
				return fmt.Errorf("read guest snapshot response: %w", err)
			}
			if f.Operation != request.Operation {
				return fmt.Errorf("received guest %q response for %q", f.Operation, request.Operation)
			}
			if f.Error == "" && (f.Size <= 0 || f.Size > limit) {
				return fmt.Errorf("guest snapshot size %d is outside 1 to %d bytes", f.Size, limit)
			}
			if f.Error != "" && f.Size != 0 {
				return errors.New("guest snapshot error response has a body")
			}
			if f.Size != 0 {
				var wireErr error
				localErr, wireErr = readChunks(c.conn, save, f.Size)
				if wireErr != nil {
					return fmt.Errorf("read guest snapshot: %w", wireErr)
				}
			}
			response = f
			return nil
		})
		if err != nil {
			// 接続が壊れた。保存の完了は待たずに打ち切り、すぐに接続を手放す。
			// 出力先は、止まっていなければその後に閉じる。
			save.cancel()
			saveDone = true
			return err
		}
		saveErr := save.finish()
		saveDone = true
		if response.Error != "" {
			// 保存の失敗は、接続の失敗とは分けて返す。
			sink.err = saveErr
			return nil
		}
		sink.err = errors.Join(localErr, saveErr, ctx.Err())
		// 応答は読み切った。短い受領には専用の期限を設け、取り消された呼び出し側でも
		// 受領を断り、後でやり直せるようにする。
		if err := c.conn.SetWriteDeadline(time.Now().Add(commandCancelGrace)); err != nil {
			return err
		}
		return writeFrame(c.conn, frame{Operation: "snapshot-receipt", Accepted: sink.err == nil}, nil)
	})
	if err == nil && response.Error != "" {
		err = fmt.Errorf("guest %s: %s", request.Operation, response.Error)
		if request.Operation == "snapshot" || request.Operation == "import" {
			// 作成中や取り込み中に中断されると、本文のないエラー応答が返る。接続は
			// 使えるままなので、呼び出し側が中断を見分けられるように ctx.Err() も返す。
			err = errors.Join(err, ctx.Err())
		}
	}
	return response, errors.Join(sourceErr, sink.err, err)
}

func (c *Client) useConn(ctx context.Context, operation func() error) error {
	select {
	case c.gate <- struct{}{}:
		defer func() { <-c.gate }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.broken != nil {
		return c.broken
	}
	err := operation()
	if err != nil {
		if ctx.Err() != nil {
			err = errors.Join(ctx.Err(), err)
		}
		// 失敗した転送は、フレームの一部しか読んでいないかもしれない。
		c.broken = errors.Join(ErrConnectionBroken, err)
		_ = c.conn.Close()
		return c.broken
	}
	return err
}

// sendRequest は、短い要求フレームを送る。送っている途中で中断されても、猶予の
// 間に送り終えれば接続はそろったままなので、続けて cancel を送れる。猶予の間に
// 送り終えられなければ、接続を壊れたものとして扱う。
func (c *Client) sendRequest(ctx context.Context, send func() error) error {
	return c.commandIO(ctx, func() error {
		return c.conn.SetWriteDeadline(time.Now().Add(commandCancelGrace))
	}, send)
}

func (c *Client) withDeadline(ctx context.Context, operation func() error) error {
	deadline, _ := ctx.Deadline()
	return c.boundedIO(ctx, deadline, func() error {
		return c.conn.SetDeadline(time.Now())
	}, operation)
}

func (c *Client) finishRun(ctx context.Context, receive func() error) error {
	// 呼び出し側が取り消しても、コマンドの応答は読み切る。やり取りを終えれば、
	// 接続はパッチの取得に使える。
	return c.commandIO(ctx, func() error {
		if err := c.conn.SetDeadline(time.Now().Add(commandCancelGrace)); err != nil {
			return err
		}
		if err := writeFrame(c.conn, frame{Operation: "cancel"}, nil); err != nil {
			return fmt.Errorf("cancel guest command: %w", err)
		}
		return nil
	}, receive)
}

func (c *Client) commandIO(ctx context.Context, interrupt, operation func() error) error {
	deadline, ok := ctx.Deadline()
	if ok {
		deadline = deadline.Add(commandCancelGrace)
	}
	return c.boundedIO(ctx, deadline, interrupt, operation)
}

func (c *Client) boundedIO(ctx context.Context, deadline time.Time, interrupt, operation func() error) error {
	if err := c.conn.SetDeadline(deadline); err != nil {
		return fmt.Errorf("set guest connection deadline: %w", err)
	}
	done := make(chan error, 1)
	stop := context.AfterFunc(ctx, func() {
		err := interrupt()
		if err != nil {
			_ = c.conn.Close()
		}
		done <- err
	})
	err := operation()
	if !stop() {
		err = errors.Join(err, <-done)
	}
	return err
}

// errSaveStopped は、要求が取り消されるか期限を過ぎて、スナップショットの保存を
// 打ち切ったことを表す。
var errSaveStopped = errors.New("snapshot was not saved before the request ended")

// snapshotSave は、受け取ったスナップショットを別の goroutine で出力先に書き、
// 閉じる。出力先への書き込みや close が止まっても、接続からの読み取りは
// 要求の取り消しか期限までしか待たない。
type snapshotSave struct {
	pr      *io.PipeReader
	pw      *io.PipeWriter
	done    chan saveResult
	stopped chan struct{}
	once    sync.Once
	stop    func() bool
}

// saveResult は、出力先への書き込みと close の結果。
type saveResult struct{ copy, close error }

func startSnapshotSave(ctx context.Context, w io.Writer, closeDest func() error) *snapshotSave {
	pr, pw := io.Pipe()
	s := &snapshotSave{pr: pr, pw: pw, done: make(chan saveResult, 1), stopped: make(chan struct{})}
	go func() {
		_, err := io.Copy(w, pr)
		// 書き込みに失敗したら、受信側の Write もすぐに失敗させる。
		pr.CloseWithError(err)
		select {
		case <-s.stopped:
			// 打ち切った読み口から読んだ失敗は、打ち切りとして伝える。
			if errors.Is(err, io.ErrClosedPipe) {
				err = errSaveStopped
			}
		default:
		}
		s.done <- saveResult{copy: err, close: closeDest()}
	}()
	s.stop = context.AfterFunc(ctx, s.abandon)
	return s
}

// saveStallTimeout は、出力先が本文を受け取らないまま待つ時間の上限。過ぎたら
// 保存を打ち切り、残りの本文は読み捨てる。接続は読み続けるので、出力先が
// 止まっても VM の切断を検出でき、ほかの操作を待たせ続けない。
var saveStallTimeout = 30 * time.Second

// Write は、保存する goroutine が受け取るまで、saveStallTimeout を上限に待つ。
// 保存を打ち切った後や、出力先への書き込みが失敗した後は、すぐにエラーを返す。
func (s *snapshotSave) Write(data []byte) (int, error) {
	stall := time.AfterFunc(saveStallTimeout, s.abandon)
	defer stall.Stop()
	return s.pw.Write(data)
}

func (s *snapshotSave) abandon() {
	s.once.Do(func() {
		close(s.stopped)
		s.pr.CloseWithError(errSaveStopped)
	})
}

// cancel は、保存を打ち切り、完了を待たない。止まっていない出力先は、
// その後に閉じられる。
func (s *snapshotSave) cancel() {
	s.stop()
	s.abandon()
	s.pw.Close()
}

// saveCloseGrace は、保存を打ち切った後に、出力先を閉じ終えるのを待つ時間。
// 出力先が止まっていなければ、打ち切るとすぐに閉じ終わる。
const saveCloseGrace = time.Second

// finish は、本文の終わりを伝え、書き込みと close の完了を待つ。要求が取り消されるか
// 期限を過ぎたら、または saveStallTimeout の間に終わらなければ、保存を打ち切る。
// その後は出力先を閉じ終えるのを saveCloseGrace だけ待ち、終わらなければ
// errSaveStopped を返す。
func (s *snapshotSave) finish() error {
	defer s.stop()
	s.pw.Close()
	stall := time.NewTimer(saveStallTimeout)
	defer stall.Stop()
	select {
	case r := <-s.done:
		return errors.Join(r.copy, r.close)
	case <-s.stopped:
	case <-stall.C:
		s.abandon()
	}
	timer := time.NewTimer(saveCloseGrace)
	defer timer.Stop()
	select {
	case r := <-s.done:
		return errors.Join(r.copy, r.close)
	case <-timer.C:
		return errSaveStopped
	}
}

// discard は、本文を渡さずに出力先を閉じる。出力先を閉じ終えるのを
// saveCloseGrace だけ待ち、終わらなければ errSaveStopped を返す。何も書いて
// いないので、close の結果だけを返す。
func (s *snapshotSave) discard() error {
	defer s.stop()
	s.pw.Close()
	timer := time.NewTimer(saveCloseGrace)
	defer timer.Stop()
	select {
	case r := <-s.done:
		return r.close
	case <-timer.C:
		return errSaveStopped
	}
}
