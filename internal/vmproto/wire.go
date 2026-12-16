package vmproto

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
)

const (
	protocolVersion = 6
	maxHeader       = 256 << 10
	maxCommand      = 32 << 10
	maxOutput       = 256 << 10
	maxArchive      = 2 << 30
	maxPatch        = 256 << 20
	chunkSize       = 64 << 10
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
	Accepted      bool   `json:"accepted,omitempty"`
	// Unsynced は、run と quiesce の応答で、作業ツリーの編集をゲストのディスクに
	// 書き出せたと確かめられなかったことを表す。
	Unsynced bool `json:"unsynced,omitempty"`
	// Running は、quiesce の応答で、コマンドが残したプロセスを止めきれなかった
	// ことを表す。
	Running bool `json:"running,omitempty"`
	// PatchOmitted は、import の応答で、取り込んだ差分が大きすぎて本文に入れ
	// なかったことを表す。
	PatchOmitted bool `json:"patchOmitted,omitempty"`
	// GitError は、import の応答で、取り込んだ版を VM の HEAD とインデックスに
	// 記録できなかった理由。ゲストは次のコマンドの前にやり直す。
	GitError string `json:"gitError,omitempty"`
	// Notice は、run の応答で、コマンドの出力とは別にホストへ伝えること。
	Notice string `json:"notice,omitempty"`
}

// maxNotice は、応答のヘッダーに入れる説明の上限のバイト数。
const maxNotice = 4096

func limitNotice(s string) string {
	if len(s) <= maxNotice {
		return s
	}
	return s[:maxNotice-3] + "..."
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

// フレームを受け取っている間に、手元の書き込み先の空きがなくなることがある。
// 失敗を覚えておき、次のフレームの位置がずれないよう残りを読み切る。
type drainingWriter struct {
	dst io.Writer
	err error
}

func (w *drainingWriter) Write(buf []byte) (int, error) {
	if w.err == nil {
		n, err := w.dst.Write(buf)
		w.err = err
		if n != len(buf) && err == nil {
			w.err = io.ErrShortWrite
		}
	}
	return len(buf), nil
}

func writeFrame(w io.Writer, f frame, body io.Reader) error {
	if f.Size != 0 && body == nil {
		return fmt.Errorf("missing outgoing VM frame body")
	}
	if err := writeHeader(w, f); err != nil {
		return err
	}
	if f.Size != 0 {
		_, err := io.CopyN(w, body, f.Size)
		return err
	}
	return nil
}

func writeHeader(w io.Writer, f frame) error {
	data, err := json.Marshal(f)
	if err != nil {
		return err
	}
	if len(data) > maxHeader || f.Size < 0 {
		return fmt.Errorf("invalid outgoing VM frame")
	}
	var size [4]byte
	binary.BigEndian.PutUint32(size[:], uint32(len(data)))
	if _, err := io.Copy(w, bytes.NewReader(size[:])); err != nil {
		return err
	}
	_, err = io.Copy(w, bytes.NewReader(data))
	return err
}
