package vmproto

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
)

// A verify header declares the total unencoded archive size. Each chunk has a
// four-byte length; zero aborts the upload, and reaching the total completes
// it. The next byte in either case begins a normal frame. Keep local errors
// separate from a broken wire so later tools can still use the connection.
func sendVerifyChunks(ctx context.Context, w io.Writer, src io.Reader, remaining int64) (sourceErr, wireErr error) {
	buf := make([]byte, 4+verifyChunkSize)
	for remaining > 0 {
		chunk := buf[4 : 4+min(remaining, verifyChunkSize)]
		if sourceErr = ctx.Err(); sourceErr == nil {
			_, sourceErr = io.ReadFull(src, chunk)
		}
		if sourceErr != nil {
			return sourceErr, binary.Write(w, binary.BigEndian, uint32(0))
		}
		binary.BigEndian.PutUint32(buf, uint32(len(chunk)))
		if _, err := io.Copy(w, bytes.NewReader(buf[:4+len(chunk)])); err != nil {
			return nil, err
		}
		remaining -= int64(len(chunk))
	}
	return nil, nil
}

func readVerifyChunks(r io.Reader, dst io.Writer, remaining int64) (localErr, wireErr error) {
	buf := make([]byte, verifyChunkSize)
	sink := drainingWriter{dst: dst}
	for remaining > 0 {
		var n uint32
		if err := binary.Read(r, binary.BigEndian, &n); err != nil {
			return sink.err, err
		}
		if n == 0 {
			return errors.Join(sink.err, errors.New("verification upload aborted")), nil
		}
		if n > verifyChunkSize || int64(n) > remaining {
			return sink.err, fmt.Errorf("invalid verification chunk size %d", n)
		}
		if _, err := io.ReadFull(r, buf[:n]); err != nil {
			return sink.err, err
		}
		_, _ = sink.Write(buf[:n]) // sink.err reports a storage failure after draining.
		remaining -= int64(n)
	}
	return sink.err, nil
}

func receiveVerifyArchive(r io.Reader, dir string, size int64) (path string, localErr, wireErr error) {
	if size <= 0 || size > maxArchive {
		return "", nil, fmt.Errorf("invalid verification snapshot size %d", size)
	}
	file, err := os.CreateTemp(dir, "upload-")
	if err != nil {
		// Consume the declared chunks so the next host request stays aligned.
		localErr, wireErr = readVerifyChunks(r, io.Discard, size)
		return "", errors.Join(err, localErr), wireErr
	}
	localErr, wireErr = readVerifyChunks(r, file, size)
	localErr = errors.Join(localErr, file.Close())
	if localErr != nil || wireErr != nil {
		return "", errors.Join(localErr, os.Remove(file.Name())), wireErr
	}
	return file.Name(), nil, nil
}
