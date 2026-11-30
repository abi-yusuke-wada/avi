package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"avi/internal/gitjob"
	"avi/internal/vmproto"
)

type liveGuest interface {
	Run(context.Context, string) (vmproto.Result, error)
	Snapshot(context.Context, io.Writer) error
	Verify(context.Context, string, string) (vmproto.Result, error)
}

// The VM tool bridge serializes requests. Each completed command publishes
// its file changes before Claude receives the result, including failed commands.
type liveWorktree struct {
	guest       liveGuest
	mirror      *gitjob.Mirror
	dir         string
	scratch     string
	out         string
	log         io.Writer
	reviewReady bool // The pending versions have a published review artifact.
}

func (w *liveWorktree) Run(ctx context.Context, command string) (vmproto.Result, error) {
	if w.mirror.HasConflicts() {
		// A manual edit in the user's editor may already have resolved it.
		// Otherwise hold the next VM command until the user chooses a version.
		if err := w.publish(ctx); err != nil {
			return vmproto.Result{}, err
		}
	}
	result, err := w.guest.Run(ctx, command)
	return result, errors.Join(err, w.publish(ctx))
}

func (w *liveWorktree) Verify(ctx context.Context, command string) (vmproto.Result, error) {
	if err := w.publish(ctx); err != nil {
		return vmproto.Result{}, err
	}
	if command == "" {
		return vmproto.Result{Output: "No pending file conflicts."}, nil
	}
	dir, err := os.MkdirTemp(w.scratch, "verify-")
	if err != nil {
		return vmproto.Result{}, err
	}
	defer os.RemoveAll(dir)
	archive := filepath.Join(dir, "worktree.tar")
	if err := gitjob.Snapshot(ctx, w.dir, archive, w.log, w.scratch, w.out); err != nil {
		return vmproto.Result{}, fmt.Errorf("snapshot worktree for verification: %w", err)
	}
	result, err := w.guest.Verify(ctx, archive, command)
	if err != nil || ctx.Err() != nil {
		return result, errors.Join(err, ctx.Err())
	}
	// The editor can save again while tests run in the independent checkout.
	// Only report a current result if the tested inputs still match.
	current := filepath.Join(dir, "after-tests.tar")
	if err := gitjob.Snapshot(ctx, w.dir, current, w.log, w.scratch, w.out); err != nil {
		return result, fmt.Errorf("recheck worktree after verification: %w", err)
	}
	before, err := fileDigest(archive)
	if err != nil {
		return result, err
	}
	after, err := fileDigest(current)
	if err == nil && before != after {
		err = errors.New("the worktree changed during verification; the test result applies to an earlier version")
	}
	return result, err
}

func fileDigest(path string) ([sha256.Size]byte, error) {
	var digest [sha256.Size]byte
	f, err := os.Open(path)
	if err != nil {
		return digest, err
	}
	defer f.Close()
	h := sha256.New()
	_, err = io.Copy(h, f)
	copy(digest[:], h.Sum(nil))
	return digest, err
}

func (w *liveWorktree) Resolve(ctx context.Context, path string, keepHost bool) (vmproto.Result, error) {
	if w.mirror.HasConflicts() && !w.reviewReady {
		// A previous review could not be saved. Show a fresh comparison
		// before accepting a decision for those files.
		if err := w.publish(ctx); err != nil {
			return vmproto.Result{}, err
		}
		return vmproto.Result{Output: "No pending file conflicts."}, nil
	}
	archive, err := w.guestSnapshot(ctx)
	if err != nil {
		return vmproto.Result{}, err
	}
	defer os.Remove(archive)
	pending, resolveErr := w.mirror.Resolve(ctx, archive, path, keepHost)
	review, reviewErr := w.conflictReview(ctx, archive, pending)
	if errors.Is(reviewErr, gitjob.ErrReviewChanged) {
		// Resolve checked one path. A different pending file may also have
		// changed while the user was reading the previous comparison.
		review, reviewErr = w.applyAndReview(ctx, archive)
	}
	if resolveErr != nil {
		return vmproto.Result{Output: review}, errors.Join(resolveErr, reviewErr)
	}
	message := fmt.Sprintf("Resolved %q.", path)
	if review != "" {
		message += " " + review
	}
	return vmproto.Result{Output: message}, reviewErr
}

func (w *liveWorktree) publish(ctx context.Context) error {
	archive, err := w.guestSnapshot(ctx)
	if err != nil {
		return err
	}
	defer os.Remove(archive)
	review, err := w.applyAndReview(ctx, archive)
	if review != "" {
		return errors.Join(err, errors.New(review))
	}
	return err
}

func (w *liveWorktree) applyAndReview(ctx context.Context, archive string) (string, error) {
	conflicts, err := w.mirror.Apply(ctx, archive)
	review, reviewErr := w.conflictReview(ctx, archive, conflicts)
	return review, errors.Join(err, reviewErr)
}

func (w *liveWorktree) conflictReview(ctx context.Context, archive string, paths []string) (string, error) {
	w.reviewReady = false
	if len(paths) == 0 {
		return "", nil
	}
	file, err := os.CreateTemp(w.out, ".review-*")
	if err != nil {
		return "", fmt.Errorf("create conflict review: %w", err)
	}
	defer os.Remove(file.Name())
	err = w.mirror.WriteConflictDiff(ctx, archive, file)
	if err := errors.Join(err, file.Close()); err != nil {
		return "", fmt.Errorf("write conflict review: %w", err)
	}
	// Keep each version at its own path so an earlier message continues
	// to identify exactly the comparison it showed to the user.
	digest, err := fileDigest(file.Name())
	if err != nil {
		return "", fmt.Errorf("read conflict review: %w", err)
	}
	path := filepath.Join(w.out, fmt.Sprintf("review-%x.diff", digest))
	if err := os.Rename(file.Name(), path); err != nil {
		return "", fmt.Errorf("publish conflict review: %w", err)
	}
	w.reviewReady = true
	descriptions := make([]string, len(paths))
	for i, path := range paths {
		descriptions[i] = w.mirror.DescribeConflict(path)
	}
	return fmt.Sprintf("Worktree conflict in %s. The worktree keeps the host version of these paths. Show the user the host-to-VM diff at %q and ask which version to keep.", strings.Join(descriptions, ", "), path), nil
}

func (w *liveWorktree) guestSnapshot(ctx context.Context) (string, error) {
	file, err := os.CreateTemp(w.scratch, "guest-*.tar")
	if err != nil {
		return "", err
	}
	if err := errors.Join(w.guest.Snapshot(ctx, file), file.Close()); err != nil {
		os.Remove(file.Name())
		return "", fmt.Errorf("snapshot VM worktree: %w", err)
	}
	return file.Name(), nil
}
