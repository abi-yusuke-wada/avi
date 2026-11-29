package vmproto

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"time"
)

const commandCancelGrace = 4 * time.Second

// Client exchanges sequential requests with one guest worker.
type Client struct {
	conn   net.Conn
	gate   chan struct{}
	ready  bool
	broken error
}

type Result struct {
	Output   string
	ExitCode int
}

func NewClient(conn net.Conn) *Client {
	return &Client{conn: conn, gate: make(chan struct{}, 1)}
}

func (c *Client) Ready(ctx context.Context) error {
	return c.useConn(ctx, func() error {
		if c.ready {
			return nil
		}
		return c.withDeadline(ctx, func() error {
			f, err := readFrame(c.conn)
			if err != nil {
				return fmt.Errorf("wait for guest worker: %w", err)
			}
			if f.Operation != "ready" || f.Version != protocolVersion || f.Size != 0 {
				return fmt.Errorf("unexpected guest worker greeting (operation %q, version %d)", f.Operation, f.Version)
			}
			c.ready = true
			return nil
		})
	})
}

func (c *Client) Load(ctx context.Context, archivePath, flake string) error {
	file, err := os.Open(archivePath)
	if err != nil {
		return fmt.Errorf("open repository snapshot: %w", err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > maxArchive {
		return fmt.Errorf("repository snapshot must be a regular file between 1 and %d bytes", maxArchive)
	}
	if len(flake) > 4096 {
		return errors.New("development shell reference exceeds 4096 bytes")
	}
	_, err = c.exchange(ctx, frame{Operation: "load", Size: info.Size(), Flake: flake}, file, io.Discard, 0)
	return err
}

func (c *Client) Run(ctx context.Context, command string) (Result, error) {
	if len(command) == 0 || len(command) > maxCommand {
		return Result{ExitCode: -1}, fmt.Errorf("command must contain between 1 and %d bytes", maxCommand)
	}
	var output bytes.Buffer
	f, err := c.exchange(ctx, frame{Operation: "run", Command: command}, nil, &output, maxOutput)
	code := f.ExitCode
	if err != nil && f.Operation == "" {
		code = -1
	}
	return Result{Output: output.String(), ExitCode: code}, errors.Join(ctx.Err(), err)
}

func (c *Client) Patch(ctx context.Context, w io.Writer) error {
	_, err := c.exchange(ctx, frame{Operation: "patch"}, nil, w, maxPatch)
	return err
}

func (c *Client) exchange(ctx context.Context, request frame, body io.Reader, w io.Writer, limit int64) (response frame, err error) {
	if err := c.Ready(ctx); err != nil {
		return frame{}, err
	}
	err = c.useConn(ctx, func() error {
		if deadline, ok := ctx.Deadline(); ok {
			remaining := time.Until(deadline)
			// Give the worker time to terminate a timed-out command and reply.
			if remaining > 3*time.Second {
				remaining -= 3 * time.Second
			}
			request.TimeoutMillis = max(1, remaining.Milliseconds())
		}
		send := func() error {
			if err := writeFrame(c.conn, request, body); err != nil {
				return fmt.Errorf("send %s to guest: %w", request.Operation, err)
			}
			return nil
		}
		receive := func() error {
			f, err := readFrame(c.conn)
			if err != nil {
				return fmt.Errorf("read guest %s response: %w", request.Operation, err)
			}
			if f.Operation != request.Operation {
				return fmt.Errorf("received guest %q response for %q", f.Operation, request.Operation)
			}
			if err := readBody(c.conn, w, f.Size, limit); err != nil {
				return fmt.Errorf("read guest %s response body: %w", request.Operation, err)
			}
			response = f
			return nil
		}
		if request.Operation == "run" {
			if err := c.withDeadline(ctx, send); err != nil {
				return err
			}
			return c.finishRun(ctx, receive)
		}
		return c.withDeadline(ctx, func() error {
			if err := send(); err != nil {
				return err
			}
			return receive()
		})
	})
	if err == nil && response.Error != "" {
		err = fmt.Errorf("guest %s: %s", request.Operation, response.Error)
	}
	return response, err
}

func (c *Client) useConn(ctx context.Context, operation func() error) error {
	select {
	case c.gate <- struct{}{}:
		defer func() { <-c.gate }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.broken != nil {
		return c.broken
	}
	err := operation()
	if err != nil {
		if ctx.Err() != nil {
			err = errors.Join(ctx.Err(), err)
		}
		// A failed transfer may have consumed only part of a frame.
		c.broken = err
		_ = c.conn.Close()
	}
	return err
}

func (c *Client) withDeadline(ctx context.Context, operation func() error) error {
	deadline, _ := ctx.Deadline()
	return c.boundedIO(ctx, deadline, func() error {
		return c.conn.SetDeadline(time.Now())
	}, operation)
}

func (c *Client) finishRun(ctx context.Context, receive func() error) error {
	deadline, ok := ctx.Deadline()
	if ok {
		deadline = deadline.Add(commandCancelGrace)
	}
	// Drain the command's response even if its caller has canceled. A
	// complete exchange leaves the connection available to collect a patch.
	return c.boundedIO(ctx, deadline, func() error {
		if err := c.conn.SetDeadline(time.Now().Add(commandCancelGrace)); err != nil {
			return err
		}
		if err := writeFrame(c.conn, frame{Operation: "cancel"}, nil); err != nil {
			return fmt.Errorf("cancel guest command: %w", err)
		}
		return nil
	}, receive)
}

func (c *Client) boundedIO(ctx context.Context, deadline time.Time, interrupt, operation func() error) error {
	if err := c.conn.SetDeadline(deadline); err != nil {
		return fmt.Errorf("set guest connection deadline: %w", err)
	}
	done := make(chan error, 1)
	stop := context.AfterFunc(ctx, func() {
		err := interrupt()
		if err != nil {
			_ = c.conn.Close()
		}
		done <- err
	})
	err := operation()
	if !stop() {
		err = errors.Join(err, <-done)
	}
	return err
}
