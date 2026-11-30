package main

import (
	"archive/tar"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"avi/internal/gitjob"
	"avi/internal/vmproto"
)

type worktreeTestGuest struct {
	archive string
	calls   int
	verify  func(string, string) (vmproto.Result, error)
}

func TestLiveWorktreeReviewBeforeApproval(t *testing.T) {
	ctx := context.Background()
	host, scratch, out := t.TempDir(), t.TempDir(), t.TempDir()
	if data, err := exec.Command("git", "-C", host, "init", "--quiet", "--template=").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, data)
	}
	const name = "config.nix"
	write := func(dir, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	checkHost := func(want string) {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(host, name))
		if err != nil || string(b) != want+"\n" {
			t.Fatalf("host file = %q, want %q (%v)", b, want, err)
		}
	}
	readReview := func(message string) (string, string) {
		t.Helper()
		files, err := filepath.Glob(filepath.Join(out, "review-*.diff"))
		if err != nil {
			t.Fatal(err)
		}
		for _, path := range files {
			if strings.Contains(message, path) {
				b, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				return path, string(b)
			}
		}
		t.Fatalf("no published review in tool message %q", message)
		return "", ""
	}

	write(host, "original")
	base := filepath.Join(scratch, "base.tar")
	if err := gitjob.Snapshot(ctx, host, base, io.Discard); err != nil {
		t.Fatal(err)
	}
	mirror, err := gitjob.NewMirror(ctx, host, base, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	vm := filepath.Join(scratch, "vm")
	if _, err := gitjob.RestoreSnapshot(ctx, base, vm, io.Discard); err != nil {
		t.Fatal(err)
	}
	write(vm, "proposed")
	if err := os.WriteFile(filepath.Join(vm, "other.nix"), []byte("VM addition\n"), 0600); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(scratch, "vm.tar")
	if err := gitjob.Snapshot(ctx, vm, archive, io.Discard); err != nil {
		t.Fatal(err)
	}
	w := liveWorktree{guest: &worktreeTestGuest{archive: archive}, mirror: mirror, scratch: scratch, out: filepath.Join(out, "missing")}
	if _, err := w.Run(ctx, "edit config"); err == nil || !strings.Contains(err.Error(), "create conflict review") {
		t.Fatalf("expected unavailable review directory, got %v", err)
	}
	// Retrying an approval after a write failure must first show the review.
	w.out = out
	if _, err = w.Resolve(ctx, name, false); err == nil {
		t.Fatal("accepted an unshown version")
	}
	first, content := readReview(err.Error())
	if !strings.Contains(content, "-original\n") || !strings.Contains(content, "+proposed\n") {
		t.Fatalf("unexpected review: %s", content)
	}
	checkHost("original")

	write(host, "editor save")
	other := filepath.Join(host, "other.nix")
	if err := os.WriteFile(other, []byte("host addition\n"), 0600); err != nil {
		t.Fatal(err)
	}
	result, err := w.Resolve(ctx, name, false)
	if err == nil {
		t.Fatal("accepted a stale approval")
	}
	second, updated := readReview(result.Output)
	if first == second || !strings.Contains(updated, "-editor save\n") || !strings.Contains(updated, "+proposed\n") || !strings.Contains(updated, "-host addition\n") {
		t.Fatalf("expected a distinct review of the new host version: %s", updated)
	}
	checkHost("editor save")
	if _, err := w.Resolve(ctx, name, false); err != nil {
		t.Fatal(err)
	}
	checkHost("proposed")
	if _, err := w.Resolve(ctx, "other.nix", true); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(other); err != nil || string(b) != "host addition\n" {
		t.Fatalf("keep host: got %q, %v", b, err)
	}
}

func (g *worktreeTestGuest) Run(context.Context, string) (vmproto.Result, error) {
	g.calls++
	return vmproto.Result{ExitCode: 1, Output: "test failed after editing"}, nil
}

func (g worktreeTestGuest) Snapshot(_ context.Context, w io.Writer) error {
	f, err := os.Open(g.archive)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = io.Copy(w, f)
	return err
}

func (g worktreeTestGuest) Verify(_ context.Context, archive, cmd string) (vmproto.Result, error) {
	return g.verify(archive, cmd)
}

// The editor changes the production file while Claude writes a test. The test
// must appear immediately, and verification must use the editor's version.
func TestLiveWorktreePublishesThenVerifiesCombinedFiles(t *testing.T) {
	ctx := context.Background()
	root, tmp := t.TempDir(), t.TempDir()
	scratch, out := filepath.Join(root, "scratch"), filepath.Join(root, "output")
	for _, dir := range []string{scratch, out} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	write := func(dir, name, data string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if data, err := exec.Command("git", "-C", root, "init", "--quiet", "--template=").CombinedOutput(); err != nil {
		t.Fatalf("git init: %s, %v", data, err)
	}
	write(root, "production", "initial name")
	write(out, "commands.log", "session output")
	base := filepath.Join(scratch, "baseline.tar")
	if err := gitjob.Snapshot(ctx, root, base, io.Discard, scratch, out); err != nil {
		t.Fatal(err)
	}
	mirror, err := gitjob.NewMirror(ctx, root, base, io.Discard, scratch, out)
	if err != nil {
		t.Fatal(err)
	}
	vm := filepath.Join(tmp, "vm")
	if _, err := gitjob.RestoreSnapshot(ctx, base, vm, io.Discard); err != nil {
		t.Fatal(err)
	}
	write(vm, "test", "VM test")
	write(root, "production", "name edited in VS Code")
	after := filepath.Join(tmp, "vm.tar")
	if err := gitjob.Snapshot(ctx, vm, after, io.Discard); err != nil {
		t.Fatal(err)
	}
	guest := &worktreeTestGuest{archive: after, verify: func(archive, cmd string) (vmproto.Result, error) {
		t.Helper()
		if cmd != "make test" {
			t.Fatalf("unexpected command %q", cmd)
		}
		f, err := os.Open(archive)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		files := map[string]string{}
		reader := tar.NewReader(f)
		for {
			header, err := reader.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			data, err := io.ReadAll(reader)
			if err != nil {
				t.Fatal(err)
			}
			files[header.Name] = string(data)
		}
		if len(files) != 2 || files["test"] != "VM test" || files["production"] != "name edited in VS Code" {
			t.Fatalf("unexpected verification contents: %v", files)
		}
		return vmproto.Result{ExitCode: 2, Output: "old name missing"}, nil
	}}
	w := liveWorktree{guest: guest, mirror: mirror, dir: root, scratch: scratch, out: out, log: io.Discard}
	if result, err := w.Run(ctx, "edit then test"); err != nil || result.ExitCode != 1 {
		t.Fatalf("run: %+v, %v", result, err)
	}
	if data, err := os.ReadFile(filepath.Join(root, "test")); err != nil || string(data) != "VM test" {
		t.Fatalf("published test: %q, %v", data, err)
	}
	if result, err := w.Verify(ctx, "make test"); err != nil || result.ExitCode != 2 || result.Output != "old name missing" {
		t.Fatalf("verify: %+v, %v", result, err)
	}

	write(vm, "production", "second VM edit")
	guest.archive = filepath.Join(tmp, "overlap.tar")
	if err := gitjob.Snapshot(ctx, vm, guest.archive, io.Discard); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Run(ctx, "edit production"); err == nil || !strings.Contains(err.Error(), "worktree: edited, VM: edited") {
		t.Fatalf("expected both sides of conflict: %v", err)
	}
	if _, err := w.Run(ctx, "next edit"); err == nil || guest.calls != 2 {
		t.Fatalf("VM continued while waiting for a decision: %d runs, %v", guest.calls, err)
	}
	if _, err := w.Resolve(ctx, "production", true); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Run(ctx, "continue in the same VM"); err != nil || guest.calls != 3 {
		t.Fatalf("resume: %d runs, %v", guest.calls, err)
	}
	if data, err := os.ReadFile(filepath.Join(root, "production")); err != nil || string(data) != "name edited in VS Code" {
		t.Fatalf("host version after resuming: %q, %v", data, err)
	}
	guest.verify = func(string, string) (vmproto.Result, error) {
		write(root, "production", "another save during tests")
		return vmproto.Result{Output: "passed"}, nil
	}
	if result, err := w.Verify(ctx, "make test"); err == nil || !strings.Contains(err.Error(), "changed during verification") || result.Output != "passed" {
		t.Fatalf("stale test result: %+v, %v", result, err)
	}
}
