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
	"time"
)

func TestMirrorReviewsLiteralDirenvDependencies(t *testing.T) {
	f := newMirrorFixture(t)
	writeMirrorFile(t, f.repo, ".gitignore", ".envrc\n")
	writeMirrorFile(t, f.repo, "tools/settings", "source_env_if_exists './more'\n")
	writeMirrorFile(t, f.repo, "tools/more", "# original\n")
	f.start()
	// セッションの開始後にエディターが作り、Git が無視するファイル。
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
	pending, _, err := f.mirror.Apply(ctx, archive)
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
	pending, _, err := f.mirror.Apply(ctx, archive)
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
	if err := f.mirror.checkBeforePublishing(ctx, root, "settings", true, true); !errors.Is(err, errDirenvChanged) {
		t.Fatalf("a save during the listing went unnoticed: %v", err)
	}
}

// 公開直前の確認は、.envrc の一覧の後に無視の判定と Gitlink の確認を行う。一覧を
// 取っている間にパスが Gitlink としてステージされても見逃さない。
func TestCheckBeforePublishingRechecksGitlinkAfterListing(t *testing.T) {
	f := newMirrorFixture(t)
	writeMirrorFile(t, f.repo, ".envrc", "# no dependencies\n")
	f.start()
	writeMirrorFile(t, f.vm, "module", "VM\n")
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
		f.git("update-index", "--add", "--cacheinfo", "160000,"+strings.Repeat("1", 40)+",module")
	}}
	if err := f.mirror.checkBeforePublishing(ctx, root, "module", true, true); !errors.Is(err, errHostChanged) {
		t.Fatalf("a gitlink staged during the listing went unnoticed: %v", err)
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
	pending, _, err := f.mirror.Apply(ctx, archive)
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

// 公開のたびの .envrc の確認は、作業ツリー全体ではなく、変わったディレクトリ
// だけを読み直す。新しいディレクトリの下にできた .envrc も見つける。
func TestEnvrcScanRereadsOnlyChangedDirectories(t *testing.T) {
	original := racySlack
	racySlack = 20 * time.Millisecond
	t.Cleanup(func() { racySlack = original })
	f := newMirrorFixture(t)
	for i := range 20 {
		writeMirrorFile(t, f.repo, fmt.Sprintf("dir%d/sub/file", i), "x")
	}
	f.start()
	time.Sleep(100 * time.Millisecond)
	scan, err := f.mirror.newEnvrcScan(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	full := scan.reads
	time.Sleep(100 * time.Millisecond)
	scan.reads = 0
	if err := f.mirror.refreshEnvrcScan(f.ctx, scan); err != nil || scan.reads != 0 {
		t.Fatalf("unchanged worktree reread %d of %d directories: %v", scan.reads, full, err)
	}
	writeMirrorFile(t, f.repo, "dir7/sub/.envrc", "# new\n")
	writeMirrorFile(t, f.repo, "dir3/new/deep/.envrc", "# new\n")
	scan.reads = 0
	if err := f.mirror.refreshEnvrcScan(f.ctx, scan); err != nil {
		t.Fatal(err)
	}
	if !scan.names["dir7/sub/.envrc"] || !scan.names["dir3/new/deep/.envrc"] || scan.reads > 4 {
		t.Fatalf("found %v after rereading %d of %d directories", scan.sortedNames(), scan.reads, full)
	}
}

// 消えたディレクトリや置き換わったディレクトリの記録は、まとめて外す。置き換わった
// ディレクトリの下はたどり直す。外している間もキャンセルを確かめる。
func TestEnvrcScanForgetsRemovedDirectoriesTogether(t *testing.T) {
	original := racySlack
	racySlack = 20 * time.Millisecond
	t.Cleanup(func() { racySlack = original })
	f := newMirrorFixture(t)
	for i := range 10 {
		writeMirrorFile(t, f.repo, fmt.Sprintf("gone%d/sub/.envrc", i), "# removed\n")
	}
	writeMirrorFile(t, f.repo, "replaced/sub/file", "x")
	f.start()
	time.Sleep(100 * time.Millisecond)
	scan, err := f.mirror.newEnvrcScan(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	for i := range 10 {
		if err := os.RemoveAll(filepath.Join(f.repo, fmt.Sprintf("gone%d", i))); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.RemoveAll(filepath.Join(f.repo, "replaced")); err != nil {
		t.Fatal(err)
	}
	writeMirrorFile(t, f.repo, "replaced/other/.envrc", "# new\n")
	if err := f.mirror.refreshEnvrcScan(f.ctx, scan); err != nil {
		t.Fatal(err)
	}
	for _, records := range []map[string]bool{scan.names, scan.unreadable} {
		for name := range records {
			if strings.HasPrefix(name, "gone") || name == "replaced/sub" {
				t.Fatalf("kept a record of removed %q", name)
			}
		}
	}
	for name := range scan.dirs {
		if strings.HasPrefix(name, "gone") || name == "replaced/sub" {
			t.Fatalf("kept a record of removed directory %q", name)
		}
	}
	if !scan.names["replaced/other/.envrc"] {
		t.Fatalf("missed .envrc in a replaced directory: %v", scan.sortedNames())
	}
	canceled, cancel := context.WithCancel(f.ctx)
	cancel()
	if err := scan.forget(canceled, map[string]bool{"replaced": true}); !errors.Is(err, context.Canceled) {
		t.Fatalf("forget after cancellation: %v", err)
	}
}

// 変わったディレクトリを読み直す直前に、別のディレクトリに置き換わったら、既知の
// 子も別物かもしれない。読んだ内容は信用せず、ポリシーを作り直させる。
func TestEnvrcScanRejectsDirectoryReplacedBeforeReread(t *testing.T) {
	original := racySlack
	racySlack = 20 * time.Millisecond
	t.Cleanup(func() { racySlack = original })
	f := newMirrorFixture(t)
	writeMirrorFile(t, f.repo, "d/sub/file", "x")
	f.start()
	time.Sleep(100 * time.Millisecond)
	scan, err := f.mirror.newEnvrcScan(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	writeMirrorFile(t, f.repo, "d/added", "x")
	// 状態の確認で記録の数だけ ctx.Err() を呼んだ後、d を読み直す直前に置き換える。
	calls, replaced := 0, false
	ctx := publicationContext{f.ctx, func() {
		calls++
		if calls == len(scan.dirs)+1 {
			replaced = true
			d := filepath.Join(f.repo, "d")
			if err := os.Rename(d, d+"-old"); err != nil {
				t.Fatal(err)
			}
			writeMirrorFile(t, f.repo, "d/sub/.envrc", "use flake\n")
		}
	}}
	if err := f.mirror.refreshEnvrcScan(ctx, scan); !errors.Is(err, errDirenvChanged) || !replaced {
		t.Fatalf("reread of a replaced directory: replaced %v, %v", replaced, err)
	}
}

// 変わったディレクトリを読み直す直前に、状態を確かめ終えた既知の子が別の
// ディレクトリに置き換わったら、親が同じでも、ポリシーを作り直させる。
func TestEnvrcScanRejectsKnownChildReplacedBeforeParentReread(t *testing.T) {
	original := racySlack
	racySlack = 20 * time.Millisecond
	t.Cleanup(func() { racySlack = original })
	f := newMirrorFixture(t)
	writeMirrorFile(t, f.repo, "d/sub/file", "x")
	f.start()
	time.Sleep(100 * time.Millisecond)
	scan, err := f.mirror.newEnvrcScan(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	writeMirrorFile(t, f.repo, "d/added", "x")
	// 状態の確認で記録の数だけ ctx.Err() を呼んだ後、d を読み直す直前に d/sub を
	// 置き換える。
	calls, replaced := 0, false
	ctx := publicationContext{f.ctx, func() {
		calls++
		if calls == len(scan.dirs)+1 {
			replaced = true
			sub := filepath.Join(f.repo, "d", "sub")
			if err := os.Rename(sub, filepath.Join(f.repo, "elsewhere")); err != nil {
				t.Fatal(err)
			}
			writeMirrorFile(t, f.repo, "d/sub/.envrc", "use flake\n")
		}
	}}
	if err := f.mirror.refreshEnvrcScan(ctx, scan); !errors.Is(err, errDirenvChanged) || !replaced {
		t.Fatalf("reread with a replaced known child: replaced %v, %v", replaced, err)
	}
}

// 親を読み直す前に、状態を確かめ終えた既知の子に .envrc が足されても、子は同じ
// ディレクトリのまま。その変化も見落とさずに読み直す。
func TestEnvrcScanRereadsKnownChildChangedBeforeParentReread(t *testing.T) {
	original := racySlack
	racySlack = 20 * time.Millisecond
	t.Cleanup(func() { racySlack = original })
	f := newMirrorFixture(t)
	writeMirrorFile(t, f.repo, "d/sub/file", "x")
	f.start()
	time.Sleep(100 * time.Millisecond)
	scan, err := f.mirror.newEnvrcScan(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	writeMirrorFile(t, f.repo, "d/added", "x")
	// 状態の確認で記録の数だけ ctx.Err() を呼んだ後、d を読み直す直前に
	// d/sub/.envrc を足す。
	calls, added := 0, false
	ctx := publicationContext{f.ctx, func() {
		calls++
		if calls == len(scan.dirs)+1 {
			added = true
			writeMirrorFile(t, f.repo, "d/sub/.envrc", "use flake\n")
		}
	}}
	if err := f.mirror.refreshEnvrcScan(ctx, scan); err != nil || !added {
		t.Fatalf("reread with a changed known child: added %v, %v", added, err)
	}
	if !scan.names["d/sub/.envrc"] {
		t.Fatalf("the .envrc added to a known child was missed: %v", scan.sortedNames())
	}
}

// 成果物の保存先を作業ツリーの中にしても、そこに置いた .envrc は direnv の探索に
// 入れる。その依存先はたどらないので、VM の変更をすべて確認させる。
func TestMirrorReviewsAllForEnvrcInOutputDirectory(t *testing.T) {
	f := newMirrorFixture(t)
	writeMirrorFile(t, f.repo, ".gitignore", "out/\n")
	writeMirrorFile(t, f.repo, "settings", "# original\n")
	writeMirrorFile(t, f.repo, "out/run.log", "")
	f.start()
	var err error
	f.mirror, err = NewMirror(f.ctx, f.repo, f.baseline, io.Discard, filepath.Join(f.repo, "out"))
	if err != nil {
		t.Fatal(err)
	}
	f.mirror.DirenvSearchStop = filepath.Dir(filepath.Dir(f.git("rev-parse", "--show-toplevel")))
	writeMirrorFile(t, f.repo, "out/.envrc", "source_env ../settings\n")
	writeMirrorFile(t, f.vm, "settings", "# proposed\n")
	f.apply("settings")
	checkMirrorFile(t, f.repo, "settings", "# original\n")
}

// 再検査で、消えたとは言えないエラーが出たディレクトリは、記録を消さずに読めない
// ものとして扱う。公開の前の確認は、作業ツリーを走査し直したポリシーを求める。
func TestEnvrcScanKeepsDirectoryWithUncertainError(t *testing.T) {
	f := newMirrorFixture(t)
	f.start()
	scan, err := f.mirror.newEnvrcScan(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	// NUL を含むパスの Lstat は EINVAL で失敗する。I/O エラーの代わりに使う。
	const bad = "bad\x00dir"
	scan.dirs[bad] = dirState{}
	scan.names[bad+"/.envrc"] = true
	f.mirror.review = hostReviewPolicy{paths: map[string]bool{}, scan: scan, listed: scan.sortedNames()}
	if err := f.mirror.verifyEnvrcSet(f.ctx); !errors.Is(err, errDirenvChanged) {
		t.Fatalf("verification with an uncertain directory: %v", err)
	}
	if _, kept := scan.dirs[bad]; !kept || !scan.unreadable[bad] || !scan.names[bad+"/.envrc"] {
		t.Fatalf("records after an uncertain error: dir kept %v, unreadable %v, names %v", kept, scan.unreadable[bad], scan.sortedNames())
	}
}

// 入ることはできても中を一覧できないディレクトリには、direnv が読む .envrc が
// あるかもしれない。依存先が分からないので、すべての変更を確認の対象にする。
// 入ることもできないディレクトリの .envrc は、direnv も読めない。
func TestMirrorReviewsAllWhenEnvrcDirectoryCannotBeListed(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can list every directory")
	}
	for _, tc := range []struct {
		name    string
		mode    os.FileMode
		pending []string
	}{
		{"searchable", 0o100, []string{"z.txt"}},
		{"closed", 0, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMirrorFixture(t)
			f.start()
			writeMirrorFile(t, f.repo, "locked/sub/.envrc", "use flake\n")
			locked := filepath.Join(f.repo, "locked")
			if err := os.Chmod(locked, tc.mode); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { os.Chmod(locked, 0o700) })
			writeMirrorFile(t, f.vm, "z.txt", "ordinary\n")
			f.apply(tc.pending...)
		})
	}
}

// 親ディレクトリの .envrc が作業ツリー内のシンボリックリンクを経由してファイルを
// 読む場合、そのリンクを VM の変更で書き換えさせない。
func TestMirrorProtectsLinksOnParentEnvrcPath(t *testing.T) {
	f := newMirrorFixture(t)
	root := f.git("rev-parse", "--show-toplevel")
	writeMirrorFile(t, f.repo, "real/settings", "# reviewed\n")
	writeMirrorFile(t, f.repo, "other/settings", "# not reviewed\n")
	if err := os.Symlink("real", filepath.Join(f.repo, "link")); err != nil {
		t.Fatal(err)
	}
	writeMirrorFile(t, filepath.Dir(root), ".envrc", "source_env "+filepath.Base(root)+"/link/settings\n")
	f.start()
	// VM はリンクを other に向け直す。
	if err := errors.Join(os.Remove(filepath.Join(f.vm, "link")), os.Symlink("other", filepath.Join(f.vm, "link"))); err != nil {
		t.Fatal(err)
	}
	f.apply("link")
	if target, err := os.Readlink(filepath.Join(f.repo, "link")); err != nil || target != "real" {
		t.Fatalf("link on the direnv path = %q, %v", target, err)
	}
}
