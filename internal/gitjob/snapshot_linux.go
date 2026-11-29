package gitjob

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
)

// Snapshot archives the source repository's current working files, including
// tracked files and unignored untracked files. Git metadata and recognized
// credential paths are excluded. The source index and worktree are untouched.
func Snapshot(ctx context.Context, dir, archivePath string, log io.Writer) (err error) {
	top, err := gitOutput(ctx, dir, log, "rev-parse", "--show-toplevel")
	if err != nil {
		return fmt.Errorf("find repository root: %w", err)
	}
	names, err := snapshotNames(ctx, top, log)
	if err != nil {
		return err
	}
	root, err := os.Open(top)
	if err != nil {
		return fmt.Errorf("open repository root: %w", err)
	}
	defer root.Close()

	archive, err := os.OpenFile(archivePath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("create repository snapshot: %w", err)
	}
	writer := tar.NewWriter(archive)
	defer func() {
		err = errors.Join(err, writer.Close(), archive.Close())
		if err != nil {
			os.Remove(archivePath)
		}
	}()
	for _, name := range names {
		if err := archiveFile(ctx, writer, root, name); err != nil {
			return fmt.Errorf("snapshot %q: %w", name, err)
		}
	}
	return ctx.Err()
}

func snapshotNames(ctx context.Context, root string, log io.Writer) ([]string, error) {
	tracked, err := gitOutput(ctx, root, log, "ls-files", "--stage", "-z")
	if err != nil {
		return nil, fmt.Errorf("list tracked files: %w", err)
	}
	// Respect global ignore rules while limiting this command to listing names.
	list := exec.CommandContext(ctx, "git", "-c", "core.fsmonitor=false", "-c", "core.hooksPath=/dev/null",
		"ls-files", "--others", "--exclude-standard", "-z")
	list.Dir, list.Stderr = root, log
	for _, variable := range os.Environ() {
		if !strings.HasPrefix(variable, "GIT_") || strings.HasPrefix(variable, "GIT_CONFIG_GLOBAL=") {
			list.Env = append(list.Env, variable)
		}
	}
	untracked, err := list.Output()
	if err != nil {
		return nil, fmt.Errorf("list untracked files: %w", err)
	}
	files := make(map[string]struct{})
	for _, entry := range strings.Split(strings.TrimSuffix(tracked, "\x00"), "\x00") {
		if entry == "" {
			continue
		}
		metadata, name, ok := strings.Cut(entry, "\t")
		if !ok {
			return nil, errors.New("invalid tracked file from Git")
		}
		if excludedSnapshotPath(name) {
			continue
		}
		if strings.HasPrefix(metadata, "160000 ") {
			return nil, fmt.Errorf("snapshot does not support submodule %q", name)
		}
		files[name] = struct{}{}
	}
	for _, name := range strings.Split(strings.TrimSuffix(string(untracked), "\x00"), "\x00") {
		if name != "" && !excludedSnapshotPath(name) {
			if strings.HasSuffix(name, "/") {
				return nil, fmt.Errorf("snapshot does not support nested repository %q", name)
			}
			files[name] = struct{}{}
		}
	}
	names := make([]string, 0, len(files))
	for name := range files {
		if err := checkSnapshotPath(name); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	sort.Strings(names)
	return names, nil
}

func archivedMode(mode fs.FileMode) int64 {
	return int64(0o600 | (mode.Perm() & 0o111))
}

func archiveFile(ctx context.Context, writer *tar.Writer, root *os.File, name string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	parent, err := openSnapshotParent(root, name)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return nil // A tracked parent directory was removed or replaced.
	}
	if err != nil {
		return err
	}
	if parent != root {
		defer parent.Close()
	}
	// Resolve the final entry relative to the open directory without following
	// symlinked ancestors, even if the host worktree changes during the copy.
	source := fmt.Sprintf("/proc/self/fd/%d/%s", parent.Fd(), path.Base(name))
	info, err := os.Lstat(source)
	if errors.Is(err, fs.ErrNotExist) {
		return nil // A tracked file was removed from the worktree.
	}
	if err != nil {
		return err
	}
	if info.IsDir() {
		return nil // A tracked file was replaced with a directory.
	}
	switch {
	case info.Mode()&os.ModeSymlink != 0:
		target, err := os.Readlink(source)
		if err != nil {
			return err
		}
		if err := checkSnapshotLink(name, target); err != nil {
			return err
		}
		return writer.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeSymlink, Mode: 0o777, Linkname: target})
	case !info.Mode().IsRegular():
		return fmt.Errorf("unsupported file type %s", info.Mode().Type())
	}
	file, err := os.OpenFile(source, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil {
		return err
	}
	if !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		return errors.New("file changed while taking snapshot")
	}
	if err := writer.WriteHeader(&tar.Header{
		Name: name, Typeflag: tar.TypeReg, Size: opened.Size(), Mode: archivedMode(opened.Mode()),
	}); err != nil {
		return err
	}
	_, err = io.CopyN(writer, snapshotReader{ctx: ctx, reader: file}, opened.Size())
	return err
}

func openSnapshotParent(root *os.File, name string) (*os.File, error) {
	parent := root
	dir := path.Dir(name)
	if dir == "." {
		return parent, nil
	}
	for _, part := range strings.Split(dir, "/") {
		fd, err := syscall.Openat(int(parent.Fd()), part, syscall.O_RDONLY|syscall.O_CLOEXEC|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
		if parent != root {
			parent.Close()
		}
		if err != nil {
			return nil, err
		}
		parent = os.NewFile(uintptr(fd), part)
	}
	return parent, nil
}

// RestoreSnapshot restores a snapshot into a new directory and commits the
// imported contents as the baseline for a later Diff. Source history is not
// needed to compare VM edits against the user's starting files. The caller
// owns the checkout directory and removes it after use, including on error.
func RestoreSnapshot(ctx context.Context, archivePath, checkout string, log io.Writer) (string, error) {
	archive, err := os.Open(archivePath)
	if err != nil {
		return "", fmt.Errorf("open repository snapshot: %w", err)
	}
	defer archive.Close()
	if err := os.Mkdir(checkout, 0o700); err != nil {
		return "", fmt.Errorf("create snapshot checkout: %w", err)
	}
	if err := extractSnapshot(ctx, archive, checkout); err != nil {
		return "", fmt.Errorf("restore repository snapshot: %w", err)
	}
	if err := runGit(ctx, checkout, "", log, log, "init", "--quiet", "--template="); err != nil {
		return "", fmt.Errorf("initialize snapshot checkout: %w", err)
	}
	if err := runGit(ctx, checkout, "", log, log, "add", "--force", "--all", "--", "."); err != nil {
		return "", fmt.Errorf("stage snapshot baseline: %w", err)
	}
	if err := runGit(ctx, checkout, "", log, log,
		"-c", "user.name=Avi", "-c", "user.email=avi@example.invalid", "-c", "commit.gpgSign=false",
		"commit", "--quiet", "--allow-empty", "-m", "Avi workspace snapshot"); err != nil {
		return "", fmt.Errorf("commit snapshot baseline: %w", err)
	}
	return gitOutput(ctx, checkout, log, "rev-parse", "--verify", "HEAD")
}

func extractSnapshot(ctx context.Context, archive io.Reader, checkout string) error {
	reader := tar.NewReader(snapshotReader{ctx: ctx, reader: archive})
	type link struct{ name, target string }
	var links []link
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		if err := checkSnapshotPath(header.Name); err != nil {
			return err
		}
		destination := filepath.Join(checkout, header.Name)
		if err := os.MkdirAll(filepath.Dir(destination), 0o700); err != nil {
			return err
		}
		switch header.Typeflag {
		case tar.TypeReg, tar.TypeRegA:
			if err := extractSnapshotFile(reader, destination, fs.FileMode(header.Mode)); err != nil {
				return fmt.Errorf("extract %q: %w", header.Name, err)
			}
		case tar.TypeSymlink:
			if err := checkSnapshotLink(header.Name, header.Linkname); err != nil {
				return fmt.Errorf("extract %q: %w", header.Name, err)
			}
			links = append(links, link{destination, header.Linkname})
		default:
			return fmt.Errorf("unsupported archive entry type %d for %q", header.Typeflag, header.Name)
		}
	}
	// Defer creating every symlink until files and directories are in place,
	// so a symlink cannot redirect archive extraction to a different directory.
	for _, link := range links {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := os.Symlink(link.target, link.name); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func extractSnapshotFile(reader io.Reader, destination string, mode fs.FileMode) error {
	file, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_EXCL, fs.FileMode(archivedMode(mode)))
	if err != nil {
		return err
	}
	_, err = io.Copy(file, reader)
	return errors.Join(err, file.Close())
}

func checkSnapshotPath(name string) error {
	if name == "" || name == "." || name == ".." || path.IsAbs(name) || path.Clean(name) != name || strings.HasPrefix(name, "../") {
		return fmt.Errorf("invalid snapshot path %q", name)
	}
	if excludedSnapshotPath(name) {
		return fmt.Errorf("excluded snapshot path %q", name)
	}
	return nil
}

func checkSnapshotLink(name, target string) error {
	resolved := path.Clean(path.Join(path.Dir(name), target))
	if target == "" || path.IsAbs(target) || resolved == ".." || strings.HasPrefix(resolved, "../") {
		return fmt.Errorf("symlink target %q is outside the snapshot", target)
	}
	// A parent component after an ordinary component could traverse above
	// the checkout if that earlier component is itself a symlink.
	seenName := false
	for _, part := range strings.Split(target, "/") {
		switch part {
		case "", ".":
		case "..":
			if seenName {
				return fmt.Errorf("symlink target %q traverses a parent after a path segment", target)
			}
		default:
			seenName = true
		}
	}
	return nil
}

func excludedSnapshotPath(name string) bool {
	parts := strings.Split(strings.ToLower(name), "/")
	for _, part := range parts {
		switch part {
		case ".git", ".git-credentials", ".netrc", ".credentials.json", ".claude.json", "secrets", ".secrets", ".aws", ".ssh", ".kube", ".gnupg":
			return true
		}
		if strings.HasPrefix(part, ".env.") || strings.HasSuffix(part, ".env") || strings.HasSuffix(part, ".key") ||
			strings.HasSuffix(part, ".pem") || strings.HasSuffix(part, ".p12") {
			return true
		}
	}
	base := parts[len(parts)-1]
	return len(parts) > 1 && ((base == "auth.json" && parts[len(parts)-2] == ".codex") ||
		(base == "config.json" && parts[len(parts)-2] == ".docker") ||
		(base == "hosts.yml" && parts[len(parts)-2] == "gh"))
}

type snapshotReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r snapshotReader) Read(buffer []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(buffer)
}
