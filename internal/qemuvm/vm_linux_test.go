package qemuvm

import (
	"bytes"
	"context"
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
