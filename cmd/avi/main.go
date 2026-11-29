package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

type options struct {
	repo, commit, prompt, out string
	timeout                   time.Duration
	test                      []string
}

func main() {
	os.Exit(command(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func command(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 1 && (args[0] == "-h" || args[0] == "--help") {
		usage(stdout)
		return 0
	}
	if len(args) > 0 {
		switch args[0] {
		case "run":
			return runCommand(args[1:], stdout, stderr)
		case "vm-worker", "vm-mcp":
			return vmHelper(args, stdin, stdout, stderr)
		}
	}
	return chatCommand(args, stdin, stdout, stderr)
}

func runCommand(args []string, stdout, stderr io.Writer) int {
	var opts options
	flags := flag.NewFlagSet("avi run", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Usage = func() {
		usage(stderr)
		flags.PrintDefaults()
	}
	flags.StringVar(&opts.repo, "repo", "", "local Git repository")
	flags.StringVar(&opts.commit, "commit", "", "base commit or Git revision")
	flags.StringVar(&opts.prompt, "prompt", "", "task for Codex")
	flags.StringVar(&opts.out, "out", "", "new directory for job artifacts")
	flags.DurationVar(&opts.timeout, "timeout", 5*time.Minute, "job time limit")
	if err := flags.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}
	opts.test = flags.Args()
	if opts.repo == "" || opts.commit == "" || strings.TrimSpace(opts.prompt) == "" ||
		opts.out == "" || opts.timeout <= 0 || len(opts.test) == 0 {
		flags.Usage()
		return 2
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	out, err := makeOutputDir(opts.out)
	if err != nil {
		fmt.Fprintln(stderr, "avi:", err)
		return 1
	}
	fmt.Fprintf(stdout, "Artifacts: %s\n", out)

	ctx, cancel := context.WithTimeout(ctx, opts.timeout)
	defer cancel()
	result, err := runJob(ctx, opts, out)
	fmt.Fprintf(stdout, "Job %s\n", result.Status)
	if err != nil {
		fmt.Fprintln(stderr, "avi:", err)
	}
	switch result.Status {
	case "succeeded":
		return 0
	case "timed_out":
		return 124
	case "interrupted":
		return 130
	default:
		return 1
	}
}

func usage(output io.Writer) {
	fmt.Fprintln(output, "Usage: avi [--auth subscription|api-key] [--flake DIR] [--out DIR] [--vm-launcher PATH]")
	fmt.Fprintln(output, "Usage: avi run --repo DIR --commit REV --prompt TEXT --out DIR [--timeout 5m] -- TEST [ARG ...]")
}

func makeOutputDir(path string) (string, error) {
	dir, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("resolve artifact directory: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		return "", fmt.Errorf("create artifact parent: %w", err)
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		return "", fmt.Errorf("create new artifact directory: %w", err)
	}
	return dir, nil
}
