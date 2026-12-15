package vmproto

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"time"
)

// 検証の要求とスナップショットの応答のヘッダーは、符号化前のアーカイブの総量を
// 示す。各チャンクの先頭には 4 バイトの長さがあり、0 は転送の中断を表し、
// 総量に達すると転送が終わる。どちらの場合も、次のバイトから通常のフレームが
// 始まる。後続のツールが同じ接続を使えるよう、手元のエラーと接続の故障を分けて
// 返す。
func sendChunks(ctx context.Context, w io.Writer, src io.Reader, remaining int64) (sourceErr, wireErr error) {
	buf := make([]byte, 4+chunkSize)
	for remaining > 0 {
		chunk := buf[4 : 4+min(remaining, chunkSize)]
		if sourceErr = ctx.Err(); sourceErr == nil {
			sourceErr = readChunk(ctx, src, chunk)
		}
		if sourceErr != nil {
			return sourceErr, binary.Write(w, binary.BigEndian, uint32(0))
		}
		binary.BigEndian.PutUint32(buf, uint32(len(chunk)))
		if _, err := io.Copy(w, bytes.NewReader(buf[:4+len(chunk)])); err != nil {
			return nil, err
		}
		remaining -= int64(len(chunk))
	}
	return nil, nil
}

// readChunk は、src から chunk を満たす。読み取りが止まっても、ctx が終われば
// 戻り、呼び出し側が中断の印を送れるようにする。その場合、読み取りは後ろで続き、
// chunk に書き込むので、呼び出し側は chunk を使い回さずに戻ること。
func readChunk(ctx context.Context, src io.Reader, chunk []byte) error {
	done := make(chan error, 1)
	go func() {
		_, err := io.ReadFull(src, chunk)
		done <- err
	}()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func readChunks(r io.Reader, dst io.Writer, remaining int64) (localErr, wireErr error) {
	buf := make([]byte, chunkSize)
	sink := drainingWriter{dst: dst}
	for remaining > 0 {
		var n uint32
		if err := binary.Read(r, binary.BigEndian, &n); err != nil {
			return sink.err, err
		}
		if n == 0 {
			return errors.Join(sink.err, errors.New("transfer aborted")), nil
		}
		if n > chunkSize || int64(n) > remaining {
			return sink.err, fmt.Errorf("invalid verification chunk size %d", n)
		}
		if _, err := io.ReadFull(r, buf[:n]); err != nil {
			return sink.err, err
		}
		_, _ = sink.Write(buf[:n]) // 保存の失敗は、読み終えた後に sink.err で返す。
		remaining -= int64(n)
	}
	return sink.err, nil
}

func receiveVerifyArchive(r io.Reader, dir string, size int64) (path string, localErr, wireErr error) {
	if size <= 0 || size > maxArchive {
		return "", nil, fmt.Errorf("invalid verification snapshot size %d", size)
	}
	file, err := os.CreateTemp(dir, "upload-")
	if err != nil {
		// ホストの次の要求の位置がずれないよう、宣言されたチャンクを読み切る。
		localErr, wireErr = readChunks(r, io.Discard, size)
		return "", errors.Join(err, localErr), wireErr
	}
	localErr, wireErr = saveChunks(r, file, size)
	localErr = errors.Join(localErr, file.Close())
	if localErr != nil || wireErr != nil {
		return "", errors.Join(localErr, os.Remove(file.Name())), wireErr
	}
	return file.Name(), nil, nil
}

// saveChunks は、宣言されたチャンクを読み切り、dst に保存する。保存が止まっても、
// 残りのチャンクと中断の印を読み続けられるよう、保存は別の goroutine に任せる。
// dst は閉じない。
func saveChunks(r io.Reader, dst io.Writer, size int64) (localErr, wireErr error) {
	saving := newBackgroundWriter(dst, uploadSaveTimeout)
	localErr, wireErr = readChunks(r, saving, size)
	if localErr == nil && wireErr == nil {
		// 検証に使うのは、書き込みと保存の完了を確かめたアーカイブだけ。
		return saving.Close(), nil
	}
	// 中断や失敗した転送のアーカイブは使わないので、止まった保存の完了を待たずに
	// 応答し、ホストの猶予の間に同じ接続で次の要求を受け付ける。
	saving.Abandon()
	return localErr, wireErr
}

// uploadSaveTimeout は、ゲストが受け取ったチャンクの保存が進まないまま待つ時間の
// 上限。過ぎたら保存を打ち切り、残りのチャンクは読み捨てる。
var uploadSaveTimeout = 30 * time.Second

var errUploadSaveStalled = errors.New("saving the verification snapshot stalled")

// backgroundWriter は、書き込みを別の goroutine で行う。dst への書き込みが止まって
// も、Write と Close は timeout を上限に戻る。打ち切った後も dst への書き込みは
// 後ろで続くことがあるので、呼び出し側はその結果を使わないこと。
type backgroundWriter struct {
	dst     io.Writer
	timeout time.Duration
	queue   chan []byte
	free    chan []byte
	done    chan struct{}
	err     error // 書き込む goroutine が done を閉じる前に設定する
	failed  error // Write と Close を呼ぶ側だけが使う
}

func newBackgroundWriter(dst io.Writer, timeout time.Duration) *backgroundWriter {
	// 2 つのバッファを交互に使い、保存している間に次のチャンクを受け取る。
	w := &backgroundWriter{dst: dst, timeout: timeout, queue: make(chan []byte, 2), free: make(chan []byte, 2), done: make(chan struct{})}
	w.free <- make([]byte, chunkSize)
	w.free <- make([]byte, chunkSize)
	go w.run()
	return w
}

func (w *backgroundWriter) run() {
	defer close(w.done)
	for buf := range w.queue {
		if w.err == nil {
			var n int
			n, w.err = w.dst.Write(buf)
			if n != len(buf) && w.err == nil {
				w.err = io.ErrShortWrite
			}
		}
		w.free <- buf[:cap(buf)]
	}
}

// Write は data を写して保存を任せる。空いたバッファを timeout の間待っても
// 得られなければ、保存が止まったとして失敗を返し、以後の書き込みも失敗させる。
func (w *backgroundWriter) Write(data []byte) (int, error) {
	written := 0
	for written < len(data) {
		if w.failed != nil {
			return written, w.failed
		}
		timer := time.NewTimer(w.timeout)
		select {
		case buf := <-w.free:
			n := copy(buf, data[written:])
			w.queue <- buf[:n]
			written += n
		case <-timer.C:
			w.failed = errUploadSaveStalled
		}
		timer.Stop()
	}
	return written, nil
}

// Abandon は、任せた保存の完了を待たずに、それ以上の書き込みを受け付けなくする。
// 保存はその後も後ろで続くことがある。Close の代わりに呼ぶ。dst は閉じない。
func (w *backgroundWriter) Abandon() {
	close(w.queue)
}

// Close は、任せた保存が終わるのを timeout を上限に待ち、保存の結果を返す。
// dst は閉じない。
func (w *backgroundWriter) Close() error {
	close(w.queue)
	if w.failed != nil {
		return w.failed
	}
	timer := time.NewTimer(w.timeout)
	defer timer.Stop()
	select {
	case <-w.done:
		return w.err
	case <-timer.C:
		return errUploadSaveStalled
	}
}
