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
	client := NewClient(host)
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
			if err := client.Ready(ctx); err == nil {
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
