package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"avi/internal/gitjob"
	"avi/internal/jobexec"
)

type phaseResult struct {
	Status   string `json:"status"`
	ExitCode *int   `json:"exit_code,omitempty"`
	Error    string `json:"error,omitempty"`
}

type jobResult struct {
	Status           string      `json:"status"`
	Commit           string      `json:"commit,omitempty"`
	StartedAt        time.Time   `json:"started_at"`
	FinishedAt       time.Time   `json:"finished_at"`
	Agent            phaseResult `json:"agent"`
	Test             phaseResult `json:"test"`
	DiffSaved        bool        `json:"diff_saved"`
	WorkspaceCleaned bool        `json:"workspace_cleaned"`
	Error            string      `json:"error,omitempty"`
}

func runJob(ctx context.Context, opts options, out string) (result jobResult, jobErr error) {
	result.StartedAt = time.Now().UTC()
	result.Agent.Status = "not_run"
	result.Test.Status = "not_run"

	var scratch string
	var runLog, testLog *os.File
	defer func() {
		if ctxErr := ctx.Err(); ctxErr != nil && !errors.Is(jobErr, ctxErr) {
			jobErr = errors.Join(jobErr, ctxErr)
		}
		if scratch != "" {
			if err := os.RemoveAll(scratch); err != nil {
				jobErr = errors.Join(jobErr, fmt.Errorf("remove temporary workspace: %w", err))
			} else {
				result.WorkspaceCleaned = true
			}
		} else {
			result.WorkspaceCleaned = true
		}
		if testLog != nil {
			if result.Test.Status == "not_run" {
				_, err := fmt.Fprintln(testLog, "Avi did not start the test.")
				jobErr = errors.Join(jobErr, err)
			}
			jobErr = errors.Join(jobErr, testLog.Close())
		}
		if runLog != nil {
			logger := log.New(runLog, "", log.LstdFlags|log.LUTC)
			if jobErr != nil {
				logger.Print(jobErr)
			}
			logger.Printf(
				"job %s, workspace cleaned=%t", status(jobErr), result.WorkspaceCleaned)
			jobErr = errors.Join(jobErr, runLog.Close())
		}
		result.Status = status(jobErr)
		result.FinishedAt = time.Now().UTC()
		if jobErr != nil {
			result.Error = jobErr.Error()
		}
		if err := writeResult(out, result); err != nil {
			jobErr = errors.Join(jobErr, fmt.Errorf("save result: %w", err))
			result.Status = status(jobErr)
		}
	}()

	var err error
	runLog, err = createArtifact(out, "run.log")
	if err != nil {
		return result, err
	}
	logger := log.New(runLog, "", log.LstdFlags|log.LUTC)
	testLog, err = createArtifact(out, "test.log")
	if err != nil {
		return result, err
	}
	scratch, err = os.MkdirTemp("", "avi-job-")
	if err != nil {
		return result, fmt.Errorf("create temporary workspace: %w", err)
	}
	checkout := filepath.Join(scratch, "checkout")
	logger.Printf("checking out %q from %q in %q", opts.commit, opts.repo, checkout)
	// Keep Avi's Git directory outside the agent's writable checkout.
	gitDir := filepath.Join(scratch, "git")
	result.Commit, err = gitjob.Checkout(ctx, opts.repo, opts.commit, checkout, gitDir, runLog)
	if err != nil {
		logger.Print(err)
		return result, err
	}

	logger.Printf("starting Codex at %s with workspace-write", result.Commit)
	result.Agent, err = runPhase(ctx, codexCommand(checkout, opts.prompt), runLog)
	if err != nil {
		jobErr = fmt.Errorf("agent: %w", err)
	}
	logger.Printf("agent %s", result.Agent.Status)

	// Snapshot edits before the test can generate files. Allow a short capture
	// after cancellation so the patch can include partial edits.
	patchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	err = savePatch(patchCtx, checkout, gitDir, result.Commit, out, runLog)
	cancel()
	result.DiffSaved = err == nil
	if err != nil {
		logger.Printf("save patch: %v", err)
		jobErr = errors.Join(jobErr, fmt.Errorf("save patch: %w", err))
	}

	if ctx.Err() == nil {
		logger.Printf("starting test %q in the test sandbox", opts.test)
		testCmd, err := sandboxedTest(checkout, gitDir, opts.test)
		if err == nil {
			result.Test, err = runPhase(ctx, testCmd, testLog)
		} else {
			result.Test = phaseResult{Status: "failed", Error: err.Error()}
		}
		if err != nil {
			jobErr = errors.Join(jobErr, fmt.Errorf("test: %w", err))
		}
		logger.Printf("test %s", result.Test.Status)
	}
	return result, jobErr
}

func runPhase(ctx context.Context, cmd *exec.Cmd, output *os.File) (phaseResult, error) {
	code, err := jobexec.Run(ctx, cmd, output)
	var phase phaseResult
	if code >= 0 {
		phase.ExitCode = &code
		if err == nil && code != 0 {
			err = fmt.Errorf("exit code %d", code)
		}
	}
	phase.Status = status(err)
	if err != nil {
		phase.Error = err.Error()
	}
	return phase, err
}

func status(err error) string {
	switch {
	case err == nil:
		return "succeeded"
	case errors.Is(err, context.DeadlineExceeded):
		return "timed_out"
	case errors.Is(err, context.Canceled):
		return "interrupted"
	default:
		return "failed"
	}
}

func createArtifact(dir, name string) (*os.File, error) {
	return os.OpenFile(filepath.Join(dir, name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
}

func savePatch(ctx context.Context, checkout, gitDir, commit, out string, output *os.File) error {
	temp, err := os.CreateTemp(out, ".changes-")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	diffErr := gitjob.Diff(ctx, checkout, gitDir, commit, temp, output)
	if err := errors.Join(diffErr, temp.Close()); err != nil {
		return err
	}
	return os.Rename(temp.Name(), filepath.Join(out, "changes.patch"))
}

func writeResult(out string, result jobResult) error {
	data, err := json.MarshalIndent(result, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(out, "result.json"), append(data, '\n'), 0o600)
}
