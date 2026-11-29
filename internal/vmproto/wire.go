package vmproto

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
)

const (
	protocolVersion = 1
	maxHeader       = 256 << 10
	maxCommand      = 32 << 10
	maxOutput       = 256 << 10
	maxArchive      = 2 << 30
	maxPatch        = 256 << 20
)

type frame struct {
	Operation     string `json:"operation"`
	Version       int    `json:"version,omitempty"`
	Size          int64  `json:"size,omitempty"`
	TimeoutMillis int64  `json:"timeout_ms,omitempty"`
	Command       string `json:"command,omitempty"`
	Flake         string `json:"flake,omitempty"`
	ExitCode      int    `json:"exit_code,omitempty"`
	Error         string `json:"error,omitempty"`
}

func readFrame(r io.Reader) (frame, error) {
	var size uint32
	if err := binary.Read(r, binary.BigEndian, &size); err != nil {
		return frame{}, err
	}
	if size == 0 || size > maxHeader {
		return frame{}, fmt.Errorf("invalid VM frame header size %d", size)
	}
	data := make([]byte, size)
	if _, err := io.ReadFull(r, data); err != nil {
		return frame{}, err
	}
	var f frame
	if err := json.Unmarshal(data, &f); err != nil {
		return frame{}, fmt.Errorf("decode VM frame: %w", err)
	}
	return f, nil
}

func readBody(r io.Reader, w io.Writer, size, limit int64) error {
	if size < 0 || size > limit {
		return fmt.Errorf("VM frame body size %d exceeds limit %d", size, limit)
	}
	_, err := io.CopyN(w, r, size)
	return err
}

func writeFrame(w io.Writer, f frame, body io.Reader) error {
	data, err := json.Marshal(f)
	if err != nil {
		return err
	}
	if len(data) > maxHeader || f.Size < 0 || (f.Size != 0 && body == nil) {
		return fmt.Errorf("invalid outgoing VM frame")
	}
	var size [4]byte
	binary.BigEndian.PutUint32(size[:], uint32(len(data)))
	if _, err := io.Copy(w, bytes.NewReader(size[:])); err != nil {
		return err
	}
	if _, err := io.Copy(w, bytes.NewReader(data)); err != nil {
		return err
	}
	if f.Size != 0 {
		_, err = io.CopyN(w, body, f.Size)
	}
	return err
}
