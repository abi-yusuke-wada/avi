package jobexec

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

const helperMode = "AVI_JOBEXEC_TEST_MODE"

func TestRunStopsChildInSeparateProcessGroup(t *testing.T) {
	t.Run("nonzero exit", func(t *testing.T) {
		code, err := runWithChild(t, context.Background(), "exit")
		if code != 7 || err != nil {
			t.Fatalf("exit code %d, error %v", code, err)
		}
	})
	t.Run("deadline", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		code, err := runWithChild(t, ctx, "hang")
		if code != -1 || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("exit code %d, error %v", code, err)
		}
	})
}

func runWithChild(t *testing.T, ctx context.Context, mode string) (int, error) {
	t.Helper()
	log, err := os.Create(filepath.Join(t.TempDir(), "output.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()

	cmd := exec.Command(os.Args[0], "-test.run=^TestSessionHelper$")
	cmd.Env = append(os.Environ(), helperMode+"="+mode)
	code, runErr := Run(ctx, cmd, log)
	output, err := os.ReadFile(log.Name())
	if err != nil {
		t.Fatal(err)
	}
	var childPID int
	if _, err := fmt.Sscanf(string(output), "child %d", &childPID); err != nil || !strings.Contains(string(output), "stderr") {
		t.Fatalf("unexpected log %q, exit code %d, error %v", output, code, runErr)
	}
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", childPID))
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
		return code, runErr
	}
	state := string(stat[strings.LastIndexByte(string(stat), ')')+1:])
	if err != nil || !(strings.HasPrefix(state, " Z ") || strings.HasPrefix(state, " X ")) {
		t.Fatalf("child %d remains active: %s (%v)", childPID, stat, err)
	}
	return code, runErr
}

func TestSessionHelper(t *testing.T) {
	mode := os.Getenv(helperMode)
	switch mode {
	case "background":
		time.Sleep(time.Minute)
	case "exit", "hang":
		if mode == "hang" {
			signal.Ignore(syscall.SIGTERM)
		}
		cmd := exec.Command(os.Args[0], "-test.run=^TestSessionHelper$")
		cmd.Env = append(os.Environ(), helperMode+"=background")
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(os.Stdout, "child %d\n", cmd.Process.Pid)
		fmt.Fprintln(os.Stderr, "stderr")
		if mode == "hang" {
			time.Sleep(time.Minute)
		}
		os.Exit(7)
	}
}
