package gitjob

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestMirrorReviewsLiteralDirenvDependencies(t *testing.T) {
	f := newMirrorFixture(t)
	writeMirrorFile(t, f.repo, ".gitignore", ".envrc\n")
	writeMirrorFile(t, f.repo, "tools/settings", "source_env_if_exists './more'\n")
	writeMirrorFile(t, f.repo, "tools/more", "# original\n")
	f.start()
	// Created by the editor after session start and ignored by Git.
	writeMirrorFile(t, f.repo, "tools/.envrc", "source_env ./settings\n")
	writeMirrorFile(t, f.vm, "tools/more", "# proposed\n")
	writeMirrorFile(t, f.vm, "notes", "ordinary change")
	f.apply("tools/more")
	checkMirrorFile(t, f.repo, "tools/more", "# original\n")
	checkMirrorFile(t, f.repo, "notes", "ordinary change")

	writeMirrorFile(t, f.repo, "tools/.envrc", "source_env $PROFILE\n")
	writeMirrorFile(t, f.vm, "notes", "next change")
	f.apply("notes", "tools/more")
	checkMirrorFile(t, f.repo, "notes", "ordinary change")
}

func TestMirrorReviewsProposedDirenvDependencies(t *testing.T) {
	f := newMirrorFixture(t)
	f.start()
	writeMirrorFile(t, f.vm, ".envrc", "source_env ./profile\n")
	writeMirrorFile(t, f.vm, "profile", "source_env ./settings\n")
	writeMirrorFile(t, f.vm, "settings", "# proposed settings\n")
	writeMirrorFile(t, f.vm, "ordinary", "ordinary")
	f.apply(".envrc", "profile", "settings")
	checkMirrorFile(t, f.repo, "ordinary", "ordinary")
	for _, name := range []string{".envrc", "profile", "settings"} {
		if _, err := os.Lstat(filepath.Join(f.repo, name)); !os.IsNotExist(err) {
			t.Fatalf("unapproved %q appeared on host: %v", name, err)
		}
	}
}

func TestMirrorReviewsUninspectableDirenvDependencies(t *testing.T) {
	for _, rc := range []string{"source_env ./link", "source_env ./secrets/profile", "source_env ../other", "use flake"} {
		f := newMirrorFixture(t)
		writeMirrorFile(t, f.repo, ".envrc", rc+"\n")
		if err := os.Symlink("local", filepath.Join(f.repo, "link")); err != nil {
			t.Fatal(err)
		}
		f.start()
		writeMirrorFile(t, f.vm, "data", "change")
		f.apply("data")
	}
}

func TestMirrorRechecksDirenvConfigurationBeforePublishing(t *testing.T) {
	f := newMirrorFixture(t)
	writeMirrorFile(t, f.repo, ".envrc", "# no dependencies\n")
	f.start()
	writeMirrorFile(t, f.vm, "settings", "# proposed\n")
	archive := f.snapshot()
	changed := false
	ctx := publicationContext{f.ctx, func() {
		staged, err := filepath.Glob(filepath.Join(f.repo, ".avi-sync-*"))
		if err != nil {
			t.Fatal(err)
		}
		if changed || len(staged) == 0 {
			return
		}
		// ポリシーを作った後、settings を公開する前に .envrc が変わる。
		changed = true
		writeMirrorFile(t, f.repo, ".envrc", "source_env ./settings\n")
	}}
	pending, err := f.mirror.Apply(ctx, archive)
	if !changed || err != nil || !slices.Equal(pending, []string{"settings"}) {
		t.Fatalf("changed = %v, pending = %v, error = %v", changed, pending, err)
	}
	if _, err := os.Lstat(filepath.Join(f.repo, "settings")); !os.IsNotExist(err) {
		t.Fatalf("unreviewed direnv dependency appeared on host: %v", err)
	}
}
