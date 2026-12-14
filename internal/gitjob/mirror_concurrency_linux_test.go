package gitjob

import (
	"context"
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

type publicationContext struct {
	context.Context
	check func()
}

func (c publicationContext) Err() error {
	c.check()
	return c.Context.Err()
}

func TestMirrorHoldsChangesWhenParentMovesDuringPublication(t *testing.T) {
	const name = "dir/file"
	for _, action := range []string{"add", "replace", "delete"} {
		t.Run(action, func(t *testing.T) {
			f := newMirrorFixture(t)
			writeMirrorFile(t, f.repo, "dir/other", "unchanged")
			if action != "add" {
				writeMirrorFile(t, f.repo, name, "base")
			}
			f.start()
			stagePattern := ".avi-held-*"
			switch action {
			case "add":
				// Staging a symlink has no content reads. The first context
				// check after it is staged is just before the public link.
				stagePattern = ".avi-sync-*"
				if err := os.Symlink("other", filepath.Join(f.vm, name)); err != nil {
					t.Fatal(err)
				}
			case "replace":
				writeMirrorFile(t, f.vm, name, "VM")
			case "delete":
				if err := os.Remove(filepath.Join(f.vm, name)); err != nil {
					t.Fatal(err)
				}
			}
			archive := f.snapshot()
			dir := filepath.Join(f.repo, "dir")
			moved := false
			ctx := publicationContext{f.ctx, func() {
				if moved {
					return
				}
				files, err := filepath.Glob(filepath.Join(dir, stagePattern))
				if err != nil {
					t.Fatal(err)
				}
				if len(files) == 0 {
					return
				}
				if err := os.Rename(dir, filepath.Join(f.repo, "moved")); err != nil {
					t.Fatal(err)
				}
				moved = true
				writeMirrorFile(t, f.repo, name, "editor")
			}}
			base := f.mirror.base[name]
			pending, err := f.mirror.Apply(ctx, archive)
			var kept *retainedError
			if action == "replace" && errors.As(err, &kept) && !leaseAvailable(t, f.repo) {
				// リースを取れない環境では、巻き戻した VM 版を安全に消せないので、
				// 移動先の退避先に残して知らせる。
				vm := retainedFiles(t, filepath.Join(f.repo, "moved"), "VM")
				if len(vm) != 1 || !strings.Contains(err.Error(), vm[0]) {
					t.Fatalf("retained VM versions %v: %v", vm, err)
				}
				err = nil
			}
			if !moved || err != nil || !slices.Equal(pending, []string{name}) || f.mirror.base[name] != base {
				t.Fatalf("parent moved = %v, pending = %v, base changed = %v, error = %v", moved, pending, f.mirror.base[name] != base, err)
			}
			checkMirrorFile(t, f.repo, name, "editor")
			if action != "add" {
				// 移動先に残ったホストの版は、VM の変更で失われない。
				checkMirrorFile(t, filepath.Join(f.repo, "moved"), "file", "base")
			}
			if _, _, err := f.mirror.Resolve(f.ctx, archive, name, true); err != nil {
				t.Fatal(err)
			}
			checkMirrorFile(t, f.repo, name, "editor")
		})
	}
}

// retainedFiles returns the recovery files in dir that contain content.
func retainedFiles(t *testing.T, dir, content string) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, ".avi-held-*", "*"))
	if err != nil {
		t.Fatal(err)
	}
	var matches []string
	for _, file := range files {
		if data, err := os.ReadFile(file); err == nil && string(data) == content {
			matches = append(matches, file)
		}
	}
	return matches
}

func TestDiscardRollbackPreservesEditorWrites(t *testing.T) {
	// リースを取れないと、discardRollback は内容を比べる前に失敗する。その
	// 環境では、下の検査がハッシュの照合を確かめたことにならない。
	requireLease(t, t.TempDir())
	// 対照: 書き換えられていない版は消せる。
	control := t.TempDir()
	writeMirrorFile(t, control, "version", "staged")
	unchanged, err := os.Lstat(filepath.Join(control, "version"))
	if err != nil {
		t.Fatal(err)
	}
	if err := discardRollback(context.Background(), filepath.Join(control, "version"), unchanged, sha256.Sum256([]byte("staged"))); err != nil {
		t.Fatalf("discard an unchanged version: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(control, "version")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unchanged version remains: %v", err)
	}
	for _, open := range []bool{true, false} {
		dir := t.TempDir()
		saved := filepath.Join(dir, "version")
		writeMirrorFile(t, dir, "version", "staged")
		staged, err := os.Lstat(saved)
		if err != nil {
			t.Fatal(err)
		}
		writer, err := os.OpenFile(saved, os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		save := func() {
			t.Helper()
			if _, err := writer.WriteString("editor"); err != nil {
				t.Fatal(err)
			}
			if err := writer.Close(); err != nil {
				t.Fatal(err)
			}
		}
		if !open {
			save()
			// Content can change without a distinguishable size or mtime.
			if err := os.Chtimes(saved, staged.ModTime(), staged.ModTime()); err != nil {
				t.Fatal(err)
			}
		}
		if err := discardRollback(context.Background(), saved, staged, sha256.Sum256([]byte("staged"))); err == nil {
			t.Fatalf("discarded editor file (writer still open = %v)", open)
		}
		if open {
			save()
		}
		checkMirrorFile(t, dir, "version", "editor")
	}
}
