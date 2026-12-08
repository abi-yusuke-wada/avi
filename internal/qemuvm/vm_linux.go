package qemuvm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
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
		err = os.RemoveAll(vm.dir)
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
	return disk, nil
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
