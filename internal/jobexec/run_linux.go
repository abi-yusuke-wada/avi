package jobexec

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	termGrace      = 500 * time.Millisecond
	cleanupTimeout = 2 * time.Second
	cleanupPoll    = 20 * time.Millisecond
)

// Run starts a command built with exec.Command in its own Linux session and
// writes both output streams to output. A nonzero exit code is a normal result.
// Run waits for the session's subprocesses to stop before returning.
func Run(ctx context.Context, cmd *exec.Cmd, output *os.File) (int, error) {
	if err := ctx.Err(); err != nil {
		return -1, err
	}

	cmd.Stdout = output
	cmd.Stderr = output
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.WaitDelay = cleanupTimeout
	if err := cmd.Start(); err != nil {
		return -1, err
	}

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	session := cmd.Process.Pid
	select {
	case err := <-done:
		cleanupErr := stopSession(session)
		if contextErr := ctx.Err(); contextErr != nil {
			return -1, errors.Join(contextErr, cleanupErr)
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() >= 0 {
			err = nil
		}
		return cmd.ProcessState.ExitCode(), errors.Join(err, cleanupErr)
	case <-ctx.Done():
		return -1, errors.Join(ctx.Err(), cancelSession(session, done))
	}
}

func cancelSession(session int, done <-chan error) error {
	_, termErr := signalSession(session, syscall.SIGTERM)
	timer := time.NewTimer(termGrace)
	defer timer.Stop()
	select {
	case <-done:
		return errors.Join(termErr, stopSession(session))
	case <-timer.C:
	}

	stopErr := stopSession(session)
	if stopErr != nil {
		return errors.Join(termErr, stopErr)
	}
	select {
	case <-done:
		return termErr
	case <-time.After(cleanupTimeout):
		return errors.Join(termErr, errors.New("timed out waiting for command to exit"))
	}
}

func stopSession(session int) error {
	deadline := time.Now().Add(cleanupTimeout)
	for {
		active, err := signalSession(session, syscall.SIGKILL)
		if err != nil {
			return fmt.Errorf("stop process session %d: %w", session, err)
		}
		if !active {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out stopping process session %d", session)
		}
		time.Sleep(cleanupPoll)
	}
}

// The leading process group may disappear before groups created by its
// descendants. Inspect the entire session and skip zombies, which cannot write.
func signalSession(session int, signal syscall.Signal) (bool, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return false, err
	}

	wantSession := strconv.Itoa(session)
	groups := make(map[int]struct{})
	for _, entry := range entries {
		if _, err := strconv.Atoi(entry.Name()); err != nil {
			continue
		}
		stat, err := os.ReadFile("/proc/" + entry.Name() + "/stat")
		if err != nil {
			continue
		}
		// The parenthesized process name can contain spaces or parentheses.
		endName := strings.LastIndexByte(string(stat), ')')
		if endName < 0 {
			continue
		}
		fields := strings.Fields(string(stat[endName+1:]))
		if len(fields) < 4 || fields[3] != wantSession || fields[0] == "Z" || fields[0] == "X" {
			continue
		}
		if group, err := strconv.Atoi(fields[2]); err == nil && group > 0 {
			groups[group] = struct{}{}
		}
	}

	var signalErr error
	for group := range groups {
		if err := syscall.Kill(-group, signal); err != nil && err != syscall.ESRCH {
			signalErr = errors.Join(signalErr, fmt.Errorf("signal process group %d: %w", group, err))
		}
	}
	return len(groups) > 0, signalErr
}
