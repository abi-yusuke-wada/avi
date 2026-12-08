package qemuvm

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// VM owns one disposable guest and its host-side worker connection.
type VM struct {
	Conn net.Conn

	dir     string
	process *os.Process
	done    chan struct{}
	waitErr error
	proxy   *httpsProxy
}

// Start boots a guest and connects to its virtio-serial socket. The caller
// consumes the worker's readiness message and closes the VM even if the job is
// canceled. Keeping the guest alive after cancellation permits patch recovery.
func Start(ctx context.Context, launcher, worker string, log io.Writer) (*VM, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	launcher, err := exec.LookPath(launcher)
	if err != nil {
		return nil, fmt.Errorf("find VM launcher (%s): %w", launcher, err)
	}
	launcher, err = filepath.Abs(launcher)
	if err != nil {
		return nil, fmt.Errorf("resolve VM launcher: %w", err)
	}
	worker, err = filepath.Abs(worker)
	if err != nil {
		return nil, fmt.Errorf("resolve VM worker: %w", err)
	}
	dir, err := os.MkdirTemp("", "avi-vm-")
	if err != nil {
		return nil, fmt.Errorf("create VM directory: %w", err)
	}
	vm := &VM{dir: dir, done: make(chan struct{})}
	vm.proxy, err = startHTTPSProxy(filepath.Join(dir, "proxy.sock"))
	if err != nil {
		return nil, errors.Join(fmt.Errorf("start VM HTTPS proxy: %w", err), vm.Close())
	}

	socket := filepath.Join(dir, "worker.sock")
	cmd := exec.Command(launcher, "--socket", socket, "--worker", worker)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "LANG=C", "TMPDIR=" + dir}
	cmd.Stdout = log
	cmd.Stderr = log
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
	cmd.WaitDelay = time.Second
	if err := cmd.Start(); err != nil {
		return nil, errors.Join(fmt.Errorf("start VM launcher: %w", err), vm.Close())
	}
	vm.process = cmd.Process
	go func() {
		vm.waitErr = cmd.Wait()
		close(vm.done)
	}()
	conn, err := vm.connect(ctx, socket)
	if err != nil {
		return nil, errors.Join(err, vm.Close())
	}
	vm.Conn = conn
	return vm, nil
}

func (vm *VM) connect(ctx context.Context, socket string) (net.Conn, error) {
	var dialer net.Dialer
	retry := time.NewTicker(50 * time.Millisecond)
	defer retry.Stop()
	for {
		conn, err := dialer.DialContext(ctx, "unix", socket)
		if err == nil {
			return conn, nil
		}
		if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ECONNREFUSED) {
			return nil, fmt.Errorf("connect to VM worker socket: %w", err)
		}
		select {
		case <-vm.done:
			if vm.waitErr != nil {
				return nil, fmt.Errorf("VM launcher exited before worker socket was ready: %w", vm.waitErr)
			}
			return nil, errors.New("VM launcher exited before worker socket was ready")
		case <-ctx.Done():
			return nil, fmt.Errorf("wait for VM worker socket: %w", ctx.Err())
		case <-retry.C:
		}
	}
}

// Close stops QEMU and removes its overlay, worker image, and host sockets.
func (vm *VM) Close() error {
	if err := vm.stop(); err != nil {
		return err
	}
	if vm.dir != "" {
		if err := os.RemoveAll(vm.dir); err != nil {
			return fmt.Errorf("remove VM directory: %w", err)
		}
		vm.dir = ""
	}
	return nil
}

// CloseKeepingDisk は Close と同じく QEMU を止めるが、ゲストのディスク
// （ベースイメージへの差分）は消さずに残し、そのパスを返す。ホストが回収できな
// かった VM 内の編集を、後からディスクから取り出せるようにするためのもの。
// 同じファイルシステムなら dir に移し、そうでなければ VM のディレクトリに残す。
func (vm *VM) CloseKeepingDisk(dir string) (string, error) {
	if err := vm.stop(); err != nil {
		return "", err
	}
	if vm.dir == "" {
		return "", errors.New("VM directory already removed")
	}
	disk := filepath.Join(vm.dir, "guest.qcow2")
	if _, err := os.Lstat(disk); err != nil {
		return "", fmt.Errorf("find VM disk: %w", err)
	}
	kept := filepath.Join(dir, "vm-disk.qcow2")
	err := os.Rename(disk, kept)
	if err == nil {
		err = errors.Join(os.RemoveAll(vm.dir), keepBackingImage(kept))
		vm.dir = ""
		return kept, err
	}
	if !errors.Is(err, syscall.EXDEV) {
		return disk, fmt.Errorf("move VM disk: %w", err)
	}
	// 別のファイルシステムにある大きなディスクはコピーせず、その場に残す。
	entries, err := os.ReadDir(vm.dir)
	if err != nil {
		return disk, err
	}
	for _, entry := range entries {
		if entry.Name() != "guest.qcow2" {
			if err := os.RemoveAll(filepath.Join(vm.dir, entry.Name())); err != nil {
				return disk, err
			}
		}
	}
	vm.dir = ""
	return disk, keepBackingImage(disk)
}

// keepBackingImage は、残したディスクが差分の元にする Nix ストアのイメージを、
// GC で消されないようにする。ディスクの隣に、そのイメージへの GC ルートを作る。
// ベースイメージは VM を作り直すと使われなくなり、ほかに参照がなければ消える。
func keepBackingImage(disk string) error {
	backing, err := qcow2BackingFile(disk)
	if err != nil {
		return fmt.Errorf("read the VM disk's base image: %w", err)
	}
	storePath, ok := nixStorePath(backing)
	if !ok {
		return nil
	}
	if err := addGCRoot(filepath.Join(filepath.Dir(disk), "vm-disk-base"), storePath); err != nil {
		return fmt.Errorf("keep the VM disk's base image %s: %w", backing, err)
	}
	return nil
}

// addGCRoot は、link を storePath への GC ルートにする。テストで差し替える。
var addGCRoot = func(link, storePath string) error {
	out, err := exec.Command("nix-store", "--add-root", link, "--indirect", "--realise", storePath).CombinedOutput()
	if err != nil {
		return fmt.Errorf("nix-store --add-root: %w: %s", err, bytes.TrimSpace(out))
	}
	return nil
}

// qcow2BackingFile は、qcow2 イメージが差分の元にするファイルの名前を返す。
// qcow2 でないか、元にするファイルがなければ "" を返す。
func qcow2BackingFile(disk string) (string, error) {
	f, err := os.Open(disk)
	if err != nil {
		return "", err
	}
	defer f.Close()
	var header [20]byte
	if _, err := io.ReadFull(f, header[:]); errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return "", nil
	} else if err != nil {
		return "", err
	}
	if string(header[:4]) != "QFI\xfb" {
		return "", nil
	}
	offset := binary.BigEndian.Uint64(header[8:16])
	size := binary.BigEndian.Uint32(header[16:20])
	if offset == 0 || size == 0 {
		return "", nil
	}
	// qcow2 の仕様では、名前は 1023 バイトまで。
	if size > 1023 || offset > 1<<40 {
		return "", fmt.Errorf("invalid qcow2 backing file name (offset %d, size %d)", offset, size)
	}
	name := make([]byte, size)
	if _, err := f.ReadAt(name, int64(offset)); err != nil {
		return "", err
	}
	return string(name), nil
}

// nixStorePath は、Nix ストアの中のファイルについて、それを含むストアパスを返す。
func nixStorePath(file string) (string, bool) {
	const store = "/nix/store/"
	if !strings.HasPrefix(file, store) {
		return "", false
	}
	name, _, _ := strings.Cut(strings.TrimPrefix(file, store), "/")
	if name == "" || name == "." || name == ".." {
		return "", false
	}
	return store + name, true
}

func (vm *VM) stop() error {
	if vm.Conn != nil {
		_ = vm.Conn.Close()
		vm.Conn = nil
	}
	if vm.proxy != nil {
		vm.proxy.Close()
		vm.proxy = nil
	}
	if vm.process != nil {
		// The launcher execs QEMU. Stop the whole process group to include any
		// helpers QEMU started for guest network connections.
		err := syscall.Kill(-vm.process.Pid, syscall.SIGKILL)
		if err != nil && !errors.Is(err, syscall.ESRCH) {
			return fmt.Errorf("stop VM process group: %w", err)
		}
		<-vm.done
		vm.process = nil
	}
	return nil
}
