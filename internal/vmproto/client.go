package vmproto

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"syscall"
	"time"
)

const commandCancelGrace = 4 * time.Second

// ErrConnectionBroken means the guest stream is no longer usable, including
// for a final snapshot or patch.
var ErrConnectionBroken = errors.New("guest connection lost")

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
	if len(flake) > 4096 {
		return errors.New("development shell reference exceeds 4096 bytes")
	}
	file, size, err := openArchive(archivePath)
	if err != nil {
		return err
	}
	defer file.Close()
	_, err = c.exchange(ctx, frame{Operation: "load", Size: size, Flake: flake}, file, io.Discard, 0, nil)
	return err
}

func openArchive(path string) (*os.File, int64, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, 0, fmt.Errorf("open repository snapshot: %w", err)
	}
	info, err := file.Stat()
	if err == nil && (!info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > maxArchive) {
		err = fmt.Errorf("repository snapshot must be a regular file between 1 and %d bytes", maxArchive)
	}
	if err != nil {
		file.Close()
		return nil, 0, err
	}
	return file, info.Size(), nil
}

func (c *Client) Run(ctx context.Context, command string) (Result, error) {
	return c.command(ctx, frame{Operation: "run", Command: command}, nil)
}

// Verify runs a command against a disposable checkout of the supplied worktree.
func (c *Client) Verify(ctx context.Context, hostArchive, command string) (Result, error) {
	file, size, err := openArchive(hostArchive)
	if err != nil {
		return Result{ExitCode: -1}, err
	}
	defer file.Close()
	return c.command(ctx, frame{Operation: "verify", Size: size, Command: command}, file)
}

func (c *Client) command(ctx context.Context, request frame, body io.Reader) (Result, error) {
	if len(request.Command) == 0 || len(request.Command) > maxCommand {
		return Result{ExitCode: -1}, fmt.Errorf("command must contain between 1 and %d bytes", maxCommand)
	}
	var output bytes.Buffer
	f, err := c.exchange(ctx, request, body, &output, maxOutput, nil)
	code := f.ExitCode
	if err != nil && f.Operation == "" {
		code = -1
	}
	return Result{Output: output.String(), ExitCode: code}, errors.Join(ctx.Err(), err)
}

// Snapshot closes the destination on every path. A successful close is part
// of the receipt that commits the exported paths to the guest's manifest.
func (c *Client) Snapshot(ctx context.Context, w io.WriteCloser) error {
	_, err := c.exchange(ctx, frame{Operation: "snapshot"}, nil, w, maxArchive, w.Close)
	return err
}

func (c *Client) Patch(ctx context.Context, w io.Writer) error {
	_, err := c.exchange(ctx, frame{Operation: "patch"}, nil, w, maxPatch, nil)
	return err
}

func (c *Client) exchange(ctx context.Context, request frame, body io.Reader, w io.Writer, limit int64, closeSnapshot func() error) (response frame, err error) {
	defer func() {
		if closeSnapshot != nil {
			err = errors.Join(err, closeSnapshot())
		}
	}()
	if err := c.Ready(ctx); err != nil {
		return frame{}, err
	}
	var sourceErr error
	sink := drainingWriter{dst: w}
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
			if err := readBody(c.conn, &sink, f.Size, limit); err != nil {
				return fmt.Errorf("read guest %s response body: %w", request.Operation, err)
			}
			response = f
			return nil
		}
		if request.Operation == "verify" {
			// Finish the in-flight chunk, then send an abort marker if canceled.
			// A write failure beyond the grace period is a transport failure.
			err := c.commandIO(ctx, func() error {
				return c.conn.SetWriteDeadline(time.Now().Add(commandCancelGrace))
			}, func() error {
				if err := writeHeader(c.conn, request); err != nil {
					return err
				}
				var wireErr error
				sourceErr, wireErr = sendChunks(ctx, c.conn, body, request.Size)
				return wireErr
			})
			if err != nil {
				return fmt.Errorf("send verification snapshot: %w", err)
			}
			return c.finishRun(ctx, receive)
		}
		if request.Operation == "run" {
			if err := c.sendRequest(ctx, send); err != nil {
				return err
			}
			return c.finishRun(ctx, receive)
		}
		if closeSnapshot == nil {
			return c.withDeadline(ctx, func() error {
				if err := send(); err != nil {
					return err
				}
				return receive()
			})
		}
		if err := c.sendRequest(ctx, send); err != nil {
			return err
		}
		// スナップショットの本文はチャンクで届く。中断されたらワーカーに cancel を
		// 送る。ワーカーは送信中のチャンクの後に中断の印を送るので、本文の大きさに
		// よらず、猶予の間に接続をそろえたまま受信を終えられる。
		var localErr error
		err := c.finishRun(ctx, func() error {
			f, err := readFrame(c.conn)
			if err != nil {
				return fmt.Errorf("read guest snapshot response: %w", err)
			}
			if f.Operation != request.Operation {
				return fmt.Errorf("received guest %q response for %q", f.Operation, request.Operation)
			}
			if f.Error == "" && (f.Size <= 0 || f.Size > limit) {
				return fmt.Errorf("guest snapshot size %d is outside 1 to %d bytes", f.Size, limit)
			}
			if f.Error != "" && f.Size != 0 {
				return errors.New("guest snapshot error response has a body")
			}
			if f.Size != 0 {
				var wireErr error
				localErr, wireErr = readChunks(c.conn, w, f.Size)
				if wireErr != nil {
					return fmt.Errorf("read guest snapshot: %w", wireErr)
				}
			}
			response = f
			return nil
		})
		if err != nil || response.Error != "" {
			return err
		}
		sink.err = errors.Join(localErr, closeSnapshot(), ctx.Err())
		closeSnapshot = nil
		// The complete response is drained. Give this short receipt its own
		// deadline so even a canceled caller can decline it and retry later.
		if err := c.conn.SetWriteDeadline(time.Now().Add(commandCancelGrace)); err != nil {
			return err
		}
		return writeFrame(c.conn, frame{Operation: "snapshot-receipt", Accepted: sink.err == nil}, nil)
	})
	if err == nil && response.Error != "" {
		err = fmt.Errorf("guest %s: %s", request.Operation, response.Error)
		if request.Operation == "snapshot" {
			// 作成中に中断されると、本文のないエラー応答が返る。接続は使えるまま
			// なので、呼び出し側が中断を見分けられるように ctx.Err() も返す。
			err = errors.Join(err, ctx.Err())
		}
	}
	return response, errors.Join(sourceErr, sink.err, err)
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
		c.broken = errors.Join(ErrConnectionBroken, err)
		_ = c.conn.Close()
		return c.broken
	}
	return err
}

// sendRequest は、短い要求フレームを送る。送っている途中で中断されても、猶予の
// 間に送り終えれば接続はそろったままなので、続けて cancel を送れる。猶予の間に
// 送り終えられなければ、接続を壊れたものとして扱う。
func (c *Client) sendRequest(ctx context.Context, send func() error) error {
	return c.commandIO(ctx, func() error {
		return c.conn.SetWriteDeadline(time.Now().Add(commandCancelGrace))
	}, send)
}

func (c *Client) withDeadline(ctx context.Context, operation func() error) error {
	deadline, _ := ctx.Deadline()
	return c.boundedIO(ctx, deadline, func() error {
		return c.conn.SetDeadline(time.Now())
	}, operation)
}

func (c *Client) finishRun(ctx context.Context, receive func() error) error {
	// Drain the command's response even if its caller has canceled. A
	// complete exchange leaves the connection available to collect a patch.
	return c.commandIO(ctx, func() error {
		if err := c.conn.SetDeadline(time.Now().Add(commandCancelGrace)); err != nil {
			return err
		}
		if err := writeFrame(c.conn, frame{Operation: "cancel"}, nil); err != nil {
			return fmt.Errorf("cancel guest command: %w", err)
		}
		return nil
	}, receive)
}

func (c *Client) commandIO(ctx context.Context, interrupt, operation func() error) error {
	deadline, ok := ctx.Deadline()
	if ok {
		deadline = deadline.Add(commandCancelGrace)
	}
	return c.boundedIO(ctx, deadline, interrupt, operation)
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
