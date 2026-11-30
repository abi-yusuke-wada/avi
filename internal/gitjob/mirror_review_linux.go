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
	entries, err := readMirrorArchive(ctx, source, m.excludes)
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
		if err := m.writeFileDiff(ctx, root, source, entries[name], name, dir, w); err != nil {
			return fmt.Errorf("review %q: %w", name, err)
		}
	}
	return ctx.Err()
}

func (m *Mirror) writeFileDiff(ctx context.Context, root, archive *os.File, entry mirrorEntry, name, dir string, w io.Writer) error {
	// Only these two fixed, regular files are inputs to git diff. In particular
	// a symlink is reviewed as its target string, and a .gitattributes file
	// cannot configure the diff driver.
	hostFile, err := os.OpenFile(filepath.Join(dir, "worktree"), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	host, err := m.observeHostTo(ctx, root, name, hostFile)
	if err == nil && host.kind == tar.TypeSymlink {
		_, err = io.WriteString(hostFile, host.target)
	}
	if err := errors.Join(err, hostFile.Close()); err != nil {
		return err
	}
	if (mirrorConflict{host, entry.version}) != m.pending[name] {
		return ErrReviewChanged
	}
	if _, err := fmt.Fprintf(w, "\n%q\nWorktree: %s\nVM: %s\n", name, reviewVersion(host), reviewVersion(entry.version)); err != nil {
		return err
	}
	if host.kind == '!' {
		return nil
	}

	vmPath := filepath.Join(dir, "vm")
	switch entry.version.kind {
	case tar.TypeReg:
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
	case tar.TypeSymlink:
		if err := os.WriteFile(vmPath, []byte(entry.version.target), 0600); err != nil {
			return err
		}
	}

	inputs := []string{"worktree", "vm"}
	for i, version := range []fileVersion{host, entry.version} {
		if version.kind == 0 {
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
	err = runGit(ctx, dir, []string{"GIT_CEILING_DIRECTORIES=" + parent}, w, m.log,
		"--no-pager", "diff", "--no-index", "--no-ext-diff", "--no-textconv", "--no-color",
		"--no-renames", "--", inputs[0], inputs[1])
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return nil // git diff --no-index returns 1 for differences.
	}
	return err
}

func reviewVersion(v fileVersion) string {
	switch v.kind {
	case '!':
		return "path unavailable for reflection"
	case 0:
		return "missing"
	case tar.TypeSymlink:
		return fmt.Sprintf("symbolic link (target SHA-256 %x)", sha256.Sum256([]byte(v.target)))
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
			next, _ := r.Peek(1)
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
