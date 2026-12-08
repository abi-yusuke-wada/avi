package gitjob

import (
	"errors"
	"io"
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

// 公開直前の確認は、時間のかかる一覧を先に取り、.envrc の版の照合を最後に行う。
// 一覧を取っている間に .envrc が保存されても見逃さない。
func TestVerifyDirenvChecksVersionsLast(t *testing.T) {
	f := newMirrorFixture(t)
	writeMirrorFile(t, f.repo, ".envrc", "# no dependencies\n")
	f.start()
	writeMirrorFile(t, f.vm, "settings", "# proposed\n")
	contents, err := os.Open(f.snapshot())
	if err != nil {
		t.Fatal(err)
	}
	defer contents.Close()
	want, err := readMirrorArchive(f.ctx, contents, f.mirror.excludes)
	if err != nil {
		t.Fatal(err)
	}
	root, err := os.Open(f.repo)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	f.mirror.review, err = f.mirror.direnvReview(f.ctx, root, contents, want)
	if err != nil || f.mirror.review.all {
		t.Fatalf("policy = %+v, error = %v", f.mirror.review, err)
	}
	ctx := &onFirstRead{Context: f.ctx, run: func() {
		writeMirrorFile(t, f.repo, ".envrc", "source_env ./settings\n")
	}}
	if err := f.mirror.verifyDirenv(ctx, root, true); !errors.Is(err, errDirenvChanged) {
		t.Fatalf("a save during the listing went unnoticed: %v", err)
	}
}

// 親ディレクトリの .envrc がシンボリックリンク経由で作業ツリーのファイルを読む
// 場合、公開の前にリンクを付け替えられたら気づく。
func TestMirrorNoticesRetargetedParentEnvrcLink(t *testing.T) {
	f := newMirrorFixture(t)
	root := f.git("rev-parse", "--show-toplevel")
	parent := filepath.Dir(root)
	writeMirrorFile(t, f.repo, "sub/other", "unchanged\n")
	link := filepath.Join(parent, "link")
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	writeMirrorFile(t, parent, ".envrc", "source_env link/settings\n")
	f.start()
	writeMirrorFile(t, f.vm, "sub/settings", "# proposed\n")
	archive := f.snapshot()
	retargeted := false
	ctx := publicationContext{f.ctx, func() {
		staged, err := filepath.Glob(filepath.Join(f.repo, "sub", ".avi-sync-*"))
		if err != nil {
			t.Fatal(err)
		}
		if retargeted || len(staged) == 0 {
			return
		}
		// 親の .envrc の読み込み先を、公開しようとしている sub/settings に向ける。
		retargeted = true
		if err := errors.Join(os.Remove(link), os.Symlink(filepath.Join(root, "sub"), link)); err != nil {
			t.Fatal(err)
		}
	}}
	pending, err := f.mirror.Apply(ctx, archive)
	if !retargeted || err != nil || !slices.Equal(pending, []string{"sub/settings"}) {
		t.Fatalf("retargeted = %v, pending = %v, error = %v", retargeted, pending, err)
	}
	if _, err := os.Lstat(filepath.Join(f.repo, "sub", "settings")); !os.IsNotExist(err) {
		t.Fatalf("unreviewed direnv dependency appeared on host: %v", err)
	}
}

// 作業ツリーの中にある別のリポジトリ（入れ子のチェックアウト）の .envrc も調べる。
// git ls-files はその中を列挙しない。
func TestMirrorReviewsEnvrcInNestedCheckout(t *testing.T) {
	for _, tc := range []struct {
		name, envrc string
		pending     []string
	}{
		{"loads a worktree file through a link", "source_env up/settings\n", []string{"settings"}},
		{"unknown dependencies", "use flake\n", []string{"settings", "z.txt"}},
		{"own files only", "source_env ./local\n", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMirrorFixture(t)
			f.start()
			// スナップショットは入れ子のリポジトリを扱わないので、開始後に作る。
			nested := filepath.Join(f.repo, "nested")
			if err := os.Mkdir(nested, 0o700); err != nil {
				t.Fatal(err)
			}
			if _, err := gitOutput(f.ctx, nested, io.Discard, "init", "--quiet", "--template="); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("..", filepath.Join(nested, "up")); err != nil {
				t.Fatal(err)
			}
			writeMirrorFile(t, nested, "local", "# local\n")
			writeMirrorFile(t, nested, ".envrc", tc.envrc)
			writeMirrorFile(t, f.vm, "settings", "# proposed\n")
			writeMirrorFile(t, f.vm, "z.txt", "ordinary\n")
			f.apply(tc.pending...)
			if tc.pending != nil {
				if _, err := os.Lstat(filepath.Join(f.repo, "settings")); !os.IsNotExist(err) {
					t.Fatalf("unreviewed dependency appeared on host: %v", err)
				}
			}
		})
	}
}
