package gitjob

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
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

// ポリシーを作った後にホストで増えた .envrc も、公開の直前に見つける。
func TestMirrorDetectsNewEnvrcBeforePublishing(t *testing.T) {
	f := newMirrorFixture(t)
	writeMirrorFile(t, f.repo, "sub/other", "unchanged\n")
	f.start()
	writeMirrorFile(t, f.vm, "sub/settings", "# proposed\n")
	archive := f.snapshot()
	added := false
	ctx := publicationContext{f.ctx, func() {
		staged, err := filepath.Glob(filepath.Join(f.repo, "sub", ".avi-sync-*"))
		if err != nil {
			t.Fatal(err)
		}
		if added || len(staged) == 0 {
			return
		}
		// 一覧を取った後、settings を公開する前に、それを読み込む .envrc が増える。
		added = true
		writeMirrorFile(t, f.repo, "sub/.envrc", "source_env settings\n")
	}}
	pending, err := f.mirror.Apply(ctx, archive)
	if !added || err != nil || !slices.Equal(pending, []string{"sub/settings"}) {
		t.Fatalf("added = %v, pending = %v, error = %v", added, pending, err)
	}
	if _, err := os.Lstat(filepath.Join(f.repo, "sub", "settings")); !os.IsNotExist(err) {
		t.Fatalf("unreviewed direnv dependency appeared on host: %v", err)
	}
}

// 作業ツリーの外にある親ディレクトリの .envrc が読み込むファイルも確認する。
func TestMirrorFollowsParentEnvrc(t *testing.T) {
	for _, tc := range []struct {
		name, envrc string
		pending     []string
	}{
		{"literal source", "source_env %s/settings\n", []string{"settings"}},
		{"unknown dependencies", "use flake\n", []string{"settings", "z.txt"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMirrorFixture(t)
			root := f.git("rev-parse", "--show-toplevel")
			envrc := strings.ReplaceAll(tc.envrc, "%s", filepath.Base(root))
			writeMirrorFile(t, filepath.Dir(root), ".envrc", envrc)
			f.start()
			writeMirrorFile(t, f.vm, "settings", "# proposed\n")
			writeMirrorFile(t, f.vm, "z.txt", "ordinary\n")
			f.apply(tc.pending...)
			if _, err := os.Lstat(filepath.Join(f.repo, "settings")); !os.IsNotExist(err) {
				t.Fatalf("unreviewed dependency of the parent .envrc appeared on host: %v", err)
			}
		})
	}
}
