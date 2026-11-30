package gitjob

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

type mirrorFixture struct {
	t                           *testing.T
	ctx                         context.Context
	repo, vm, scratch, baseline string
	mirror                      *Mirror
	sequence                    int
}

func newMirrorFixture(t *testing.T) *mirrorFixture {
	t.Helper()
	f := &mirrorFixture{t: t, ctx: context.Background(), repo: t.TempDir(), scratch: t.TempDir()}
	f.vm = filepath.Join(f.scratch, "guest")
	f.baseline = filepath.Join(f.scratch, "initial.tar")
	f.git("init", "--quiet", "--template=")
	return f
}

func (f *mirrorFixture) git(args ...string) string {
	f.t.Helper()
	out, err := gitOutput(f.ctx, f.repo, io.Discard, args...)
	if err != nil {
		f.t.Fatalf("git %v: %v", args, err)
	}
	return out
}

func (f *mirrorFixture) start() {
	f.t.Helper()
	if err := Snapshot(f.ctx, f.repo, f.baseline, io.Discard); err != nil {
		f.t.Fatal(err)
	}
	if _, err := RestoreSnapshot(f.ctx, f.baseline, f.vm, io.Discard); err != nil {
		f.t.Fatal(err)
	}
	var err error
	f.mirror, err = NewMirror(f.ctx, f.repo, f.baseline, io.Discard)
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f *mirrorFixture) snapshot() string {
	f.t.Helper()
	f.sequence++
	archive := filepath.Join(f.scratch, fmt.Sprintf("guest-%d.tar", f.sequence))
	if err := Snapshot(f.ctx, f.vm, archive, io.Discard); err != nil {
		f.t.Fatal(err)
	}
	return archive
}

func (f *mirrorFixture) apply(want ...string) string {
	f.t.Helper()
	archive := f.snapshot()
	conflicts, err := f.mirror.Apply(f.ctx, archive)
	if err != nil || !slices.Equal(conflicts, want) {
		f.t.Fatalf("Apply: conflicts %q, wanted %q, err %v", conflicts, want, err)
	}
	return archive
}

func writeMirrorFile(t *testing.T, root, name, content string) {
	t.Helper()
	target := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}

func checkMirrorFile(t *testing.T, root, name, want string) {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(root, name))
	if err != nil || string(got) != want {
		t.Fatalf("%s = %q, %v; want %q", name, got, err, want)
	}
}

func TestMirrorPublishesWorktreeAndPreservesIndex(t *testing.T) {
	f := newMirrorFixture(t)
	writeMirrorFile(t, f.repo, "dir/f", "staged")
	if err := os.Chmod(filepath.Join(f.repo, "dir/f"), 0644); err != nil {
		t.Fatal(err)
	}
	writeMirrorFile(t, f.repo, "remove", "old")
	f.git("add", "--", "dir/f", "remove")
	writeMirrorFile(t, f.repo, "dir/f", "changed before session")
	f.start()
	writeMirrorFile(t, f.vm, "dir/f", "binary\x00content")
	if err := os.Chmod(filepath.Join(f.vm, "dir/f"), 0700); err != nil {
		t.Fatal(err)
	}
	writeMirrorFile(t, f.vm, "new/nested", "new")
	if err := os.Symlink("../dir/f", filepath.Join(f.vm, "new/link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(f.vm, "remove")); err != nil {
		t.Fatal(err)
	}
	f.apply()
	checkMirrorFile(t, f.repo, "dir/f", "binary\x00content")
	checkMirrorFile(t, f.repo, "new/nested", "new")
	if target, err := os.Readlink(filepath.Join(f.repo, "new/link")); err != nil || target != "../dir/f" {
		t.Fatalf("symlink: %s, %v", target, err)
	}
	if mode, err := os.Stat(filepath.Join(f.repo, "dir/f")); err != nil || mode.Mode().Perm() != 0744 {
		t.Fatalf("host mode: %v, %v", mode, err)
	}
	if _, err := os.Stat(filepath.Join(f.repo, "remove")); !os.IsNotExist(err) {
		t.Fatalf("file removal: %v", err)
	}
	if got := f.git("show", ":dir/f"); got != "staged" {
		t.Fatalf("index overwritten: %q", got)
	}
	if got := f.git("ls-files"); got != "dir/f\nremove" {
		t.Fatalf("index paths: %q", got)
	}
	writeMirrorFile(t, f.repo, "dir/f", "editor change after sync")
	f.git("add", "--", "dir/f")
	writeMirrorFile(t, f.vm, "new/nested", "newer")
	f.apply()
	checkMirrorFile(t, f.repo, "dir/f", "editor change after sync")
	if got := f.git("show", ":dir/f"); got != "editor change after sync" {
		t.Fatalf("concurrent git add lost: %q", got)
	}
}

func TestMirrorConflictDecisionAppliesOnlyToReviewedVersions(t *testing.T) {
	f := newMirrorFixture(t)
	writeMirrorFile(t, f.repo, "a", "base")
	writeMirrorFile(t, f.repo, "b", "base")
	f.start()
	if err := os.Remove(filepath.Join(f.repo, "a")); err != nil {
		t.Fatal(err)
	}
	writeMirrorFile(t, f.repo, "b", "mine")
	writeMirrorFile(t, f.vm, "a", "guest")
	writeMirrorFile(t, f.vm, "b", "guest")
	writeMirrorFile(t, f.vm, "c", "safe")
	f.apply("a", "b")
	archive := f.apply("a", "b")
	if _, err := os.Stat(filepath.Join(f.repo, "a")); !os.IsNotExist(err) {
		t.Fatalf("host deletion overwritten: %v", err)
	}
	checkMirrorFile(t, f.repo, "c", "safe")
	writeMirrorFile(t, f.repo, "b", "new edit since conflict")
	if _, err := f.mirror.Resolve(f.ctx, archive, "b", false); err == nil {
		t.Fatal("stale host decision accepted")
	}
	checkMirrorFile(t, f.repo, "b", "new edit since conflict")
	writeMirrorFile(t, f.vm, "b", "guest also edited since review")
	archive = f.snapshot()
	if _, err := f.mirror.Resolve(f.ctx, archive, "b", false); err == nil {
		t.Fatal("stale guest decision accepted")
	}
	if pending, err := f.mirror.Resolve(f.ctx, archive, "a", true); err != nil || !slices.Equal(pending, []string{"b"}) {
		t.Fatalf("keep host: %v %v", pending, err)
	}
	if pending, err := f.mirror.Resolve(f.ctx, archive, "b", false); err != nil || len(pending) != 0 {
		t.Fatalf("accept VM: %v %v", pending, err)
	}
	f.apply()
	checkMirrorFile(t, f.repo, "b", "guest also edited since review")
	if _, err := os.Stat(filepath.Join(f.repo, "a")); !os.IsNotExist(err) {
		t.Fatalf("host deletion resurrected: %v", err)
	}
	if _, err := f.mirror.Resolve(f.ctx, archive, "c", false); err == nil {
		t.Fatal("accepted decision on nonconflicting path")
	}
}

func TestMirrorLeavesRedirectedIgnoredAndNestedPathsAlone(t *testing.T) {
	f := newMirrorFixture(t)
	f.start()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(f.repo, "redirect")); err != nil {
		t.Fatal(err)
	}
	writeMirrorFile(t, f.repo, ".gitignore", "ignored\n")
	writeMirrorFile(t, f.repo, "nested/.git", "gitdir: somewhere")
	for _, name := range []string{"ignored", "nested/file", "redirect/file", "safe"} {
		writeMirrorFile(t, f.vm, name, "guest")
	}
	f.apply("ignored", "nested/file", "redirect/file")
	checkMirrorFile(t, f.repo, "safe", "guest")
	if _, err := os.Stat(filepath.Join(outside, "file")); !os.IsNotExist(err) {
		t.Fatalf("wrote through symlink: %v", err)
	}
}

// An editor saves by renaming its new contents into place as the old inode is
// being hashed. A conflict check must observe that directory-entry change.
func TestHostVersionDetectsAtomicEditorSave(t *testing.T) {
	root := t.TempDir()
	writeMirrorFile(t, root, "source", "before")
	writeMirrorFile(t, root, "replacement", "after")
	path := filepath.Join(root, "source")
	ctx := &onFirstRead{Context: context.Background(), run: func() {
		if err := os.Rename(filepath.Join(root, "replacement"), path); err != nil {
			t.Fatal(err)
		}
	}}
	if _, _, err := hostVersion(ctx, path); !errors.Is(err, errHostChanged) {
		t.Fatalf("expected concurrent edit, got %v", err)
	}
	checkMirrorFile(t, root, "source", "after")
}

type onFirstRead struct {
	context.Context
	run func()
}

func (c *onFirstRead) Err() error {
	if c.run != nil {
		action := c.run
		c.run = nil
		action()
	}
	return c.Context.Err()
}

func TestMirrorFileDirectoryReplacements(t *testing.T) {
	f := newMirrorFixture(t)
	writeMirrorFile(t, f.repo, "a", "one")
	writeMirrorFile(t, f.repo, "b/d/c", "two")
	f.start()
	if err := os.Remove(filepath.Join(f.vm, "a")); err != nil {
		t.Fatal(err)
	}
	writeMirrorFile(t, f.vm, "a/sub/f", "dir")
	if err := os.RemoveAll(filepath.Join(f.vm, "b")); err != nil {
		t.Fatal(err)
	}
	writeMirrorFile(t, f.vm, "b", "file")
	f.apply()
	checkMirrorFile(t, f.repo, "b", "file")
	checkMirrorFile(t, f.repo, "a/sub/f", "dir")
}

func TestMirrorRejectsTruncatedSnapshotBeforeDeletingHostFiles(t *testing.T) {
	f := newMirrorFixture(t)
	writeMirrorFile(t, f.repo, "existing", "keep")
	f.start()
	if err := os.Remove(filepath.Join(f.vm, "existing")); err != nil {
		t.Fatal(err)
	}
	writeMirrorFile(t, f.vm, "zeros", string(make([]byte, 2048)))
	archive := f.snapshot()
	info, err := os.Stat(archive)
	if err != nil {
		t.Fatal(err)
	}
	// The zero-filled final entry resembles a trailer after truncation.
	if err := os.Truncate(archive, info.Size()-1024); err != nil {
		t.Fatal(err)
	}
	if _, err := f.mirror.Apply(f.ctx, archive); err == nil {
		t.Fatal("accepted truncated snapshot")
	}
	checkMirrorFile(t, f.repo, "existing", "keep")
	if _, err := os.Stat(filepath.Join(f.repo, "zeros")); !os.IsNotExist(err) {
		t.Fatalf("partial addition: %v", err)
	}
}

func TestMirrorHoldsHostExecutedFilesForReview(t *testing.T) {
	f := newMirrorFixture(t)
	writeMirrorFile(t, f.repo, "nix/flake.nix", "{ }")
	writeMirrorFile(t, f.repo, "main.go", "package main")
	f.start()
	writeMirrorFile(t, f.vm, "nix/flake.nix", "{ shellHook = \"run on host\"; }")
	writeMirrorFile(t, f.vm, ".claude/settings.json", "{}")
	writeMirrorFile(t, f.vm, "main.go", "package main // edited")
	archive := f.apply(".claude/settings.json", "nix/flake.nix")
	checkMirrorFile(t, f.repo, "main.go", "package main // edited")
	checkMirrorFile(t, f.repo, "nix/flake.nix", "{ }")
	if _, err := os.Lstat(filepath.Join(f.repo, ".claude")); !os.IsNotExist(err) {
		t.Fatalf("unreviewed agent settings reached the host: %v", err)
	}
	want := `"nix/flake.nix" (worktree: unchanged, VM: edited; host tools may run this file, so the user must review the VM version)`
	if got := f.mirror.DescribeConflict("nix/flake.nix"); got != want {
		t.Fatalf("description %q, want %q", got, want)
	}
	if pending, err := f.mirror.Resolve(f.ctx, archive, "nix/flake.nix", false); err != nil || !slices.Equal(pending, []string{".claude/settings.json"}) {
		t.Fatalf("accept VM: %v %v", pending, err)
	}
	checkMirrorFile(t, f.repo, "nix/flake.nix", "{ shellHook = \"run on host\"; }")
	if _, err := f.mirror.Resolve(f.ctx, archive, ".claude/settings.json", true); err != nil {
		t.Fatal(err)
	}
	f.apply()
	if _, err := os.Lstat(filepath.Join(f.repo, ".claude")); !os.IsNotExist(err) {
		t.Fatalf("kept host version was replaced: %v", err)
	}
	writeMirrorFile(t, f.vm, ".claude/settings.json", "{\"hooks\": {}}")
	f.apply(".claude/settings.json")
}

func TestRequiresHostReview(t *testing.T) {
	for name, want := range map[string]bool{
		".envrc": true, "sub/.envrc.local": true, "flake.nix": true, "nix/vm-guest.nix": true, "flake.lock": true,
		".claude/settings.json": true, ".vscode/tasks.json": true, ".husky/pre-commit": true, ".mcp.json": true,
		"main.go": false, "Makefile": false, "docs/claude.md": false, "nixos.txt": false,
	} {
		if got := RequiresHostReview(name); got != want {
			t.Errorf("RequiresHostReview(%q) = %t, want %t", name, got, want)
		}
	}
}

func TestConflictDiffUsesReviewedVersions(t *testing.T) {
	f := newMirrorFixture(t)
	writeMirrorFile(t, f.repo, "edit.nix", "baseline\n")
	writeMirrorFile(t, f.repo, "delete.nix", "old\n")
	f.start()
	writeMirrorFile(t, f.repo, "edit.nix", "editor save\n")
	writeMirrorFile(t, f.vm, "edit.nix", "VM revision\n")
	writeMirrorFile(t, f.vm, "add.nix", "new\n")
	if err := os.Remove(filepath.Join(f.vm, "delete.nix")); err != nil {
		t.Fatal(err)
	}
	after := f.apply("add.nix", "delete.nix", "edit.nix")
	var diff strings.Builder
	if err := f.mirror.WriteConflictDiff(f.ctx, after, &diff); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"add.nix"`, "+new\n", `"delete.nix"`, "-old\n", `"edit.nix"`, "-editor save\n", "+VM revision\n"} {
		if !strings.Contains(diff.String(), want) {
			t.Fatalf("missing %q from review:\n%s", want, diff.String())
		}
	}
	checkMirrorFile(t, f.repo, "edit.nix", "editor save\n")
	checkMirrorFile(t, f.repo, "delete.nix", "old\n")
	if _, err := os.Stat(filepath.Join(f.repo, "add.nix")); !os.IsNotExist(err) {
		t.Fatalf("addition reached the host: %v", err)
	}
	writeMirrorFile(t, f.vm, "edit.nix", "later VM revision\n")
	if err := f.mirror.WriteConflictDiff(f.ctx, f.snapshot(), io.Discard); err == nil {
		t.Fatal("produced review for unobserved VM content")
	}
	writeMirrorFile(t, f.repo, "edit.nix", "later host save\n")
	if err := f.mirror.WriteConflictDiff(f.ctx, after, io.Discard); err == nil {
		t.Fatal("produced review for unobserved host content")
	}
}

func TestConflictDiffOmitsBinaryAndUnavailableContents(t *testing.T) {
	f := newMirrorFixture(t)
	f.start()
	writeMirrorFile(t, f.repo, ".gitignore", "cache\n")
	writeMirrorFile(t, f.repo, "cache", "private host cache")
	writeMirrorFile(t, f.vm, "cache", "guest copy")
	writeMirrorFile(t, f.vm, "data.nix", "binary content\x00")
	after := f.apply("cache", "data.nix")
	var review strings.Builder
	if err := f.mirror.WriteConflictDiff(f.ctx, after, &review); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"unavailable", "Binary", "SHA-256"} {
		if !strings.Contains(review.String(), want) {
			t.Fatalf("missing %q from review: %s", want, review.String())
		}
	}
	for _, unwanted := range []string{"private host cache", "guest copy", "binary content", "\x00"} {
		if strings.Contains(review.String(), unwanted) {
			t.Fatalf("unexpected file contents %q in review", unwanted)
		}
	}
}
