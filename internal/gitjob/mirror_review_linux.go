package gitjob

import (
	"archive/tar"
	"bufio"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"unicode"
	"unicode/utf8"
)

// ErrReviewChanged means a pending pair changed before its diff could be saved.
var ErrReviewChanged = errors.New("file changed since the conflict was reported")

// WriteConflictDiff compares the worktree and VM versions last reported as
// pending. Callers must discard the output on failure, including stale inputs.
func (m *Mirror) WriteConflictDiff(ctx context.Context, archive string, w io.Writer) error {
	source, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer source.Close()
	entries, held, err := readMirrorSnapshot(ctx, source, m.excludes)
	if err != nil {
		return err
	}
	root, err := os.Open(m.root)
	if err != nil {
		return err
	}
	defer root.Close()
	dir, err := os.MkdirTemp(filepath.Dir(archive), "review-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	for _, name := range m.conflicts() {
		if excludedFromSession(name, held) {
			// VM の版はスナップショットにない。保留したまま、その旨だけを示す。
			if _, err := fmt.Fprintf(w, "\n%q\nVM: inside a submodule or nested repository; its version is not available\n", name); err != nil {
				return err
			}
			continue
		}
		if err := m.writeFileDiff(ctx, root, source, entries[name], name, dir, w); err != nil {
			return fmt.Errorf("review %q: %w", name, err)
		}
	}
	return ctx.Err()
}

func (m *Mirror) writeFileDiff(ctx context.Context, root, archive *os.File, entry mirrorEntry, name, dir string, w io.Writer) error {
	// Only fixed, regular files are inputs to git diff. Symlink targets
	// are displayed separately so they can always be quoted safely.
	hostFile, err := os.OpenFile(filepath.Join(dir, "worktree"), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	host, err := m.observeHostTo(ctx, root, name, hostFile)
	if err := errors.Join(err, hostFile.Close()); err != nil {
		return err
	}
	if (mirrorConflict{host, entry.version}) != m.pending[name] {
		return ErrReviewChanged
	}
	if _, err := fmt.Fprintf(w, "\n%q\nWorktree: %s\nVM: %s\n", name, reviewVersion(host), reviewVersion(entry.version)); err != nil {
		return err
	}
	if host.kind == '!' || (host.kind != tar.TypeReg && entry.version.kind != tar.TypeReg) {
		return nil
	}

	vmPath := filepath.Join(dir, "vm")
	if entry.version.kind == tar.TypeReg {
		f, err := os.OpenFile(vmPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
		if err != nil {
			return err
		}
		h := sha256.New()
		data := io.NewSectionReader(archive, entry.offset, entry.size)
		_, err = io.Copy(io.MultiWriter(f, h), snapshotReader{ctx, data})
		if err := errors.Join(err, f.Close()); err != nil {
			return err
		}
		if [sha256.Size]byte(h.Sum(nil)) != entry.version.digest {
			return errors.New("snapshot contents changed during review")
		}
	}

	inputs := []string{"worktree", "vm"}
	for i, version := range []fileVersion{host, entry.version} {
		if version.kind != tar.TypeReg {
			inputs[i] = os.DevNull
			continue
		}
		text, err := reviewText(ctx, filepath.Join(dir, inputs[i]))
		if err != nil {
			return err
		}
		if !text {
			_, err = io.WriteString(w, "Binary or non-printable contents omitted.\n")
			return err
		}
	}
	// Do not discover a repository above the scratch directory or use the
	// user's diff helpers, attributes, configuration or pager.
	parent, err := filepath.Abs(filepath.Dir(dir))
	if err != nil {
		return err
	}
	// 出力先へ書けなくても、git diff --no-index は差分ありと同じ 1 で終わることが
	// ある。書き込みの失敗はここで記録し、終了コードより先に返す。
	out := &recordingWriter{w: w}
	err = runGit(ctx, dir, []string{"GIT_CEILING_DIRECTORIES=" + parent}, out, m.log,
		"--no-pager", "diff", "--no-index", "--no-ext-diff", "--no-textconv", "--no-color",
		"--no-renames", "--", inputs[0], inputs[1])
	if out.err != nil {
		return out.err
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return nil // git diff --no-index returns 1 for differences.
	}
	return err
}

// recordingWriter は、最初の書き込みエラーを記録する。exec.Cmd に *os.File
// 以外を渡すと、子プロセスはパイプに書くので、出力先のエラーを Go の側で捉えられる。
type recordingWriter struct {
	w   io.Writer
	err error
}

func (r *recordingWriter) Write(data []byte) (int, error) {
	if r.err != nil {
		return 0, r.err
	}
	n, err := r.w.Write(data)
	if err == nil && n != len(data) {
		err = io.ErrShortWrite
	}
	r.err = err
	return n, err
}

func reviewVersion(v fileVersion) string {
	switch v.kind {
	case '!':
		return "path unavailable for reflection"
	case 0:
		return "missing"
	case tar.TypeSymlink:
		return fmt.Sprintf("symbolic link to %q (target SHA-256 %x)", v.target, sha256.Sum256([]byte(v.target)))
	default:
		return fmt.Sprintf("regular file (execute bits %03o, SHA-256 %x)", v.executable, v.digest)
	}
}

func reviewText(ctx context.Context, name string) (bool, error) {
	f, err := os.Open(name)
	if err != nil {
		return false, err
	}
	defer f.Close()
	r := bufio.NewReader(snapshotReader{ctx, f})
	for {
		c, size, err := r.ReadRune()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return true, nil
			}
			return false, err
		}
		switch c {
		case '\n', '\t':
		case '\r':
			// A CRLF is a normal line ending; a bare CR rewrites a terminal line.
			// 次のバイトを読めなければ、比較できなかったとして返す。
			next, err := r.Peek(1)
			if err != nil && !errors.Is(err, io.EOF) {
				return false, err
			}
			if len(next) == 0 || next[0] != '\n' {
				return false, nil
			}
		default:
			if (c == utf8.RuneError && size == 1) || unicode.IsControl(c) || unicode.Is(unicode.Bidi_Control, c) {
				return false, nil
			}
		}
	}
}
