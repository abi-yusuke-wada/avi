package vmproto

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"avi/internal/gitjob"
)

func TestRootFlakeIsDetected(t *testing.T) {
	ctx := context.Background()
	for _, testCase := range []struct {
		name    string
		header  tar.Header
		content string
		flake   string
	}{
		{
			name: "regular",
			header: tar.Header{
				Name: "flake.nix", Typeflag: tar.TypeReg, Mode: 0o644, Size: 3,
			},
			content: "{}\n",
			flake:   ".",
		},
		{
			name: "symlink",
			header: tar.Header{
				Name: "flake.nix", Typeflag: tar.TypeSymlink, Linkname: "elsewhere", Mode: 0o777,
			},
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			root := t.TempDir()
			archive, err := os.Create(filepath.Join(root, "snapshot.tar"))
			if err != nil {
				t.Fatal(err)
			}
			writer := tar.NewWriter(archive)
			if err := writer.WriteHeader(&testCase.header); err != nil {
				t.Fatal(err)
			}
			if _, err := writer.Write([]byte(testCase.content)); err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(writer.Close(), archive.Close()); err != nil {
				t.Fatal(err)
			}
			g := guest{root: root, checkout: filepath.Join(root, "checkout"), log: io.Discard}
			if err := g.load(ctx, archive.Name(), ""); err != nil {
				t.Fatal(err)
			}
			if g.flake != testCase.flake {
				t.Fatalf("got flake %q, want %q", g.flake, testCase.flake)
			}
		})
	}
}

func TestGuestSession(t *testing.T) {
	t.Setenv("AVI_TEST_HOST_TOKEN", "dummy token")
	guestRoot := t.TempDir()
	t.Setenv("TMPDIR", guestRoot)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	repo := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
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
	uploadConn := &interruptUploadConn{Conn: host}
	client := NewClient(uploadConn)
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
		start        func(context.Context) (Result, error)
	}{
		{"run", "checkout/command-started", func(ctx context.Context) (Result, error) {
			return client.Run(ctx, "echo partial >> code.txt && touch command-started && exec sleep 60")
		}},
		{"verify", "verify-*/checkout/verify-started", func(ctx context.Context) (Result, error) {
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
					break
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
		})
	}

	t.Run("cancel in the middle of a verify chunk", func(t *testing.T) {
		data, err := os.ReadFile(snapshot)
		if err != nil {
			t.Fatal(err)
		}
		padded := filepath.Join(t.TempDir(), "padded.tar")
		if err := os.WriteFile(padded, append(data, make([]byte, 2*verifyChunkSize)...), 0600); err != nil {
			t.Fatal(err)
		}
		verifyCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		uploadConn.interrupt = cancel
		if _, err := client.Verify(verifyCtx, padded, "true"); !errors.Is(err, context.Canceled) || errors.Is(err, ErrConnectionBroken) {
			t.Fatalf("verify interrupted during upload: %v", err)
		}
		if uploadConn.interrupt != nil {
			t.Fatal("expected cancellation in a partially written verify chunk")
		}
	})
	t.Run("unavailable verification storage", func(t *testing.T) {
		roots, err := filepath.Glob(filepath.Join(guestRoot, "avi-worker-*"))
		if err != nil || len(roots) != 1 {
			t.Fatalf("guest roots: %v, %v", roots, err)
		}
		// Make upload creation fail for this request only.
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

	for _, request := range []struct {
		name string
		get  func(context.Context, io.Writer) error
	}{
		{"snapshot", client.Snapshot},
		{"patch", client.Patch},
	} {
		t.Run(request.name+" output disk full", func(t *testing.T) {
			err := request.get(ctx, fullDisk{})
			if !errors.Is(err, syscall.ENOSPC) || errors.Is(err, ErrConnectionBroken) {
				t.Fatalf("unwritable result destination: %v", err)
			}
		})
	}
	// Recover the same edits after the host has freed space for artifacts.
	var patch bytes.Buffer
	if err := client.Patch(ctx, &patch); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(patch.String(), " host edit\n+guest\n+partial\n") || strings.Contains(patch.String(), "+host edit") {
		t.Fatalf("patch should be based on the loaded snapshot, got:\n%s", patch.String())
	}

	t.Run("worktree snapshot and verification", func(t *testing.T) {
		// The baseline file remains present even if the first command untracks it.
		result, err := client.Run(ctx, "git rm --cached code.txt && printf 'ignored.tmp\\ncode.txt\\n' > .gitignore && touch ignored.tmp && echo added > new.txt")
		if err != nil || result.ExitCode != 0 {
			t.Fatalf("add working files: %#v, %v", result, err)
		}
		files := guestSnapshotFiles(t, ctx, client)
		if files["code.txt"] != "host edit\nguest\npartial\n" || files["new.txt"] != "added\n" {
			t.Fatalf("snapshot missed working changes: %v", files)
		}
		if _, ok := files["ignored.tmp"]; ok {
			t.Fatal("snapshot included an ignored artifact")
		}

		// Ignore rules cannot turn a published file into a deletion. After an
		// actual deletion the file is untracked again and normal ignores apply.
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

// Interrupt one verify upload after the worker has received part of a chunk.
type interruptUploadConn struct {
	net.Conn
	interrupt context.CancelFunc
}

func (c *interruptUploadConn) Write(data []byte) (int, error) {
	if len(data) != 4+verifyChunkSize || c.interrupt == nil {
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

type fullDisk struct{}

func (fullDisk) Write([]byte) (int, error) { return 0, syscall.ENOSPC }

func TestVerificationDiskFailureDrainsRemainingChunks(t *testing.T) {
	content := bytes.Repeat([]byte("x"), 2*verifyChunkSize+7)
	var stream bytes.Buffer
	sourceErr, wireErr := sendVerifyChunks(context.Background(), &stream, bytes.NewReader(content), int64(len(content)))
	if err := errors.Join(sourceErr, wireErr); err != nil {
		t.Fatal(err)
	}
	if err := writeFrame(&stream, frame{Operation: "patch"}, nil); err != nil {
		t.Fatal(err)
	}
	localErr, wireErr := readVerifyChunks(&stream, fullDisk{}, int64(len(content)))
	if !errors.Is(localErr, syscall.ENOSPC) || wireErr != nil {
		t.Fatalf("local error = %v, transport error = %v", localErr, wireErr)
	}
	if request, err := readFrame(&stream); err != nil || request.Operation != "patch" {
		t.Fatalf("next request after disk failure = %#v, %v", request, err)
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
	requests.WriteByte(0) // Only the first byte of the chunk header reached the guest.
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

func guestSnapshotFiles(t *testing.T, ctx context.Context, client *Client) map[string]string {
	t.Helper()
	var exported bytes.Buffer
	if err := client.Snapshot(ctx, &exported); err != nil {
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
