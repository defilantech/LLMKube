//go:build linux

/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Command guestinit is PID 1 of a pkg/vm VM: it mounts the kernel
// filesystems and the run spec's shares, starts the engine, relays the
// engine's unix socket to a vsock port, reaps every process, and powers the
// VM off when the engine exits.
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/defilantech/llmkube/pkg/vm/guestrun"
)

func main() {
	status := run()
	unix.Sync()
	fmt.Fprintf(os.Stderr, "llmkube-init: engine exited with status %d, powering off\n", status)
	_ = unix.Reboot(unix.LINUX_REBOOT_CMD_POWER_OFF)
	select {}
}

// run returns the engine's exit status, or 127 when it never started.
func run() int {
	if err := mountKernelFilesystems(); err != nil {
		fmt.Fprintf(os.Stderr, "llmkube-init: %v\n", err)
		return 127
	}
	spec, err := readSpec()
	if err != nil {
		fmt.Fprintf(os.Stderr, "llmkube-init: %v\n", err)
		return 127
	}
	if spec.Hostname != "" {
		_ = unix.Sethostname([]byte(spec.Hostname))
	}
	if err := bringUpLoopback(); err != nil {
		fmt.Fprintf(os.Stderr, "llmkube-init: loopback: %v\n", err)
	}
	for _, share := range spec.Shares {
		if err := mountShare(share); err != nil {
			fmt.Fprintf(os.Stderr, "llmkube-init: %v\n", err)
			return 127
		}
	}
	if dir := filepath.Dir(spec.EngineSocketPath); dir != "" {
		_ = os.MkdirAll(dir, 0o755)
	}

	signals := make(chan os.Signal, 8)
	signal.Notify(signals, syscall.SIGCHLD)

	engine, err := startEngine(spec)
	if err != nil {
		fmt.Fprintf(os.Stderr, "llmkube-init: %v\n", err)
		return 127
	}

	control := newControlChannel()
	go control.accept(func() { stopEngine(engine, time.Duration(spec.StopGraceSeconds)*time.Second) })
	go relayEngineSocket(spec.EngineSocketPath)

	status := reapUntilExit(signals, engine.Pid)
	control.sendExit(status)
	return status
}

func mountKernelFilesystems() error {
	mounts := []struct{ source, target, fstype, data string }{
		{"proc", "/proc", "proc", ""},
		{"sysfs", "/sys", "sysfs", ""},
		{"devtmpfs", "/dev", "devtmpfs", "mode=0755"},
		{"devpts", "/dev/pts", "devpts", "newinstance,ptmxmode=0666,mode=0620"},
		{"tmpfs", "/dev/shm", "tmpfs", "mode=1777"},
		{"tmpfs", "/run", "tmpfs", "mode=0755"},
	}
	for _, m := range mounts {
		if err := os.MkdirAll(m.target, 0o755); err != nil {
			return fmt.Errorf("mkdir %s: %w", m.target, err)
		}
		if err := unix.Mount(m.source, m.target, m.fstype, unix.MS_NOSUID, m.data); err != nil && err != unix.EBUSY {
			return fmt.Errorf("mount %s on %s: %w", m.fstype, m.target, err)
		}
	}
	return nil
}

func readSpec() (*guestrun.Spec, error) {
	if err := mountShare(guestrun.Share{
		Tag: guestrun.SpecShareTag, GuestPath: guestrun.SpecMountPath, ReadOnly: true,
	}); err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(filepath.Join(guestrun.SpecMountPath, guestrun.SpecFileName))
	if err != nil {
		return nil, fmt.Errorf("read run spec: %w", err)
	}
	var spec guestrun.Spec
	if err := json.Unmarshal(raw, &spec); err != nil {
		return nil, fmt.Errorf("parse run spec: %w", err)
	}
	if len(spec.Argv) == 0 {
		return nil, fmt.Errorf("run spec has no command")
	}
	return &spec, nil
}

func mountShare(share guestrun.Share) error {
	if err := os.MkdirAll(share.GuestPath, 0o755); err != nil {
		return fmt.Errorf("mkdir %s: %w", share.GuestPath, err)
	}
	var flags uintptr = unix.MS_NODEV | unix.MS_NOSUID
	if share.ReadOnly {
		flags |= unix.MS_RDONLY
	}
	if err := unix.Mount(share.Tag, share.GuestPath, "virtiofs", flags, ""); err != nil {
		return fmt.Errorf("mount virtiofs %s on %s: %w", share.Tag, share.GuestPath, err)
	}
	return nil
}

func bringUpLoopback() error {
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM, 0)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(fd) }()
	ifreq, err := unix.NewIfreq("lo")
	if err != nil {
		return err
	}
	if err := unix.IoctlIfreq(fd, unix.SIOCGIFFLAGS, ifreq); err != nil {
		return err
	}
	ifreq.SetUint16(ifreq.Uint16() | unix.IFF_UP)
	return unix.IoctlIfreq(fd, unix.SIOCSIFFLAGS, ifreq)
}

func startEngine(spec *guestrun.Spec) (*os.Process, error) {
	argv0, err := lookPath(spec.Argv[0], spec.Env)
	if err != nil {
		return nil, err
	}
	dir := spec.WorkingDir
	if dir == "" {
		dir = "/"
	}
	console := []*os.File{os.Stdin, os.Stdout, os.Stderr}
	process, err := os.StartProcess(argv0, spec.Argv, &os.ProcAttr{
		Dir:   dir,
		Env:   spec.Env,
		Files: console,
		Sys:   &syscall.SysProcAttr{Setsid: true},
	})
	if err != nil {
		return nil, fmt.Errorf("start %s: %w", argv0, err)
	}
	fmt.Fprintf(os.Stderr, "llmkube-init: started %s (pid %d)\n", argv0, process.Pid)
	return process, nil
}

// lookPath resolves name against the PATH in env, as a shell would.
func lookPath(name string, env []string) (string, error) {
	if strings.Contains(name, "/") {
		return name, nil
	}
	path := "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	for _, entry := range env {
		if value, ok := strings.CutPrefix(entry, "PATH="); ok {
			path = value
		}
	}
	for _, dir := range filepath.SplitList(path) {
		candidate := filepath.Join(dir, name)
		if info, err := os.Stat(candidate); err == nil && info.Mode().IsRegular() && info.Mode()&0o111 != 0 {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("%s: not found in PATH %s", name, path)
}

// stopEngine sends SIGTERM to the engine's session, and SIGKILL after grace.
func stopEngine(engine *os.Process, grace time.Duration) {
	_ = unix.Kill(-engine.Pid, unix.SIGTERM)
	time.AfterFunc(grace, func() { _ = unix.Kill(-engine.Pid, unix.SIGKILL) })
}

// reapUntilExit reaps every child on SIGCHLD and returns the engine's exit
// status as a shell reports it.
func reapUntilExit(signals <-chan os.Signal, enginePID int) int {
	for range signals {
		for {
			var ws unix.WaitStatus
			pid, err := unix.Wait4(-1, &ws, unix.WNOHANG, nil)
			if pid <= 0 || err != nil {
				break
			}
			if pid != enginePID {
				continue
			}
			if ws.Signaled() {
				return 128 + int(ws.Signal())
			}
			return ws.ExitStatus()
		}
	}
	return 1
}

// controlChannel is the single host connection on ControlVsockPort.
type controlChannel struct {
	mu   sync.Mutex
	conn *os.File
}

func newControlChannel() *controlChannel { return &controlChannel{} }

func (c *controlChannel) accept(onStop func()) {
	conn, err := acceptVsock(guestrun.ControlVsockPort)
	if err != nil {
		fmt.Fprintf(os.Stderr, "llmkube-init: control port: %v\n", err)
		return
	}
	c.mu.Lock()
	c.conn = conn
	c.mu.Unlock()
	buf := make([]byte, 64)
	for {
		n, err := conn.Read(buf)
		if n > 0 && strings.Contains(string(buf[:n]), guestrun.ControlStop) {
			onStop()
		}
		if err != nil {
			return
		}
	}
}

func (c *controlChannel) sendExit(status int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn != nil {
		_, _ = io.WriteString(c.conn, guestrun.ControlExitLine(status))
	}
}

// acceptVsock listens on port and returns the first connection.
func acceptVsock(port uint32) (*os.File, error) {
	listener, err := listenVsock(port)
	if err != nil {
		return nil, err
	}
	defer func() { _ = unix.Close(listener) }()
	fd, _, err := unix.Accept(listener)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), fmt.Sprintf("vsock:%d", port)), nil
}

func listenVsock(port uint32) (int, error) {
	fd, err := unix.Socket(unix.AF_VSOCK, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return -1, fmt.Errorf("vsock socket: %w", err)
	}
	if err := unix.Bind(fd, &unix.SockaddrVM{CID: unix.VMADDR_CID_ANY, Port: port}); err != nil {
		_ = unix.Close(fd)
		return -1, fmt.Errorf("vsock bind %d: %w", port, err)
	}
	if err := unix.Listen(fd, 64); err != nil {
		_ = unix.Close(fd)
		return -1, fmt.Errorf("vsock listen %d: %w", port, err)
	}
	return fd, nil
}

// relayEngineSocket accepts host connections on EngineVsockPort and splices
// each to a new connection to the engine's unix socket.
func relayEngineSocket(socketPath string) {
	listener, err := listenVsock(guestrun.EngineVsockPort)
	if err != nil {
		fmt.Fprintf(os.Stderr, "llmkube-init: engine relay: %v\n", err)
		return
	}
	for {
		fd, _, err := unix.Accept(listener)
		if err != nil {
			if err == unix.EINTR {
				continue
			}
			fmt.Fprintf(os.Stderr, "llmkube-init: engine relay accept: %v\n", err)
			return
		}
		go spliceToEngine(os.NewFile(uintptr(fd), "vsock:engine"), socketPath)
	}
}

func spliceToEngine(host *os.File, socketPath string) {
	defer func() { _ = host.Close() }()
	engine, err := net.Dial("unix", socketPath)
	if err != nil {
		return
	}
	defer func() { _ = engine.Close() }()
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(engine, host); _ = engine.(*net.UnixConn).CloseWrite(); done <- struct{}{} }()
	go func() {
		_, _ = io.Copy(host, engine)
		_ = unix.Shutdown(int(host.Fd()), unix.SHUT_WR)
		done <- struct{}{}
	}()
	<-done
	<-done
}
