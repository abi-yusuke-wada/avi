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

// A verify request or snapshot response header declares the total unencoded
// archive size. Each chunk has a four-byte length; zero aborts the transfer,
// and reaching the total completes it. The next byte in either case begins a
// normal frame. Keep local errors separate from a broken wire so later tools
// can still use the connection.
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
		_, _ = sink.Write(buf[:n]) // sink.err reports a storage failure after draining.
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
		// Consume the declared chunks so the next host request stays aligned.
		localErr, wireErr = readChunks(r, io.Discard, size)
		return "", errors.Join(err, localErr), wireErr
	}
	// 保存が止まっても、残りのチャンクと中断の印を読み続けられるよう、保存は
	// 別の goroutine に任せる。
	saving := newBackgroundWriter(file, uploadSaveTimeout)
	localErr, wireErr = readChunks(r, saving, size)
	localErr = errors.Join(localErr, saving.Close(), file.Close())
	if localErr != nil || wireErr != nil {
		return "", errors.Join(localErr, os.Remove(file.Name())), wireErr
	}
	return file.Name(), nil, nil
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
