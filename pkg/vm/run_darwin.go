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

package vm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/defilantech/llmkube/pkg/vm/guestrun"
)

const (
	// imagePullTimeout bounds resolving and unpacking the engine image.
	imagePullTimeout = 15 * time.Minute
	// engineStopGrace is how long the guest init waits after SIGTERM before
	// it kills the engine.
	engineStopGrace = 10 * time.Second
	// stopExitStatus is the status Run returns after a SIGTERM stop, as a
	// process killed by SIGTERM reports.
	stopExitStatus = 128 + int(syscall.SIGTERM)
)

// Main runs the `vm` subcommand and returns its exit status.
func Main(args []string) int {
	opts, err := ParseOptions(args, os.Stderr)
	if err != nil {
		fmt.Fprintf(os.Stderr, "llmkube-vm: %v\n", err)
		return 2
	}
	status, err := Run(opts)
	if err != nil {
		fmt.Fprintf(os.Stderr, "llmkube-vm: %v\n", err)
	}
	return status
}

// Run boots the VM, relays opts.ListenAddress to the engine, and returns
// the engine's exit status once the VM stops.
func Run(opts *Options) (int, error) {
	logf := newHostLogger()
	if err := loadFrameworks(); err != nil {
		return 1, err
	}
	if class("VZVirtualMachine") == 0 {
		return 1, errors.New("Virtualization.framework has no VZVirtualMachine")
	}
	if opts.MetalGPU && !metalGPUAvailable() {
		return 1, errors.New("the Metal GPU device needs macOS 27 or later (VZCustomVirtioDevice)")
	}
	guestInitBinary, err := guestInit()
	if err != nil {
		return 1, err
	}

	pullContext, cancel := context.WithTimeout(context.Background(), imagePullTimeout)
	image, err := resolveEngineImage(pullContext, opts.ImageStore, opts.Image, opts.OCILayout, guestInitBinary)
	cancel()
	if err != nil {
		return 1, err
	}
	logf("image %s (%s), initramfs %s", opts.Image, image.Digest, image.Initramfs)

	shares, err := writeRunSpec(opts, image)
	if err != nil {
		return 1, err
	}

	var gpu *metalGPUDevice
	if opts.MetalGPU {
		if gpu, err = newMetalGPUDevice(func(line string) { logf("%s", line) }); err != nil {
			return 1, err
		}
	}
	machine, err := newVirtualMachine(virtualMachineConfig{
		Kernel: opts.Kernel, Initramfs: image.Initramfs, CPUs: opts.CPUs, MemoryMiB: opts.MemoryMiB,
		Shares: shares, ConsoleFile: os.Stdout, GPU: gpu,
	})
	if err != nil {
		return 1, err
	}

	listener, err := net.Listen("tcp", opts.ListenAddress)
	if err != nil {
		return 1, fmt.Errorf("listen on %s: %w", opts.ListenAddress, err)
	}
	defer func() { _ = listener.Close() }()

	bootStart := time.Now()
	if err := machine.start(); err != nil {
		return 1, err
	}
	logf("VM started in %s (cpus=%d memory=%dMiB metalGPU=%t)", time.Since(bootStart).Round(time.Millisecond),
		opts.CPUs, opts.MemoryMiB, opts.MetalGPU)

	go relayListener(listener, machine)
	control := &hostControl{machine: machine}
	go control.connect(logf)

	signals := make(chan os.Signal, 2)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT)
	defer signal.Stop(signals)

	stopRequested := false
	for {
		select {
		case sig := <-signals:
			if stopRequested {
				continue
			}
			stopRequested = true
			logf("%s: stopping the engine", sig)
			if !control.requestStop() {
				machine.forceStop()
				continue
			}
			time.AfterFunc(engineStopGrace+5*time.Second, func() {
				logf("the engine did not stop in time: stopping the VM")
				machine.forceStop()
			})
		case <-machine.stopped:
			if machine.stopMessage != "" {
				logf("VM stopped: %s", machine.stopMessage)
			}
			if stopRequested {
				return stopExitStatus, nil
			}
			if status, ok := control.exitStatus(); ok {
				return status, nil
			}
			return 1, errors.New("the VM stopped without reporting the engine's exit status")
		}
	}
}

// newHostLogger writes rate-limited, escaped lines to stderr: guest-supplied
// text reaches them.
func newHostLogger() func(string, ...any) {
	limiter := &deviceLogLimiter{perSecond: 200}
	return func(format string, args ...any) {
		line := limiter.deviceLogLine(time.Now(), fmt.Sprintf(format, args...))
		if line != "" {
			fmt.Fprintf(os.Stderr, "llmkube-vm: %s\n", line)
		}
	}
}

// writeRunSpec writes the guest init's run spec into a fresh spec share and
// returns every virtiofs share the VM mounts.
func writeRunSpec(opts *Options, image *engineImage) ([]virtiofsShare, error) {
	specDir := filepath.Join(opts.StateDir, "run")
	if err := os.RemoveAll(specDir); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(specDir, 0o700); err != nil {
		return nil, err
	}
	spec := guestrun.Spec{
		Argv:             engineArgv(image.Config, opts.EngineCommand, opts.EngineArgs),
		Env:              engineEnv(image.Config.Env, opts.Env),
		WorkingDir:       image.Config.WorkingDir,
		Hostname:         opts.Hostname,
		EngineSocketPath: opts.GuestSocketPath,
		StopGraceSeconds: int(engineStopGrace / time.Second),
	}
	if len(spec.Argv) == 0 {
		return nil, fmt.Errorf("image %s has no entrypoint or cmd, and the service sets no command", opts.Image)
	}
	shares := []virtiofsShare{{Tag: guestrun.SpecShareTag, HostPath: specDir, ReadOnly: true}}
	for i, share := range opts.Shares {
		tag := fmt.Sprintf("share%d", i)
		spec.Shares = append(spec.Shares, guestrun.Share{Tag: tag, GuestPath: share.GuestPath, ReadOnly: true})
		shares = append(shares, virtiofsShare{Tag: tag, HostPath: share.HostPath, ReadOnly: true})
	}
	raw, err := json.MarshalIndent(spec, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(specDir, guestrun.SpecFileName), raw, 0o600); err != nil {
		return nil, err
	}
	return shares, nil
}

// relayListener splices each host connection to a new vsock connection to
// the guest init's engine relay.
func relayListener(listener net.Listener, machine *virtualMachine) {
	for {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		go func() {
			defer func() { _ = conn.Close() }()
			guest, err := machine.connectVsock(guestrun.EngineVsockPort)
			if err != nil {
				return
			}
			defer func() { _ = guest.Close() }()
			done := make(chan struct{}, 2)
			go func() {
				_, _ = io.Copy(guest, conn)
				_ = syscall.Shutdown(int(guest.Fd()), syscall.SHUT_WR)
				done <- struct{}{}
			}()
			go func() {
				_, _ = io.Copy(conn, guest)
				if tcp, ok := conn.(*net.TCPConn); ok {
					_ = tcp.CloseWrite()
				}
				done <- struct{}{}
			}()
			<-done
			<-done
		}()
	}
}

// hostControl is the host end of the guest init's control port.
type hostControl struct {
	machine *virtualMachine
	mu      sync.Mutex
	conn    *os.File
	status  int
	hasExit bool
}

// connect retries until the guest init listens, then waits for the
// engine's exit status.
func (c *hostControl) connect(logf func(string, ...any)) {
	for {
		select {
		case <-c.machine.stopped:
			return
		default:
		}
		conn, err := c.machine.connectVsock(guestrun.ControlVsockPort)
		if err != nil {
			time.Sleep(200 * time.Millisecond)
			continue
		}
		c.mu.Lock()
		c.conn = conn
		c.mu.Unlock()
		status, err := guestrun.ReadControlExit(conn)
		if err != nil {
			logf("control connection closed: %v", err)
			return
		}
		c.mu.Lock()
		c.status, c.hasExit = status, true
		c.mu.Unlock()
		return
	}
}

// requestStop asks the guest init to stop the engine; false when the
// control connection is not up yet.
func (c *hostControl) requestStop() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn == nil {
		return false
	}
	_, err := io.WriteString(c.conn, guestrun.ControlStop+"\n")
	return err == nil
}

func (c *hostControl) exitStatus() (int, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.status, c.hasExit
}
