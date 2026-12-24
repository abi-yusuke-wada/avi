package vmproto

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"avi/internal/gitjob"
)

func TestSessionSelectsFlakeFromCommandCheckout(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	// 要求された flake を、コマンドのチェックアウトからの相対パスで表示する。
	if err := os.WriteFile(filepath.Join(dir, "nix"), []byte("#!/bin/sh\nprintf 'flake%s' \"${5#path:\"$PWD\"}\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	archive := func(name string, rootType byte) string {
		t.Helper()
		path := filepath.Join(dir, name+".tar")
		f, err := os.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		w := tar.NewWriter(f)
		for _, header := range []tar.Header{
			{Name: "dev/flake.nix", Typeflag: tar.TypeReg, Mode: 0600},
			{Name: "flake.nix", Typeflag: rootType, Mode: 0600},
		} {
			if header.Typeflag == 0 {
				continue
			}
			if header.Typeflag == tar.TypeSymlink {
				header.Linkname = "dev/flake.nix"
			}
			if err := w.WriteHeader(&header); err != nil {
				t.Fatal(err)
			}
		}
		if err := errors.Join(w.Close(), f.Close()); err != nil {
			t.Fatal(err)
		}
		return path
	}
	without, with := archive("no-root", 0), archive("with-root", tar.TypeReg)
	link := archive("link", tar.TypeSymlink)
	for _, tc := range []struct {
		name, start, verification, requested, liveOutput, verifyOutput string
	}{
		{"added root", without, with, "", "plain", "flake"},
		{"removed root", with, without, "", "flake", "plain"},
		{"symlink root", link, link, "", "plain", "plain"},
		{"explicit flake", without, with, "dev#tools", "flake/dev#tools", "flake/dev#tools"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			g := guest{root: root, checkout: filepath.Join(root, "checkout"), log: io.Discard}
			if err := g.load(ctx, tc.start, tc.requested); err != nil {
				t.Fatal(err)
			}
			output, code, err := g.run(ctx, g.checkout, "printf plain")
			if err != nil || code != 0 || string(output) != tc.liveOutput {
				t.Fatalf("run output %q, code %d, err %v", output, code, err)
			}
			output, code, err = g.verify(ctx, tc.verification, "printf plain")
			if err != nil || code != 0 || string(output) != tc.verifyOutput {
				t.Fatalf("verify output %q, code %d, err %v", output, code, err)
			}
		})
	}
}

func TestOpenArchiveRejectsFIFO(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fifo")
	if err := syscall.Mkfifo(path, 0600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		f, _, err := openArchive(path)
		if f != nil {
			f.Close()
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "regular file") {
			t.Fatalf("open FIFO: %v", err)
		}
	case <-time.After(2 * time.Second):
		// 回帰があっても止まった goroutine を残さないよう、読み手を起こす。
		f, err := os.OpenFile(path, os.O_RDWR|syscall.O_NONBLOCK, 0)
		if err == nil {
			f.Close()
		}
		t.Fatal("opening the FIFO waited for a writer")
	}
}

func TestGuestSession(t *testing.T) {
	t.Setenv("AVI_TEST_HOST_TOKEN", "dummy token")
	guestRoot := t.TempDir()
	t.Setenv("TMPDIR", guestRoot)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	snapshot := hostEditSnapshot(t, ctx)

	host, guest := net.Pipe()
	done := make(chan error, 1)
	go func() { done <- serve(ctx, guest, io.Discard) }()
	defer func() {
		host.Close()
		if err := <-done; err != nil {
			t.Errorf("serve guest: %v", err)
		}
		guest.Close()
	}()
	testConn := &interruptingConn{Conn: host}
	client := NewClient(testConn)
	if err := client.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Run(ctx, "true"); err == nil {
		t.Fatal("a command before opening the snapshot must fail")
	}
	if err := client.Load(ctx, snapshot, "../escape"); err == nil {
		t.Fatal("an out-of-workspace flake must fail")
	}
	if err := client.Load(ctx, snapshot, ""); err != nil {
		t.Fatal(err)
	}
	result, err := client.Run(ctx,
		"test -z \"$AVI_TEST_HOST_TOKEN\" || exit 19; cat code.txt; echo guest >> code.txt; exit 7")
	if err != nil || result.ExitCode != 7 || result.Output != "host edit\n" {
		t.Fatalf("result = %#v, error = %v", result, err)
	}

	for _, tc := range []struct {
		name, marker string
		// シェルはリダイレクト先を作ってから本文を書くため、本文まで待つ。
		content string
		start   func(context.Context) (Result, error)
	}{
		{"run", "checkout/command-started", "partial\n", func(ctx context.Context) (Result, error) {
			return client.Run(ctx, "echo partial > command-started && exec sleep 60")
		}},
		{"verify", "verify-*/checkout/verify-started", "", func(ctx context.Context) (Result, error) {
			return client.Verify(ctx, snapshot, "touch verify-started && exec sleep 60")
		}},
	} {
		t.Run("cancel "+tc.name, func(t *testing.T) {
			runCtx, stopRun := context.WithCancel(ctx)
			defer stopRun()
			runDone := make(chan error, 1)
			go func() {
				_, err := tc.start(runCtx)
				runDone <- err
			}()
			ticker := time.NewTicker(10 * time.Millisecond)
			defer ticker.Stop()
			for {
				matches, err := filepath.Glob(filepath.Join(guestRoot, "avi-worker-*", tc.marker))
				if err != nil {
					t.Fatal(err)
				}
				if len(matches) != 0 {
					if data, err := os.ReadFile(matches[0]); err == nil && string(data) == tc.content {
						break
					}
				}
				select {
				case err := <-runDone:
					t.Fatalf("command exited before cancellation: %v", err)
				case <-ctx.Done():
					t.Fatalf("waiting for command to start: %v", ctx.Err())
				case <-ticker.C:
				}
			}
			stopRun()
			if err := <-runDone; !errors.Is(err, context.Canceled) {
				t.Fatalf("guest command cancellation: %v", err)
			}
			if tc.name == "run" {
				var patch bytes.Buffer
				if err := client.Patch(ctx, &patch); err != nil || !strings.Contains(patch.String(), "+partial\n") {
					t.Fatalf("missing edit from canceled command: %s, %v", &patch, err)
				}
			}
		})
	}

	t.Run("cancel in the middle of a verify chunk", func(t *testing.T) {
		data, err := os.ReadFile(snapshot)
		if err != nil {
			t.Fatal(err)
		}
		padded := filepath.Join(t.TempDir(), "padded.tar")
		if err := os.WriteFile(padded, append(data, make([]byte, 2*chunkSize)...), 0600); err != nil {
			t.Fatal(err)
		}
		verifyCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		testConn.interrupt = cancel
		if _, err := client.Verify(verifyCtx, padded, "true"); !errors.Is(err, context.Canceled) || errors.Is(err, ErrConnectionBroken) {
			t.Fatalf("verify interrupted during upload: %v", err)
		}
		if testConn.interrupt != nil {
			t.Fatal("expected cancellation in a partially written verify chunk")
		}
	})
	t.Run("unavailable verification storage", func(t *testing.T) {
		roots, err := filepath.Glob(filepath.Join(guestRoot, "avi-worker-*"))
		if err != nil || len(roots) != 1 {
			t.Fatalf("guest roots: %v, %v", roots, err)
		}
		// この要求でだけ、アップロード先を作れないようにする。
		original := roots[0]
		moved := original + "-saved"
		if err := os.Rename(original, moved); err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := os.Rename(moved, original); err != nil {
				t.Fatal(err)
			}
		}()
		result, err := client.Verify(ctx, snapshot, "true")
		if err == nil || errors.Is(err, ErrConnectionBroken) || result.ExitCode != -1 || !strings.Contains(err.Error(), "guest verify") {
			t.Fatalf("verify without upload storage: %#v, %v", result, err)
		}
	})

	t.Run("snapshot manifest requires successful receipt", func(t *testing.T) {
		for _, mode := range []string{"write", "close", "cancel", "transfer", "success"} {
			name := "receipt-" + mode
			if r, err := client.Run(ctx, "touch "+name); err != nil || r.ExitCode != 0 {
				t.Fatalf("create new file: %#v, %v", r, err)
			}
			exportCtx, stop := context.WithCancel(ctx)
			var wantErr error
			dest := testSnapshotSink{Writer: io.Discard}
			if mode == "write" {
				dest.Writer, wantErr = fullDisk{}, syscall.ENOSPC
			}
			if mode == "close" {
				wantErr = syscall.ENOSPC
			}
			if mode == "cancel" {
				wantErr = context.Canceled
			}
			if mode == "transfer" {
				// 応答フレームの途中で中断しても、接続は残り受領は否認される。
				testConn.interruptRead, wantErr = stop, context.Canceled
			}
			closed := 0
			dest.close = func() error {
				closed++
				if mode == "cancel" {
					stop()
				}
				if mode == "close" {
					return syscall.ENOSPC
				}
				return nil
			}
			err := client.Snapshot(exportCtx, dest)
			stop()
			if !errors.Is(err, wantErr) || errors.Is(err, ErrConnectionBroken) || closed != 1 {
				t.Fatalf("%s receipt: %v, closed %d", mode, err, closed)
			}
			if testConn.interruptRead != nil {
				t.Fatalf("%s receipt: the snapshot response was not interrupted", mode)
			}
			if r, err := client.Run(ctx, "echo "+name+" >> .gitignore"); err != nil || r.ExitCode != 0 {
				t.Fatalf("ignore new file: %#v, %v", r, err)
			}
			_, found := guestSnapshotFiles(t, ctx, client)[name]
			if found != (mode == "success") {
				t.Fatalf("%s receipt: ignored file in next snapshot = %v", mode, found)
			}
		}
	})
	t.Run("cancel while sending a snapshot request", func(t *testing.T) {
		// 要求を送っている途中で中断されても、猶予の間に送り終えて接続を保つ。
		exportCtx, stop := context.WithCancel(ctx)
		defer stop()
		testConn.interruptWrite = func() {
			stop()
			time.Sleep(100 * time.Millisecond)
		}
		err := client.Snapshot(exportCtx, testSnapshotSink{Writer: io.Discard})
		if !errors.Is(err, context.Canceled) || errors.Is(err, ErrConnectionBroken) {
			t.Fatalf("snapshot canceled while sending the request: %v", err)
		}
		if r, err := client.Run(ctx, "true"); err != nil || r.ExitCode != 0 {
			t.Fatalf("connection after the canceled request: %#v, %v", r, err)
		}
	})
	t.Run("cancel while the guest creates a snapshot", func(t *testing.T) {
		// 作成中に中断されたワーカーは、本文のないエラー応答を返す。呼び出し側は
		// それを中断として見分けられ、接続はそのまま使える。
		exportCtx, stop := context.WithCancel(ctx)
		defer stop()
		// ワーカーは cancel を受け取るまで作成を終えない。
		snapshotStarting = func(ctx context.Context) { <-ctx.Done() }
		defer func() { snapshotStarting = func(context.Context) {} }()
		testConn.interruptSent = stop
		err := client.Snapshot(exportCtx, testSnapshotSink{Writer: io.Discard})
		if !errors.Is(err, context.Canceled) || errors.Is(err, ErrConnectionBroken) || !strings.Contains(err.Error(), "guest snapshot: ") {
			t.Fatalf("snapshot canceled during creation: %v", err)
		}
		if r, err := client.Run(ctx, "true"); err != nil || r.ExitCode != 0 {
			t.Fatalf("connection after the canceled snapshot: %#v, %v", r, err)
		}
	})
	t.Run("cancel a large snapshot transfer", func(t *testing.T) {
		// 中断したら、残りの本文を待たずに中断の印で受信を終え、接続を保つ。
		const size = 16 << 20
		if r, err := client.Run(ctx, fmt.Sprintf("head -c %d /dev/zero > large.bin", size)); err != nil || r.ExitCode != 0 {
			t.Fatalf("create large file: %#v, %v", r, err)
		}
		exportCtx, stop := context.WithCancel(ctx)
		defer stop()
		testConn.interruptRead = stop
		var received countingWriter
		err := client.Snapshot(exportCtx, testSnapshotSink{Writer: &received})
		if !errors.Is(err, context.Canceled) || errors.Is(err, ErrConnectionBroken) {
			t.Fatalf("canceled snapshot: %v", err)
		}
		if received >= size {
			t.Fatalf("canceled snapshot received %d bytes", received)
		}
		if r, err := client.Run(ctx, "rm large.bin"); err != nil || r.ExitCode != 0 {
			t.Fatalf("remove large file: %#v, %v", r, err)
		}
	})
	t.Run("patch output disk full", func(t *testing.T) {
		err := client.Patch(ctx, fullDisk{})
		if !errors.Is(err, syscall.ENOSPC) || errors.Is(err, ErrConnectionBroken) {
			t.Fatalf("unwritable result destination: %v", err)
		}
	})
	// ホストが成果物の空きを確保した後に、同じ編集を取り出せる。
	var patch bytes.Buffer
	if err := client.Patch(ctx, &patch); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(patch.String(), " host edit\n+guest\n") || strings.Contains(patch.String(), "+host edit") {
		t.Fatalf("patch should be based on the loaded snapshot, got:\n%s", patch.String())
	}

	t.Run("worktree snapshot and verification", func(t *testing.T) {
		// 最初のコマンドが追跡から外しても、基準のファイルは残る。
		result, err := client.Run(ctx, "git rm --cached code.txt && printf 'ignored.tmp\\ncode.txt\\n' > .gitignore && touch ignored.tmp && echo added > new.txt")
		if err != nil || result.ExitCode != 0 {
			t.Fatalf("add working files: %#v, %v", result, err)
		}
		files := guestSnapshotFiles(t, ctx, client)
		if files["code.txt"] != "host edit\nguest\n" || files["new.txt"] != "added\n" {
			t.Fatalf("snapshot missed working changes: %v", files)
		}
		if _, ok := files["ignored.tmp"]; ok {
			t.Fatal("snapshot included an ignored artifact")
		}

		// 無視の規則で、公開済みのファイルを削除扱いにはできない。実際に削除した
		// 後は、未追跡のファイルに戻り、通常の無視の規則が当てはまる。
		for _, step := range []struct {
			command string
			present bool
		}{
			{"echo new.txt >> .gitignore", true},
			{"rm new.txt", false},
			{"echo generated > new.txt", false},
		} {
			result, err := client.Run(ctx, step.command)
			if err != nil || result.ExitCode != 0 {
				t.Fatalf("run %q: %#v, %v", step.command, result, err)
			}
			_, present := guestSnapshotFiles(t, ctx, client)["new.txt"]
			if present != step.present {
				t.Fatalf("new.txt present after %q = %t; want %t", step.command, present, step.present)
			}
		}

		check := "cat code.txt && touch verification-only && exit 9"
		result, err = client.Verify(ctx, snapshot, check)
		if err != nil || result.ExitCode != 9 || result.Output != "host edit\n" {
			t.Fatalf("verify did not return results from the supplied checkout: %#v, %v", result, err)
		}
		result, err = client.Run(ctx, "test ! -e verification-only && cat code.txt")
		if err != nil || result.ExitCode != 0 || result.Output != files["code.txt"] {
			t.Fatalf("verification changed session worktree: %#v, %v", result, err)
		}
		matches, err := filepath.Glob(filepath.Join(guestRoot, "avi-worker-*", "verify-*"))
		if err != nil || len(matches) != 0 {
			t.Fatalf("verification checkout left behind: %v, %v", matches, err)
		}
	})
}

// 検証のアップロードは、ワーカーがチャンクの一部を受け取った後に1回中断する。
// 応答の受信は、フレームの一部を読んだ後に1回中断する。interruptSent は、
// スナップショットの要求を送り終えたところで1回中断する。interruptWrite は、
// 次の書き込みの前に1回呼ぶ。
type interruptingConn struct {
	net.Conn
	interrupt      context.CancelFunc
	interruptRead  context.CancelFunc
	interruptSent  context.CancelFunc
	interruptWrite func()
}

func (c *interruptingConn) Read(data []byte) (int, error) {
	n, err := c.Conn.Read(data)
	if n > 0 && c.interruptRead != nil {
		c.interruptRead()
		c.interruptRead = nil
	}
	return n, err
}

func (c *interruptingConn) Write(data []byte) (int, error) {
	if c.interruptWrite != nil {
		interrupt := c.interruptWrite
		c.interruptWrite = nil
		interrupt()
	}
	if c.interruptSent != nil && bytes.HasPrefix(data, []byte(`{"operation":"snapshot"`)) {
		interrupt := c.interruptSent
		c.interruptSent = nil
		defer interrupt()
	}
	if len(data) != 4+chunkSize || c.interrupt == nil {
		return c.Conn.Write(data)
	}
	n, err := c.Conn.Write(data[:len(data)/2])
	if err != nil {
		return n, err
	}
	c.interrupt()
	c.interrupt = nil
	m, err := c.Conn.Write(data[n:])
	return n + m, err
}

type countingWriter int64

func (w *countingWriter) Write(data []byte) (int, error) {
	*w += countingWriter(len(data))
	return len(data), nil
}

type fullDisk struct{}

func (fullDisk) Write([]byte) (int, error) { return 0, syscall.ENOSPC }

type testSnapshotSink struct {
	io.Writer
	close func() error
}

func (s testSnapshotSink) Close() error {
	if s.close != nil {
		return s.close()
	}
	return nil
}

func TestVerificationDiskFailureDrainsRemainingChunks(t *testing.T) {
	content := bytes.Repeat([]byte("x"), 2*chunkSize+7)
	var stream bytes.Buffer
	sourceErr, wireErr := sendChunks(context.Background(), &stream, bytes.NewReader(content), int64(len(content)))
	if err := errors.Join(sourceErr, wireErr); err != nil {
		t.Fatal(err)
	}
	if err := writeFrame(&stream, frame{Operation: "patch"}, nil); err != nil {
		t.Fatal(err)
	}
	localErr, wireErr := readChunks(&stream, fullDisk{}, int64(len(content)))
	if !errors.Is(localErr, syscall.ENOSPC) || wireErr != nil {
		t.Fatalf("local error = %v, transport error = %v", localErr, wireErr)
	}
	if request, err := readFrame(&stream); err != nil || request.Operation != "patch" {
		t.Fatalf("next request after disk failure = %#v, %v", request, err)
	}
}

// stallingReader は、first を返した後、release が閉じられるまで読み取りを止める。
// 止まったら stalled を閉じる。
type stallingReader struct {
	first   []byte
	stalled chan struct{}
	release chan struct{}
	once    sync.Once
}

func (r *stallingReader) Read(data []byte) (int, error) {
	if len(r.first) > 0 {
		n := copy(data, r.first)
		r.first = r.first[n:]
		return n, nil
	}
	r.once.Do(func() { close(r.stalled) })
	<-r.release
	return 0, io.EOF
}

// 送るアーカイブの読み取りが止まっても、取り消せば中断の印を送って戻る。
// 受け取る側は、次の要求を同じ接続で読める。
func TestSendChunksAbortsWhileSourceStalls(t *testing.T) {
	size := int64(2*chunkSize + 7)
	src := &stallingReader{first: bytes.Repeat([]byte("x"), chunkSize), stalled: make(chan struct{}), release: make(chan struct{})}
	defer close(src.release)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var stream bytes.Buffer
	type result struct{ sourceErr, wireErr error }
	done := make(chan result, 1)
	go func() {
		sourceErr, wireErr := sendChunks(ctx, &stream, src, size)
		done <- result{sourceErr, wireErr}
	}()
	select {
	case <-src.stalled:
	case <-time.After(5 * time.Second):
		t.Fatal("the source was never read past the first chunk")
	}
	cancel()
	var sent result
	select {
	case sent = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("sendChunks kept waiting for the stalled source")
	}
	if !errors.Is(sent.sourceErr, context.Canceled) || sent.wireErr != nil {
		t.Fatalf("source error = %v, transport error = %v", sent.sourceErr, sent.wireErr)
	}
	if err := writeFrame(&stream, frame{Operation: "patch"}, nil); err != nil {
		t.Fatal(err)
	}
	localErr, wireErr := readChunks(&stream, io.Discard, size)
	if localErr == nil || wireErr != nil {
		t.Fatalf("local error = %v, transport error = %v", localErr, wireErr)
	}
	if request, err := readFrame(&stream); err != nil || request.Operation != "patch" {
		t.Fatalf("next request after the abort = %#v, %v", request, err)
	}
}

// ゲストでの保存が止まっても、残りのチャンクを読み捨てて検証の失敗とし、次の
// 要求を同じ接続で読める。保存の止まりは、チャンクを渡すときにも、最後に保存の
// 完了を待つときにも見つける。
func TestVerificationUploadDrainsAfterStalledSave(t *testing.T) {
	for _, chunks := range []int{1, 4} {
		t.Run(fmt.Sprintf("%d chunks", chunks), func(t *testing.T) {
			content := bytes.Repeat([]byte("x"), chunks*chunkSize)
			var stream bytes.Buffer
			sourceErr, wireErr := sendChunks(context.Background(), &stream, bytes.NewReader(content), int64(len(content)))
			if err := errors.Join(sourceErr, wireErr); err != nil {
				t.Fatal(err)
			}
			if err := writeFrame(&stream, frame{Operation: "patch"}, nil); err != nil {
				t.Fatal(err)
			}
			sink := newStalledSink(false)
			defer close(sink.release)
			saving := newBackgroundWriter(sink, 50*time.Millisecond)
			done := make(chan error, 1)
			go func() {
				localErr, wireErr := readChunks(&stream, saving, int64(len(content)))
				if wireErr != nil {
					done <- fmt.Errorf("transport error: %w", wireErr)
					return
				}
				done <- errors.Join(localErr, saving.Close())
			}()
			select {
			case err := <-done:
				if !errors.Is(err, errUploadSaveStalled) {
					t.Fatalf("stalled save: %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the upload kept waiting for the stalled save")
			}
			if request, err := readFrame(&stream); err != nil || request.Operation != "patch" {
				t.Fatalf("next request after the stalled save = %#v, %v", request, err)
			}
		})
	}
}

// 中断の印を読み切ったら、ゲストは止まった保存の完了を待たずに検証の失敗とし、
// ホストの猶予の間に、次の要求を同じ接続で読める。
func TestVerificationUploadAbortDoesNotWaitForStalledSave(t *testing.T) {
	original := uploadSaveTimeout
	uploadSaveTimeout = time.Minute
	t.Cleanup(func() { uploadSaveTimeout = original })
	size := int64(2 * chunkSize)
	ctx, cancel := context.WithCancel(context.Background())
	src := &stallingReader{first: bytes.Repeat([]byte("x"), chunkSize), stalled: make(chan struct{}), release: make(chan struct{})}
	defer close(src.release)
	go func() {
		<-src.stalled
		cancel()
	}()
	var stream bytes.Buffer
	if sourceErr, wireErr := sendChunks(ctx, &stream, src, size); !errors.Is(sourceErr, context.Canceled) || wireErr != nil {
		t.Fatalf("source error = %v, transport error = %v", sourceErr, wireErr)
	}
	if err := writeFrame(&stream, frame{Operation: "patch"}, nil); err != nil {
		t.Fatal(err)
	}
	sink := newStalledSink(false)
	defer close(sink.release)
	done := make(chan error, 1)
	go func() {
		localErr, wireErr := saveChunks(&stream, sink, size)
		if wireErr != nil {
			done <- fmt.Errorf("transport error: %w", wireErr)
			return
		}
		done <- localErr
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "transfer aborted") {
			t.Fatalf("aborted upload: %v", err)
		}
	case <-time.After(commandCancelGrace):
		t.Fatal("the aborted upload waited for the stalled save")
	}
	if request, err := readFrame(&stream); err != nil || request.Operation != "patch" {
		t.Fatalf("next request after the aborted upload = %#v, %v", request, err)
	}
}

// 検証が残した読み取り専用のディレクトリには、所有者の権限を足す。シンボリック
// リンクの先と、ワーカーが所有しないディレクトリは変えない。
func TestMakeDirsWritable(t *testing.T) {
	dir := t.TempDir()
	outside := t.TempDir()
	for _, name := range []string{"ro/sub", "other"} {
		if err := os.MkdirAll(filepath.Join(dir, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "ro", "sub", "file"), []byte("x"), 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "ro", "link")); err != nil {
		t.Fatal(err)
	}
	otherOwned := os.Getuid() == 0 && os.Chown(filepath.Join(dir, "other"), 12345, 12345) == nil
	modes := map[string]os.FileMode{"ro/sub": 0o500, "ro": 0o555, "other": 0o555}
	for _, name := range []string{"ro/sub", "ro", "other"} {
		if err := os.Chmod(filepath.Join(dir, name), modes[name]); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(outside, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, name := range []string{filepath.Join(dir, "ro"), filepath.Join(dir, "ro", "sub"), filepath.Join(dir, "other"), outside} {
			os.Chmod(name, 0o755)
		}
	})
	if err := makeDirsWritable(dir); err != nil {
		t.Fatal(err)
	}
	want := map[string]os.FileMode{"ro": 0o755, "ro/sub": 0o700, "other": 0o755}
	if otherOwned {
		want["other"] = 0o555
	}
	for name, mode := range want {
		info, err := os.Lstat(filepath.Join(dir, name))
		if err != nil || info.Mode().Perm() != mode {
			t.Errorf("%s: mode %v, want %v (%v)", name, info.Mode().Perm(), mode, err)
		}
	}
	if info, err := os.Stat(outside); err != nil || info.Mode().Perm() != 0o555 {
		t.Errorf("followed a symlink out of the verification directory: %v, %v", info.Mode().Perm(), err)
	}
}

// 中身のある読み取り専用のディレクトリが残っても、検証用のディレクトリを消せる。
func TestRemoveVerifyDirRemovesReadOnlyDirectories(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root removes read-only directories without changing them")
	}
	dir := filepath.Join(t.TempDir(), "verify")
	if err := os.MkdirAll(filepath.Join(dir, "cache", "module"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cache", "module", "go.mod"), []byte("module m\n"), 0o444); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"cache/module", "cache"} {
		if err := os.Chmod(filepath.Join(dir, name), 0o555); err != nil {
			t.Fatal(err)
		}
	}
	if err := removeVerifyDir(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("verification directory remains: %v", err)
	}
}

func TestWorkerKeepsCheckoutOnBrokenVerifyUpload(t *testing.T) {
	root := t.TempDir()
	t.Setenv("TMPDIR", root)
	var requests, archive bytes.Buffer
	if err := tar.NewWriter(&archive).Close(); err != nil {
		t.Fatal(err)
	}
	if err := writeFrame(&requests, frame{Operation: "load", Size: int64(archive.Len())}, &archive); err != nil {
		t.Fatal(err)
	}
	if err := writeFrame(&requests, frame{Operation: "run", Command: "echo edited > note"}, nil); err != nil {
		t.Fatal(err)
	}
	if err := writeHeader(&requests, frame{Operation: "verify", Size: 123, Command: "true"}); err != nil {
		t.Fatal(err)
	}
	requests.WriteByte(0) // チャンクのヘッダーの最初の 1 バイトだけがゲストに届いた。
	port := struct {
		io.ReadCloser
		io.Writer
	}{io.NopCloser(&requests), io.Discard}
	var log bytes.Buffer
	if err := serve(context.Background(), port, &log); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("broken upload returned %v", err)
	}
	notes, err := filepath.Glob(filepath.Join(root, "avi-worker-*", "checkout", "note"))
	if err != nil || len(notes) != 1 || !strings.Contains(log.String(), filepath.Dir(notes[0])) {
		t.Fatalf("retained checkout = %v, error = %v, log = %s", notes, err, &log)
	}
	if content, err := os.ReadFile(notes[0]); err != nil || string(content) != "edited\n" {
		t.Fatalf("retained edit = %q, %v", content, err)
	}
}

func TestWorkerKeepsCheckoutOnBrokenSnapshotTransfer(t *testing.T) {
	root := t.TempDir()
	t.Setenv("TMPDIR", root)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	archive := filepath.Join(t.TempDir(), "empty.tar")
	f, err := os.Create(archive)
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(tar.NewWriter(f).Close(), f.Close()); err != nil {
		t.Fatal(err)
	}
	host, guest := net.Pipe()
	defer host.Close()
	var log bytes.Buffer
	done := make(chan error, 1)
	go func() { done <- serve(ctx, guest, &log) }()
	conn := &interruptingConn{Conn: host}
	client := NewClient(conn)
	if err := client.Load(ctx, archive, ""); err != nil {
		t.Fatal(err)
	}
	if r, err := client.Run(ctx, "echo edited > note"); err != nil || r.ExitCode != 0 {
		t.Fatalf("edit guest checkout: %#v, %v", r, err)
	}
	// スナップショットの応答を読み始めたところで接続が切れる。
	conn.interruptRead = func() { host.Close() }
	if err := client.Snapshot(ctx, testSnapshotSink{Writer: io.Discard}); !errors.Is(err, ErrConnectionBroken) {
		t.Fatalf("snapshot over a broken connection: %v", err)
	}
	if err := <-done; err == nil {
		t.Fatal("a broken snapshot transfer must fail the guest session")
	}
	notes, err := filepath.Glob(filepath.Join(root, "avi-worker-*", "checkout", "note"))
	if err != nil || len(notes) != 1 || !strings.Contains(log.String(), filepath.Dir(notes[0])) {
		t.Fatalf("retained checkout = %v, error = %v, log = %s", notes, err, &log)
	}
}

// hostEditSnapshot は、code.txt をコミットしたうえで、手元で編集したリポジトリの
// スナップショットを作る。
func hostEditSnapshot(t *testing.T, ctx context.Context) string {
	t.Helper()
	repo := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		cmd.Env = slices.DeleteFunc(cmd.Environ(), func(v string) bool { return strings.HasPrefix(v, "GIT_") })
		cmd.Env = append(cmd.Env, "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, output)
		}
	}
	git("init", "-q")
	if err := os.WriteFile(filepath.Join(repo, "code.txt"), []byte("committed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", "code.txt")
	git("-c", "user.name=Avi Test", "-c", "user.email=test@example.invalid", "commit", "-qm", "initial")
	if err := os.WriteFile(filepath.Join(repo, "code.txt"), []byte("host edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	snapshot := filepath.Join(t.TempDir(), "snapshot.tar")
	if err := gitjob.Snapshot(ctx, repo, snapshot, io.Discard); err != nil {
		t.Fatal(err)
	}
	return snapshot
}

// 受領済みのマニフェストがない最初のスナップショットでも、ロードした基準の
// ファイルは、追跡を外して無視対象にしただけでは消えない。
func TestFirstSnapshotKeepsBaselineFiles(t *testing.T) {
	t.Setenv("AVI_TEST_HOST_TOKEN", "dummy token")
	t.Setenv("TMPDIR", t.TempDir())
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	snapshot := hostEditSnapshot(t, ctx)
	host, guest := net.Pipe()
	done := make(chan error, 1)
	go func() { done <- serve(ctx, guest, io.Discard) }()
	defer func() {
		host.Close()
		if err := <-done; err != nil {
			t.Errorf("serve guest: %v", err)
		}
	}()
	client := NewClient(host)
	if err := client.Load(ctx, snapshot, ""); err != nil {
		t.Fatal(err)
	}
	if r, err := client.Run(ctx, "git rm -q --cached code.txt && echo code.txt > .gitignore"); err != nil || r.ExitCode != 0 {
		t.Fatalf("untrack and ignore the baseline file: %#v, %v", r, err)
	}
	if files := guestSnapshotFiles(t, ctx, client); files["code.txt"] != "host edit\n" {
		t.Fatalf("first snapshot dropped the baseline file: %v", files)
	}
}

// 接続が正常に閉じても、ロード済みのチェックアウトは残す。ホストは編集を回収
// できなかったとき VM のディスクを残すので、そこから取り出せるようにする。
func TestWorkerKeepsLoadedCheckoutWhenHostCloses(t *testing.T) {
	root := t.TempDir()
	t.Setenv("TMPDIR", root)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	host, guest := net.Pipe()
	// 途中で失敗しても、ワーカーが次の要求を待ち続けないよう接続を閉じる。
	defer host.Close()
	done := make(chan error, 1)
	go func() { done <- serve(ctx, guest, io.Discard) }()
	client := NewClient(host)
	if err := client.Load(ctx, hostEditSnapshot(t, ctx), ""); err != nil {
		t.Fatal(err)
	}
	if r, err := client.Run(ctx, "echo edited > note"); err != nil || r.ExitCode != 0 {
		t.Fatalf("edit guest checkout: %#v, %v", r, err)
	}
	host.Close()
	if err := <-done; err != nil {
		t.Fatalf("serve guest: %v", err)
	}
	notes, err := filepath.Glob(filepath.Join(root, "avi-worker-*", "checkout", "note"))
	if err != nil || len(notes) != 1 {
		t.Fatalf("loaded checkout after the host closed: %v, %v", notes, err)
	}
}

// ホストと共有したファイルは、後から VM で無視対象にして編集しても、回収用の
// パッチに入る。一度も共有していない無視ファイルは入らない。
func TestPatchKeepsSharedFilesLaterIgnored(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	snapshot := hostEditSnapshot(t, ctx)
	host, guest := net.Pipe()
	done := make(chan error, 1)
	go func() { done <- serve(ctx, guest, io.Discard) }()
	defer func() {
		host.Close()
		if err := <-done; err != nil {
			t.Errorf("serve guest: %v", err)
		}
	}()
	client := NewClient(host)
	if err := client.Load(ctx, snapshot, ""); err != nil {
		t.Fatal(err)
	}
	if r, err := client.Run(ctx, "echo one > shared.txt && echo private.log > .gitignore && echo secret > private.log"); err != nil || r.ExitCode != 0 {
		t.Fatalf("create files: %#v, %v", r, err)
	}
	if files := guestSnapshotFiles(t, ctx, client); files["shared.txt"] != "one\n" {
		t.Fatalf("shared file missing from the snapshot: %v", files)
	}
	if r, err := client.Run(ctx, "echo shared.txt >> .gitignore && echo two > shared.txt"); err != nil || r.ExitCode != 0 {
		t.Fatalf("ignore and edit the shared file: %#v, %v", r, err)
	}
	var patch bytes.Buffer
	if err := client.Patch(ctx, &patch); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(patch.String(), "b/shared.txt") || !strings.Contains(patch.String(), "+two") || strings.Contains(patch.String(), "b/private.log") {
		t.Fatalf("patch should keep the shared file and omit the private one, got:\n%s", patch.String())
	}
}

func guestSnapshotFiles(t *testing.T, ctx context.Context, client *Client) map[string]string {
	t.Helper()
	var exported bytes.Buffer
	if err := client.Snapshot(ctx, testSnapshotSink{Writer: &exported}); err != nil {
		t.Fatal(err)
	}
	reader := tar.NewReader(&exported)
	files := map[string]string{}
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		content, err := io.ReadAll(reader)
		if err != nil {
			t.Fatal(err)
		}
		files[header.Name] = string(content)
	}
	return files
}

func TestWorkerRejectsRegularFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dummy-device")
	if err := os.WriteFile(path, []byte("unchanged"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Worker(context.Background(), path, io.Discard); err == nil {
		t.Fatal("a regular file must not be opened as a worker port")
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != "unchanged" {
		t.Fatalf("worker modified regular file: %q, %v", data, err)
	}
}

func TestGuestTruncatedResponse(t *testing.T) {
	for _, testCase := range []struct {
		name string
		size int64
		body string
	}{
		{"oversized", maxOutput + 1, ""},
		{"truncated", 5, "part"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			host, guest := net.Pipe()
			defer host.Close()
			go func() {
				defer guest.Close()
				_ = writeFrame(guest, frame{Operation: "ready", Version: protocolVersion}, nil)
				_, _ = readFrame(guest)
				_ = writeFrame(guest, frame{Operation: "run", Size: testCase.size}, strings.NewReader(testCase.body))
			}()
			client := NewClient(host)
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if _, err := client.Run(ctx, "true"); err == nil {
				t.Fatal("malformed output must fail the exchange")
			}
			if err := client.Ready(ctx); !errors.Is(err, ErrConnectionBroken) {
				t.Fatal("a malformed exchange must close the connection")
			}
		})
	}
}

func TestCancelWaitingForGuest(t *testing.T) {
	host, guest := net.Pipe()
	defer guest.Close()
	defer host.Close()
	waiting := &waitForRead{Conn: host, started: make(chan struct{})}
	client := NewClient(waiting)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		<-waiting.started
		cancel()
	}()
	if err := client.Ready(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("waiting for readiness: got %v, want cancellation", err)
	}
}

type waitForRead struct {
	net.Conn
	once    sync.Once
	started chan struct{}
}

func (c *waitForRead) Read(data []byte) (int, error) {
	c.once.Do(func() { close(c.started) })
	return c.Conn.Read(data)
}

func TestSyncFilesystem(t *testing.T) {
	if err := syncFilesystem(t.TempDir()); err != nil {
		t.Fatalf("sync the checkout filesystem: %v", err)
	}
	if err := syncFilesystem(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("expected an error for a missing checkout")
	}
}

// VM のディスクを残す前の quiesce では、コマンドが残したプロセスを止めてから
// 作業ツリーを書き出す。止められなければ、書き出しを確かめられなかったと返す。
func TestQuiesceStopsProcessesBeforeSync(t *testing.T) {
	for _, stopFails := range []bool{false, true} {
		t.Run(fmt.Sprintf("stop fails %v", stopFails), func(t *testing.T) {
			t.Setenv("TMPDIR", t.TempDir())
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			snapshot := hostEditSnapshot(t, ctx)
			var stopped, syncedAfterStop atomic.Bool
			original := syncFilesystem
			syncFilesystem = func(dir string) error {
				if stopped.Load() {
					syncedAfterStop.Store(true)
				}
				return original(dir)
			}
			t.Cleanup(func() { syncFilesystem = original })
			stop := func() error {
				stopped.Store(true)
				if stopFails {
					return errors.New("a process did not stop")
				}
				return nil
			}
			host, guest := net.Pipe()
			done := make(chan error, 1)
			go func() { done <- serveGuest(ctx, guest, io.Discard, guestProcesses{stop: stop}) }()
			defer func() {
				host.Close()
				if err := <-done; err != nil {
					t.Errorf("serve guest: %v", err)
				}
			}()
			client := NewClient(host)
			if err := client.Load(ctx, snapshot, ""); err != nil {
				t.Fatal(err)
			}
			processesStopped, synced, err := client.Quiesce(ctx)
			if err != nil || processesStopped == stopFails || !synced || !syncedAfterStop.Load() {
				t.Fatalf("quiesce: processes stopped %v, synced %v, synced after stopping %v, %v", processesStopped, synced, syncedAfterStop.Load(), err)
			}
		})
	}
}

// ownProcesses は、このプロセス自身を含めない。子プロセスは、動いている間は
// 含め、ゾンビになったら含めない。同じユーザーのほかのプロセスの増減には
// よらずに確かめる。
func TestOwnProcesses(t *testing.T) {
	cmd := exec.Command("sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waited := false
	defer func() {
		if !waited {
			cmd.Process.Kill()
			cmd.Wait()
		}
	}()
	pids, err := ownProcesses()
	if err != nil || !slices.Contains(pids, cmd.Process.Pid) || slices.Contains(pids, os.Getpid()) {
		t.Fatalf("own processes %v (child %d, self %d): %v", pids, cmd.Process.Pid, os.Getpid(), err)
	}
	// 待たずにおくと、止めた子はゾンビとして残る。
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		pids, err := ownProcesses()
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(pids, cmd.Process.Pid) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("stopped child %d is still listed: %v", cmd.Process.Pid, pids)
		}
	}
	if _, err := os.Stat(fmt.Sprintf("/proc/%d", cmd.Process.Pid)); err != nil {
		t.Fatalf("the child was reaped before the check, so the zombie case was not exercised: %v", err)
	}
	cmd.Wait()
	waited = true
}

// ディスクへの書き出しが遅れても、コマンドの応答は期限までに返し、接続を保つ。
// 書き出しを確かめられなかったことはホストに伝える。
func TestRunRespondsBeforeSlowDiskSync(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	snapshot := hostEditSnapshot(t, ctx)
	release := make(chan struct{})
	original := syncFilesystem
	var calls atomic.Int32
	syncFilesystem = func(dir string) error {
		calls.Add(1)
		<-release
		return original(dir)
	}
	t.Cleanup(func() { syncFilesystem = original })
	host, guest := net.Pipe()
	done := make(chan error, 1)
	go func() { done <- serve(ctx, guest, io.Discard) }()
	defer func() {
		host.Close()
		if err := <-done; err != nil {
			t.Errorf("serve guest: %v", err)
		}
	}()
	client := NewClient(host)
	if err := client.Load(ctx, snapshot, ""); err != nil {
		t.Fatal(err)
	}
	if !client.EditsOnDisk() {
		t.Fatal("no command has run yet")
	}
	// ワーカーの持ち時間は、ホストの期限から3秒を引いた1秒。
	runCtx, stop := context.WithTimeout(ctx, 4*time.Second)
	result, err := client.Run(runCtx, "echo edited > note")
	stop()
	if err != nil || result.ExitCode != 0 {
		t.Fatalf("command with a slow disk: %#v, %v", result, err)
	}
	if client.EditsOnDisk() {
		t.Fatal("reported the command's edits on disk before the guest wrote them")
	}
	// 書き出しが止まったままなら、次のコマンドは新しい書き出しを始めず、
	// 前の書き出しで自分の編集を書き出したとも扱わない。
	runCtx, stop = context.WithTimeout(ctx, 4*time.Second)
	result, err = client.Run(runCtx, "echo again >> note")
	stop()
	if err != nil || result.ExitCode != 0 || client.EditsOnDisk() || calls.Load() != 1 {
		t.Fatalf("command behind a stalled disk write: %#v, %v, on disk %v, writes %d", result, err, client.EditsOnDisk(), calls.Load())
	}
	close(release)
	if r, err := client.Run(ctx, "cat note"); err != nil || r.Output != "edited\nagain\n" {
		t.Fatalf("next command on the same connection: %#v, %v", r, err)
	}
	if !client.EditsOnDisk() || calls.Load() != 2 {
		t.Fatalf("a completed disk write was not reported: on disk %v, writes %d", client.EditsOnDisk(), calls.Load())
	}
	// 待っている途中でコマンドの期限が切れても、猶予の間に終わった書き出しは
	// 確かめられたと伝える。ワーカーの持ち時間の1秒を0.3秒過ぎて終わる。
	syncFilesystem = func(dir string) error {
		time.Sleep(1300 * time.Millisecond)
		return original(dir)
	}
	runCtx, stop = context.WithTimeout(ctx, 4*time.Second)
	result, err = client.Run(runCtx, "echo late >> note")
	stop()
	if err != nil || result.ExitCode != 0 || !client.EditsOnDisk() {
		t.Fatalf("disk write finished within the grace period: %#v, %v, on disk %v", result, err, client.EditsOnDisk())
	}
}

// stalledSink は、release が閉じられるまで書き込み（stallClose なら close）を
// 止める出力先。止まったら entered を閉じる。
type stalledSink struct {
	release    chan struct{}
	entered    chan struct{}
	once       sync.Once
	stallClose bool
}

func newStalledSink(stallClose bool) *stalledSink {
	return &stalledSink{release: make(chan struct{}), entered: make(chan struct{}), stallClose: stallClose}
}

func (s *stalledSink) stall() {
	s.once.Do(func() { close(s.entered) })
	<-s.release
}

func (s *stalledSink) Write(data []byte) (int, error) {
	if !s.stallClose {
		s.stall()
	}
	return len(data), nil
}

func (s *stalledSink) Close() error {
	if s.stallClose {
		s.stall()
	}
	return nil
}

// waitStalled は、出力先が止まるまで待つ。止まらなければテストを失敗させる。
func (s *stalledSink) waitStalled(t *testing.T) {
	t.Helper()
	select {
	case <-s.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the destination was never written")
	}
}

// waitSnapshot は、Snapshot の結果を待つ。出力先を待ち続けていたら失敗させる。
func waitSnapshot(t *testing.T, result <-chan error) error {
	t.Helper()
	select {
	case err := <-result:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("snapshot kept waiting for the stalled destination")
		return nil
	}
}

// 出力先への保存が止まっても、スナップショットは取り消しか、出力先を待つ上限で
// 戻り、接続を保つ。保存を確かめられなかったスナップショットは受領しない。
func TestSnapshotStopsWaitingForStalledDestination(t *testing.T) {
	t.Run("canceled", func(t *testing.T) { testSnapshotStalledDestination(t, true) })
	t.Run("stall timeout", func(t *testing.T) {
		original := saveStallTimeout
		saveStallTimeout = 200 * time.Millisecond
		t.Cleanup(func() { saveStallTimeout = original })
		testSnapshotStalledDestination(t, false)
	})
}

func testSnapshotStalledDestination(t *testing.T, cancelSnapshot bool) {
	t.Setenv("TMPDIR", t.TempDir())
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	snapshot := hostEditSnapshot(t, ctx)
	host, guest := net.Pipe()
	done := make(chan error, 1)
	go func() { done <- serve(ctx, guest, io.Discard) }()
	defer func() {
		host.Close()
		if err := <-done; err != nil {
			t.Errorf("serve guest: %v", err)
		}
	}()
	client := NewClient(host)
	if err := client.Load(ctx, snapshot, ""); err != nil {
		t.Fatal(err)
	}
	if r, err := client.Run(ctx, "touch stalled-new"); err != nil || r.ExitCode != 0 {
		t.Fatalf("create new file: %#v, %v", r, err)
	}
	sink := newStalledSink(false)
	defer close(sink.release)
	snapshotCtx, stop := context.WithCancel(ctx)
	defer stop()
	result := make(chan error, 1)
	go func() { result <- client.Snapshot(snapshotCtx, sink) }()
	// 本文を書き始めて止まってから取り消すか、出力先を待つ上限まで待つ。
	sink.waitStalled(t)
	if cancelSnapshot {
		stop()
	}
	if err := waitSnapshot(t, result); err == nil || errors.Is(err, ErrConnectionBroken) {
		t.Fatalf("snapshot to a stalled destination: %v", err)
	}
	// 受領しなかったので、無視対象にした新しいファイルは次のスナップショットから消える。
	if r, err := client.Run(ctx, "echo stalled-new >> .gitignore"); err != nil || r.ExitCode != 0 {
		t.Fatalf("ignore new file: %#v, %v", r, err)
	}
	if _, found := guestSnapshotFiles(t, ctx, client)["stalled-new"]; found {
		t.Fatal("the guest committed a snapshot the host could not save")
	}
}

// 要求を送る前に取り消されたスナップショットも、出力先の close を待ち続けない。
func TestSnapshotDoesNotWaitForStalledCloseBeforeRequest(t *testing.T) {
	host, guest := net.Pipe()
	defer host.Close()
	defer guest.Close()
	sink := newStalledSink(true)
	defer close(sink.release)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	result := make(chan error, 1)
	go func() { result <- NewClient(host).Snapshot(ctx, sink) }()
	if err := waitSnapshot(t, result); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled snapshot: %v", err)
	}
}

// 出力先が止まって本文を渡せなくなっても、上限を過ぎたら接続を読み続け、
// VM の切断を検出して接続を手放す。
func TestSnapshotDetectsDisconnectBehindStalledDestination(t *testing.T) {
	original := saveStallTimeout
	saveStallTimeout = 200 * time.Millisecond
	t.Cleanup(func() { saveStallTimeout = original })
	host, guest := net.Pipe()
	defer host.Close()
	guestErr := make(chan error, 1)
	go func() {
		guestErr <- func() error {
			defer guest.Close()
			if err := writeFrame(guest, frame{Operation: "ready", Version: protocolVersion}, nil); err != nil {
				return err
			}
			if _, err := readFrame(guest); err != nil {
				return err
			}
			// 2つ目のチャンクは、止まった出力先の後ろで待つ。その後に切る。
			if err := writeHeader(guest, frame{Operation: "snapshot", Size: 64}); err != nil {
				return err
			}
			var chunk [4 + 16]byte
			chunk[3] = 16
			for range 2 {
				if _, err := guest.Write(chunk[:]); err != nil {
					return err
				}
			}
			return nil
		}()
	}()
	client := NewClient(host)
	sink := newStalledSink(false)
	defer close(sink.release)
	result := make(chan error, 1)
	go func() { result <- client.Snapshot(context.Background(), sink) }()
	sink.waitStalled(t)
	if err := waitSnapshot(t, result); !errors.Is(err, ErrConnectionBroken) {
		t.Fatalf("snapshot over a broken connection: %v", err)
	}
	if err := <-guestErr; err != nil {
		t.Fatalf("fake guest: %v", err)
	}
}

// 本文の受信中に接続が切れたら、止まった出力先への保存を待たずに接続を手放す。
func TestSnapshotReleasesBrokenConnectionWithoutWaitingForSave(t *testing.T) {
	host, guest := net.Pipe()
	defer host.Close()
	guestErr := make(chan error, 1)
	go func() {
		guestErr <- func() error {
			defer guest.Close()
			if err := writeFrame(guest, frame{Operation: "ready", Version: protocolVersion}, nil); err != nil {
				return err
			}
			if _, err := readFrame(guest); err != nil {
				return err
			}
			// 宣言した大きさの半分だけ送って切る。
			if err := writeHeader(guest, frame{Operation: "snapshot", Size: 32}); err != nil {
				return err
			}
			var chunk [4 + 16]byte
			chunk[3] = 16
			_, err := guest.Write(chunk[:])
			return err
		}()
	}()
	client := NewClient(host)
	sink := newStalledSink(false)
	defer close(sink.release)
	result := make(chan error, 1)
	go func() { result <- client.Snapshot(context.Background(), sink) }()
	sink.waitStalled(t)
	if err := waitSnapshot(t, result); !errors.Is(err, ErrConnectionBroken) {
		t.Fatalf("snapshot over a broken connection: %v", err)
	}
	if err := <-guestErr; err != nil {
		t.Fatalf("fake guest: %v", err)
	}
	// ほかの操作は、接続のゲートで待たずに失敗を受け取る。
	ready := make(chan error, 1)
	go func() { ready <- client.Ready(context.Background()) }()
	if err := waitSnapshot(t, ready); !errors.Is(err, ErrConnectionBroken) {
		t.Fatalf("operation after the broken snapshot: %v", err)
	}
}

// ホストが送った手元の変更を、ゲストは作業ツリーに書き込み、次のコマンドから
// 見えるようにする。取り込んだ差分は終了時のパッチに入れず、VM のコマンドの
// 変更だけを入れる。
func TestImportHostChangesBeforeCommand(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	repo := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		cmd.Env = slices.DeleteFunc(cmd.Environ(), func(v string) bool { return strings.HasPrefix(v, "GIT_") })
		cmd.Env = append(cmd.Env, "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, output)
		}
	}
	git("init", "-q")
	for name, content := range map[string]string{"code.txt": "base\n", "other.txt": "base\n", "locked.txt": "base\n"} {
		if err := os.WriteFile(filepath.Join(repo, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	snapshot := filepath.Join(t.TempDir(), "snapshot.tar")
	if err := gitjob.Snapshot(ctx, repo, snapshot, io.Discard); err != nil {
		t.Fatal(err)
	}
	mirror, err := gitjob.NewMirror(ctx, repo, snapshot, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	// 取り込みの間はプロセスを止める。locked.txt は、止めたプロセスが書き込み用に
	// 開いていることにする。
	var paused, resumed atomic.Int32
	pause := func(context.Context) (func(), func(fs.FileInfo) bool, error) {
		paused.Add(1)
		return func() { resumed.Add(1) }, func(info fs.FileInfo) bool {
			return filepath.Base(info.Name()) == "locked.txt"
		}, nil
	}
	host, guest := net.Pipe()
	done := make(chan error, 1)
	guestRoot := os.Getenv("TMPDIR")
	go func() { done <- serveGuest(ctx, guest, io.Discard, guestProcesses{pause: pause}) }()
	defer func() {
		host.Close()
		if err := <-done; err != nil {
			t.Errorf("serve guest: %v", err)
		}
	}()
	testConn := &interruptingConn{Conn: host}
	client := NewClient(testConn)
	if err := client.Load(ctx, snapshot, ""); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "other.txt"), []byte("host other\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	early, err := mirror.PrepareImport(ctx, t.TempDir())
	if err != nil || early == nil {
		t.Fatalf("prepare import: %v, %v", early, err)
	}
	defer early.Close()

	// ゲストが取り込むアーカイブを保存できなくても、接続は残る。
	roots, err := filepath.Glob(filepath.Join(guestRoot, "avi-worker-*"))
	if err != nil || len(roots) != 1 {
		t.Fatalf("guest roots: %v, %v", roots, err)
	}
	if err := os.Rename(roots[0], roots[0]+"-saved"); err != nil {
		t.Fatal(err)
	}
	_, err = client.Import(ctx, early.Archive, len(early.Changes))
	if err := os.Rename(roots[0]+"-saved", roots[0]); err != nil {
		t.Fatal(err)
	}
	if err == nil || errors.Is(err, ErrConnectionBroken) || !strings.Contains(err.Error(), "guest import") {
		t.Fatalf("import without upload storage: %v", err)
	}

	// 送る途中で取り消しても、接続は残り、何も取り込まない。チャンクの途中で
	// 取り消すよう、アーカイブの後ろを埋めて大きくする。
	data, err := os.ReadFile(early.Archive)
	if err != nil {
		t.Fatal(err)
	}
	padded := filepath.Join(t.TempDir(), "padded.tar")
	if err := os.WriteFile(padded, append(data, make([]byte, 2*chunkSize)...), 0o600); err != nil {
		t.Fatal(err)
	}
	importCtx, stopImport := context.WithCancel(ctx)
	testConn.interrupt = stopImport
	if _, err := client.Import(importCtx, padded, len(early.Changes)); !errors.Is(err, context.Canceled) || errors.Is(err, ErrConnectionBroken) {
		t.Fatalf("import interrupted during upload: %v", err)
	}
	stopImport()
	if testConn.interrupt != nil {
		t.Fatal("expected cancellation while sending the import")
	}
	if run, err := client.Run(ctx, "cat other.txt"); err != nil || run.Output != "base\n" {
		t.Fatalf("command after the interrupted import: %#v, %v", run, err)
	}
	paused.Store(0)
	resumed.Store(0)
	if err := os.WriteFile(filepath.Join(repo, "other.txt"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{"code.txt", "locked.txt"} {
		if err := os.WriteFile(filepath.Join(repo, name), []byte("host edit\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	imp, err := mirror.PrepareImport(ctx, t.TempDir())
	if err != nil || imp == nil || len(imp.Changes) != 2 || imp.Changes[1].Path != "locked.txt" {
		t.Fatalf("prepare import: %v, %v", imp, err)
	}
	defer imp.Close()
	result, err := client.Import(ctx, imp.Archive, len(imp.Changes))
	if err != nil || !slices.Equal(result.Refused, []bool{false, true}) || !strings.Contains(string(result.Patch), "+host edit\n") {
		t.Fatalf("import: refused %v, patch %q, %v", result.Refused, result.Patch, err)
	}
	if paused.Load() != 1 || resumed.Load() != 1 {
		t.Fatalf("paused %d times and resumed %d times", paused.Load(), resumed.Load())
	}
	run, err := client.Run(ctx, "cat code.txt && echo VM edit > other.txt")
	if err != nil || run.ExitCode != 0 || run.Output != "host edit\n" {
		t.Fatalf("command after import: %#v, %v", run, err)
	}
	var patch bytes.Buffer
	if err := client.Patch(ctx, &patch); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(patch.String(), "code.txt") || !strings.Contains(patch.String(), "+VM edit\n") {
		t.Fatalf("patch after import:\n%s", patch.String())
	}
}

// 拒否した項目は、ヘッダーではなく本文に 1 項目 1 ビットで入れる。
func TestRefusedEntriesRoundTrip(t *testing.T) {
	refused := make([]bool, 7000)
	for i := range refused {
		refused[i] = i%3 == 0
	}
	bits := encodeRefused(refused)
	if len(bits) != 875 || !slices.Equal(decodeRefused(bits, len(refused)), refused) {
		t.Fatalf("round trip of %d entries in %d bytes failed", len(refused), len(bits))
	}
}

// ダンプ不可で /proc/PID の所有者が root に見えるプロセスも、status のユーザーで
// 見分ける。シグナルを送れない、ほかのユーザーのプロセスは含めない。
func TestProcessState(t *testing.T) {
	for _, tc := range []struct {
		status string
		state  byte
		ok     bool
	}{
		{"Name:\tgpg-agent\nState:\tS (sleeping)\nUid:\t1000\t1000\t1000\t1000\n", 'S', true},
		{"State:\tT (stopped)\nUid:\t0\t0\t1000\t0\n", 'T', true},
		{"State:\tR (running)\nUid:\t0\t1000\t0\t1000\n", 'R', false},
		{"Uid:\t1000\t1000\t1000\t1000\n", 0, false},
	} {
		state, ok := processState([]byte(tc.status), "1000")
		if ok != tc.ok || (ok && state != tc.state) {
			t.Errorf("processState(%q) = %q, %v", tc.status, state, ok)
		}
	}
}

// init は、TestExitedLeader が起動したプロセスで、書き込み用のファイルを開いたまま
// 最初のスレッドだけを終わらせる。最初のスレッドで動くのは init の間だけ。
func init() {
	path := os.Getenv("AVI_TEST_EXITED_LEADER")
	if path == "" {
		return
	}
	runtime.LockOSThread()
	file, err := os.Create(path)
	if err != nil {
		panic(err)
	}
	go func() {
		io.Copy(io.Discard, os.Stdin)
		file.Close()
		os.Exit(0)
	}()
	syscall.Syscall(syscall.SYS_EXIT, 0, 0, 0)
}

// 最初のスレッドだけが終わり、ゾンビに見えるプロセスも、動いているものとして
// 扱い、書き込み用に開いているファイルを数える。
func TestExitedLeader(t *testing.T) {
	path := filepath.Join(t.TempDir(), "written")
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), "AVI_TEST_EXITED_LEADER="+path)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		stdin.Close()
		cmd.Process.Kill()
		cmd.Wait()
	}()
	pid := cmd.Process.Pid
	wait := func(what string, done func() bool) {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); !done(); time.Sleep(5 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s", what)
			}
		}
	}
	wait("the first thread to exit", func() bool {
		status, _ := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
		state, _ := processState(status, "")
		return state == 'Z'
	})
	state := func() byte {
		states, err := ownProcessStates()
		if err != nil {
			t.Fatal(err)
		}
		return states[pid]
	}
	if got := state(); got == 'Z' || got == 0 || stoppedState(got) {
		t.Fatalf("state of the running process: %q", got)
	}
	if err := syscall.Kill(pid, syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	wait("the process to stop", func() bool { return stoppedState(state()) })
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	st := info.Sys().(*syscall.Stat_t)
	open := make(map[[2]uint64]bool)
	if err := writableFiles(pid, open); err != nil || !open[[2]uint64{uint64(st.Dev), st.Ino}] {
		t.Fatalf("the open file is not counted: %v, %v", open, err)
	}
}

// 書き込み用に開いているファイルだけを数える。
func TestWritableFiles(t *testing.T) {
	dir := t.TempDir()
	written, err := os.Create(filepath.Join(dir, "written"))
	if err != nil {
		t.Fatal(err)
	}
	defer written.Close()
	if err := os.WriteFile(filepath.Join(dir, "read"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	read, err := os.Open(filepath.Join(dir, "read"))
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	open := make(map[[2]uint64]bool)
	if err := writableFiles(os.Getpid(), open); err != nil {
		t.Fatal(err)
	}
	key := func(f *os.File) [2]uint64 {
		info, err := f.Stat()
		if err != nil {
			t.Fatal(err)
		}
		st := info.Sys().(*syscall.Stat_t)
		return [2]uint64{uint64(st.Dev), st.Ino}
	}
	if !open[key(written)] || open[key(read)] {
		t.Fatalf("writable files: written %v, read %v", open[key(written)], open[key(read)])
	}

	// 記述子を閉じても、書き込み用に開いて共有で割り当てたファイルは数える。
	// 今は読み取りだけの割り当てでも、mprotect で書き込めるようにできる。
	mapped, err := os.Create(filepath.Join(dir, "mapped"))
	if err != nil {
		t.Fatal(err)
	}
	if err := mapped.Truncate(4096); err != nil {
		t.Fatal(err)
	}
	mappedKey := key(mapped)
	region, err := syscall.Mmap(int(mapped.Fd()), 0, 4096, syscall.PROT_READ, syscall.MAP_SHARED)
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.Munmap(region)
	mapped.Close()
	// 読み取り用に開いたファイルの共有の割り当ては、書き込めるようにできない。
	if err := os.WriteFile(filepath.Join(dir, "shared-read"), make([]byte, 4096), 0o600); err != nil {
		t.Fatal(err)
	}
	sharedRead, err := os.Open(filepath.Join(dir, "shared-read"))
	if err != nil {
		t.Fatal(err)
	}
	sharedReadKey := key(sharedRead)
	readRegion, err := syscall.Mmap(int(sharedRead.Fd()), 0, 4096, syscall.PROT_READ, syscall.MAP_SHARED)
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.Munmap(readRegion)
	sharedRead.Close()
	open = make(map[[2]uint64]bool)
	if err := writableFiles(os.Getpid(), open); err != nil {
		t.Fatal(err)
	}
	if !open[mappedKey] || open[sharedReadKey] {
		t.Fatalf("shared mappings: writable file %v, read-only file %v", open[mappedKey], open[sharedReadKey])
	}
}

// 手元で削除したファイルを VM で消したら、共有済みの一覧からも外す。後のコマンドが
// 同じ名前の無視対象のファイルを作っても、共有していたものとして送らない。
func TestImportedDeletionIsNoLongerShared(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	repo := t.TempDir()
	cmd := exec.Command("git", "init", "-q")
	cmd.Dir = repo
	cmd.Env = append(slices.DeleteFunc(cmd.Environ(), func(v string) bool { return strings.HasPrefix(v, "GIT_") }), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, output)
	}
	for _, name := range []string{"shared.txt", "code.txt"} {
		if err := os.WriteFile(filepath.Join(repo, name), []byte("base\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	snapshot := filepath.Join(t.TempDir(), "snapshot.tar")
	if err := gitjob.Snapshot(ctx, repo, snapshot, io.Discard); err != nil {
		t.Fatal(err)
	}
	mirror, err := gitjob.NewMirror(ctx, repo, snapshot, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	host, guest := net.Pipe()
	done := make(chan error, 1)
	go func() { done <- serve(ctx, guest, io.Discard) }()
	defer func() {
		host.Close()
		if err := <-done; err != nil {
			t.Errorf("serve guest: %v", err)
		}
	}()
	client := NewClient(host)
	if err := client.Load(ctx, snapshot, ""); err != nil {
		t.Fatal(err)
	}
	if files := guestSnapshotFiles(t, ctx, client); files["shared.txt"] != "base\n" {
		t.Fatalf("shared file missing from the snapshot: %v", files)
	}
	if err := os.Remove(filepath.Join(repo, "shared.txt")); err != nil {
		t.Fatal(err)
	}
	imp, err := mirror.PrepareImport(ctx, t.TempDir())
	if err != nil || imp == nil || len(imp.Changes) != 1 || imp.Changes[0].Change != "deleted" {
		t.Fatalf("prepare import: %v, %v", imp, err)
	}
	defer imp.Close()
	if result, err := client.Import(ctx, imp.Archive, len(imp.Changes)); err != nil || result.Refused[0] {
		t.Fatalf("import: %#v, %v", result, err)
	}
	if r, err := client.Run(ctx, "echo shared.txt > .gitignore && echo private > shared.txt"); err != nil || r.ExitCode != 0 {
		t.Fatalf("create an ignored file: %#v, %v", r, err)
	}
	if files := guestSnapshotFiles(t, ctx, client); files["shared.txt"] != "" {
		t.Fatalf("ignored file recreated after the import is in the snapshot: %v", files)
	}
}

// ゲストが書き換えた版を戻せなかったと応答したら、ErrImportNotRestored を返す。
// 接続はそのまま使える。
func TestImportReportsUnrestoredVersions(t *testing.T) {
	archive := filepath.Join(t.TempDir(), "import.tar")
	if err := os.WriteFile(archive, make([]byte, 1024), 0o600); err != nil {
		t.Fatal(err)
	}
	host, guest := net.Pipe()
	defer host.Close()
	go func() {
		defer guest.Close()
		_ = writeFrame(guest, frame{Operation: "ready", Version: protocolVersion}, nil)
		request, err := readFrame(guest)
		if err != nil {
			return
		}
		if _, err := readChunks(guest, io.Discard, request.Size); err != nil {
			return
		}
		_ = writeFrame(guest, frame{Operation: "import", Error: "restoring the VM versions failed", Unrestored: true}, nil)
		if _, err := readFrame(guest); err == nil {
			_ = writeFrame(guest, frame{Operation: "run"}, nil)
		}
	}()
	client := NewClient(host)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := client.Import(ctx, archive, 1); !errors.Is(err, ErrImportNotRestored) || errors.Is(err, ErrConnectionBroken) {
		t.Fatalf("import: %v", err)
	}
	if _, err := client.Run(ctx, "true"); err != nil {
		t.Fatalf("command after the failed import: %v", err)
	}
}

// 一時停止の後は、SIGSTOP を送った後に見たプロセスを、止まったのを確かめて
// いなくても再開する。送る前から止まっていたものは再開しない。
func TestResumeTargets(t *testing.T) {
	initial := map[int]byte{10: 'S', 11: 'T', 12: 'D'}
	seen := map[int]bool{10: true, 11: true, 12: true, 13: true}
	if got := resumeTargets(initial, seen); !slices.Equal(got, []int{10, 12, 13}) {
		t.Fatalf("resume %v", got)
	}
}

// 取り込みの応答を待つ間に取り消すと、ゲストのエラー応答と一緒に取り消しを
// 返す。接続はそのまま使える。
func TestImportReportsCancellation(t *testing.T) {
	archive := filepath.Join(t.TempDir(), "import.tar")
	if err := os.WriteFile(archive, make([]byte, 1024), 0o600); err != nil {
		t.Fatal(err)
	}
	host, guest := net.Pipe()
	defer host.Close()
	received := make(chan struct{})
	go func() {
		defer guest.Close()
		_ = writeFrame(guest, frame{Operation: "ready", Version: protocolVersion}, nil)
		request, err := readFrame(guest)
		if err != nil {
			return
		}
		if _, err := readChunks(guest, io.Discard, request.Size); err != nil {
			return
		}
		close(received)
		if cancel, err := readFrame(guest); err != nil || cancel.Operation != "cancel" {
			return
		}
		_ = writeFrame(guest, frame{Operation: "import", Error: "context canceled; the VM versions were restored"}, nil)
		if _, err := readFrame(guest); err == nil {
			_ = writeFrame(guest, frame{Operation: "run"}, nil)
		}
	}()
	client := NewClient(host)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	importCtx, stop := context.WithCancel(ctx)
	go func() {
		<-received
		stop()
	}()
	if _, err := client.Import(importCtx, archive, 1); !errors.Is(err, context.Canceled) || errors.Is(err, ErrConnectionBroken) {
		t.Fatalf("import: %v", err)
	}
	if _, err := client.Run(ctx, "true"); err != nil {
		t.Fatalf("command after the canceled import: %v", err)
	}
}

// 前のコマンドが作ったまま反映していないファイルが、取り込んだ .gitignore で
// 無視対象になっても、終了時のパッチに入れる。
func TestImportedIgnoreRulesKeepVMFiles(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	repo := t.TempDir()
	cmd := exec.Command("git", "init", "-q")
	cmd.Dir = repo
	cmd.Env = append(slices.DeleteFunc(cmd.Environ(), func(v string) bool { return strings.HasPrefix(v, "GIT_") }), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, output)
	}
	if err := os.WriteFile(filepath.Join(repo, "code.txt"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	snapshot := filepath.Join(t.TempDir(), "snapshot.tar")
	if err := gitjob.Snapshot(ctx, repo, snapshot, io.Discard); err != nil {
		t.Fatal(err)
	}
	mirror, err := gitjob.NewMirror(ctx, repo, snapshot, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	host, guest := net.Pipe()
	done := make(chan error, 1)
	go func() { done <- serve(ctx, guest, io.Discard) }()
	defer func() {
		host.Close()
		if err := <-done; err != nil {
			t.Errorf("serve guest: %v", err)
		}
	}()
	client := NewClient(host)
	if err := client.Load(ctx, snapshot, ""); err != nil {
		t.Fatal(err)
	}
	if r, err := client.Run(ctx, "echo output > out.log"); err != nil || r.ExitCode != 0 {
		t.Fatalf("create a VM file: %#v, %v", r, err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("*.log\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	imp, err := mirror.PrepareImport(ctx, t.TempDir())
	if err != nil || imp == nil {
		t.Fatalf("prepare import: %v, %v", imp, err)
	}
	defer imp.Close()
	if result, err := client.Import(ctx, imp.Archive, len(imp.Changes)); err != nil || result.Refused[0] {
		t.Fatalf("import: %#v, %v", result, err)
	}
	var patch bytes.Buffer
	if err := client.Patch(ctx, &patch); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(patch.String(), "b/out.log") {
		t.Fatalf("patch lacks the VM file the imported rules ignore:\n%s", patch.String())
	}
	if files := guestSnapshotFiles(t, ctx, client); files["out.log"] != "output\n" {
		t.Fatalf("snapshot lacks the VM file the imported rules ignore: %v", files)
	}
}
