package qemuvm

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestStartAndCloseVM(t *testing.T) {
	if _, err := net.InterfaceAddrs(); errors.Is(err, syscall.EPERM) {
		t.Skip("test sandbox blocks network interface enumeration")
	}
	launcher := filepath.Join(t.TempDir(), "launcher")
	script := "#!/bin/sh\nexec \"$4\" -test.run=^TestLauncherWorker$ -- \"$@\"\n"
	if err := os.WriteFile(launcher, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AVI_TEST_HOST_CREDENTIAL", "dummy")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var log bytes.Buffer
	vm, err := Start(ctx, launcher, os.Args[0], &log)
	if err != nil {
		t.Fatalf("start VM: %v\n%s", err, &log)
	}
	t.Cleanup(func() { _ = vm.Close() })
	if err := vm.Conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	ready := make([]byte, len("ready"))
	if _, err := io.ReadFull(vm.Conn, ready); err != nil || string(ready) != "ready" {
		t.Fatalf("worker readiness = %q (%v)", ready, err)
	}
	dir := vm.dir
	if err := vm.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("VM directory remains: %v", err)
	}
}

func TestLauncherWorker(t *testing.T) {
	if len(os.Args) != 7 || os.Args[2] != "--" || os.Args[3] != "--socket" {
		return
	}
	if os.Getenv("AVI_TEST_HOST_CREDENTIAL") != "" {
		t.Fatal("host credential reached launcher")
	}
	listener, err := net.Listen("unix", os.Args[4])
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	conn, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := io.WriteString(conn, "ready"); err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, conn)
}

func TestCloseKeepingDiskKeepsOnlyGuestDisk(t *testing.T) {
	dir, out := t.TempDir(), t.TempDir()
	for name, content := range map[string]string{"guest.qcow2": "disk", "worker.tar": "worker", "proxy.sock": ""} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	vm := &VM{dir: dir}
	disk, err := vm.CloseKeepingDisk(out)
	if err != nil || disk != filepath.Join(out, "vm-disk.qcow2") {
		t.Fatalf("kept disk = %q, %v", disk, err)
	}
	if content, err := os.ReadFile(disk); err != nil || string(content) != "disk" {
		t.Fatalf("kept disk content = %q, %v", content, err)
	}
	if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("VM directory remains: %v", err)
	}
	if err := vm.Close(); err != nil {
		t.Fatalf("close after keeping the disk: %v", err)
	}
}

// 残したディスクは差分イメージなので、元にする Nix ストアのイメージへの GC ルートも残す。
func TestCloseKeepingDiskKeepsBaseImage(t *testing.T) {
	const backing = "/nix/store/0123456789abcdfghijklmnpqrsvwxyz-avi-guest-disk/nixos.qcow2"
	dir, out := t.TempDir(), t.TempDir()
	header := make([]byte, 512)
	copy(header, "QFI\xfb")
	binary.BigEndian.PutUint32(header[4:], 3)
	binary.BigEndian.PutUint64(header[8:], 256)
	binary.BigEndian.PutUint32(header[16:], uint32(len(backing)))
	copy(header[256:], backing)
	if err := os.WriteFile(filepath.Join(dir, "guest.qcow2"), header, 0o600); err != nil {
		t.Fatal(err)
	}
	var link, root string
	original := addGCRoot
	addGCRoot = func(l, storePath string) error {
		link, root = l, storePath
		return nil
	}
	t.Cleanup(func() { addGCRoot = original })
	vm := &VM{dir: dir}
	disk, err := vm.CloseKeepingDisk(out)
	if err != nil || disk != filepath.Join(out, "vm-disk.qcow2") {
		t.Fatalf("kept disk = %q, %v", disk, err)
	}
	if link != filepath.Join(out, "vm-disk-base") || root != "/nix/store/0123456789abcdfghijklmnpqrsvwxyz-avi-guest-disk" {
		t.Fatalf("GC root %q -> %q", link, root)
	}
}

// Nix デーモンが応答せず nix-store が終わらなくても、GC ルートの登録は上限時間で
// あきらめてエラーを返す。
func TestAddGCRootGivesUpOnStalledNixStore(t *testing.T) {
	bin := t.TempDir()
	script := "#!/bin/sh\nexec sleep 60\n"
	if err := os.WriteFile(filepath.Join(bin, "nix-store"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	original := gcRootTimeout
	gcRootTimeout = 100 * time.Millisecond
	t.Cleanup(func() { gcRootTimeout = original })
	start := time.Now()
	err := addGCRoot(filepath.Join(t.TempDir(), "vm-disk-base"), "/nix/store/0123456789abcdfghijklmnpqrsvwxyz-avi-guest-disk")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("stalled nix-store: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("waited %v for a stalled nix-store", elapsed)
	}
}
