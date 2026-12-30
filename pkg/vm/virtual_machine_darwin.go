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
	"errors"
	"fmt"
	"os"
	"sync"
	"syscall"
	"unsafe"

	"github.com/ebitengine/purego/objc"

	"github.com/defilantech/llmkube/pkg/vm/guestrun"
)

// guestKernelCommandLine boots the initramfs's init on the virtio console.
const guestKernelCommandLine = "console=hvc0 rdinit=" + guestrun.InitPath + " panic=-1"

// virtualMachineConfig is what one VM boots.
type virtualMachineConfig struct {
	Kernel    string
	Initramfs string
	CPUs      int
	MemoryMiB int
	// Shares are virtiofs devices: tag to host directory.
	Shares []virtiofsShare
	// ConsoleFile receives the guest console.
	ConsoleFile *os.File
	GPU         *metalGPUDevice
}

type virtiofsShare struct {
	Tag      string
	HostPath string
	ReadOnly bool
}

// virtualMachine is a running VZVirtualMachine; every call on it runs on its
// queue.
type virtualMachine struct {
	queue    dispatchQueue
	instance objc.ID
	delegate objc.ID
	// stopped is closed when the guest stops or the VM stops with an error.
	stopped     chan struct{}
	stopOnce    sync.Once
	stopMessage string
}

var (
	activeVirtualMachine *virtualMachine
	vmDelegateClass      objc.Class
	vmDelegateOnce       sync.Once
	vmDelegateErr        error
)

func registerVMDelegateClass() error {
	vmDelegateOnce.Do(func() {
		var protocols []*objc.Protocol
		if p := objc.GetProtocol("VZVirtualMachineDelegate"); p != nil {
			protocols = append(protocols, p)
		}
		vmDelegateClass, vmDelegateErr = objc.RegisterClass("LLMKubeVMDelegate", objc.GetClass("NSObject"), protocols, nil,
			[]objc.MethodDef{
				{Cmd: sel("guestDidStopVirtualMachine:"), Fn: func(_ objc.ID, _ objc.SEL, _ objc.ID) {
					if vm := activeVirtualMachine; vm != nil {
						vm.markStopped("")
					}
				}},
				{Cmd: sel("virtualMachine:didStopWithError:"), Fn: func(_ objc.ID, _ objc.SEL, _ objc.ID, err objc.ID) {
					if vm := activeVirtualMachine; vm != nil {
						vm.markStopped(nsErrorText(err))
					}
				}},
			})
	})
	return vmDelegateErr
}

func (v *virtualMachine) markStopped(message string) {
	v.stopOnce.Do(func() {
		v.stopMessage = message
		close(v.stopped)
	})
}

// newVirtualMachine validates config and creates the VM on its own queue.
func newVirtualMachine(config virtualMachineConfig) (*virtualMachine, error) {
	if err := registerVMDelegateClass(); err != nil {
		return nil, fmt.Errorf("register the VM delegate: %w", err)
	}
	v := &virtualMachine{queue: newDispatchQueue("llmkube.vm.machine"), stopped: make(chan struct{})}
	var buildErr error
	withAutoreleasePool(func() {
		configuration, err := buildVirtualMachineConfiguration(config)
		if err != nil {
			buildErr = err
			return
		}
		v.delegate = sendID(objc.ID(vmDelegateClass), sel("new"))
		activeVirtualMachine = v
		v.queue.sync(func() {
			withAutoreleasePool(func() {
				v.instance = objc.Send[objc.ID](alloc("VZVirtualMachine"), sel("initWithConfiguration:queue:"),
					configuration, uintptr(v.queue))
				sendVoidID(v.instance, sel("setDelegate:"), v.delegate)
			})
		})
	})
	if buildErr != nil {
		return nil, buildErr
	}
	if v.instance == 0 {
		return nil, errors.New("VZVirtualMachine initWithConfiguration:queue: failed")
	}
	return v, nil
}

func buildVirtualMachineConfiguration(config virtualMachineConfig) (objc.ID, error) {
	bootLoader := sendIDWithID(alloc("VZLinuxBootLoader"), sel("initWithKernelURL:"), fileURL(config.Kernel))
	sendVoidID(bootLoader, sel("setCommandLine:"), nsString(guestKernelCommandLine))
	if config.Initramfs != "" {
		sendVoidID(bootLoader, sel("setInitialRamdiskURL:"), fileURL(config.Initramfs))
	}
	defer release(bootLoader)

	configuration := sendID(newObject("VZVirtualMachineConfiguration"), sel("autorelease"))
	sendVoidID(configuration, sel("setBootLoader:"), bootLoader)
	//nolint:gosec // G115: ParseOptions requires at least 1
	sendVoidUint(configuration, sel("setCPUCount:"), uint64(config.CPUs))
	sendVoidUint(configuration, sel("setMemorySize:"), uint64(config.MemoryMiB)<<20) //nolint:gosec // G115: at least 256

	entropy := newObject("VZVirtioEntropyDeviceConfiguration")
	sendVoidID(configuration, sel("setEntropyDevices:"), nsArray(entropy))
	release(entropy)

	sendVoidID(configuration, sel("setSerialPorts:"), nsArray(consolePort(config.ConsoleFile)))

	shares := make([]objc.ID, 0, len(config.Shares))
	for _, share := range config.Shares {
		directory := objc.Send[objc.ID](alloc("VZSharedDirectory"), sel("initWithURL:readOnly:"),
			fileURL(share.HostPath), share.ReadOnly)
		single := sendIDWithID(alloc("VZSingleDirectoryShare"), sel("initWithDirectory:"), directory)
		device := sendIDWithID(alloc("VZVirtioFileSystemDeviceConfiguration"), sel("initWithTag:"), nsString(share.Tag))
		sendVoidID(device, sel("setShare:"), single)
		release(directory)
		release(single)
		shares = append(shares, sendID(device, sel("autorelease")))
	}
	sendVoidID(configuration, sel("setDirectorySharingDevices:"), nsArray(shares...))

	socket := newObject("VZVirtioSocketDeviceConfiguration")
	sendVoidID(configuration, sel("setSocketDevices:"), nsArray(socket))
	release(socket)

	if config.GPU != nil {
		sendVoidID(configuration, sel("setCustomVirtioDevices:"), nsArray(config.GPU.configuration()))
	}

	var nsError objc.ID
	//nolint:gosec // G103: an NSError out-parameter
	if !objc.Send[bool](configuration, sel("validateWithError:"), unsafe.Pointer(&nsError)) {
		return 0, fmt.Errorf("VM configuration: %s", nsErrorText(nsError))
	}
	return configuration, nil
}

// consolePort is a virtio console writing to file (autoreleased).
func consolePort(file *os.File) objc.ID {
	//nolint:gosec // G115: a file descriptor fits an int
	handle := objc.Send[objc.ID](alloc("NSFileHandle"), sel("initWithFileDescriptor:closeOnDealloc:"),
		int32(file.Fd()), false)
	attachment := objc.Send[objc.ID](alloc("VZFileHandleSerialPortAttachment"),
		sel("initWithFileHandleForReading:fileHandleForWriting:"), objc.ID(0), handle)
	release(handle)
	port := newObject("VZVirtioConsoleDeviceSerialPortConfiguration")
	sendVoidID(port, sel("setAttachment:"), attachment)
	release(attachment)
	return sendID(port, sel("autorelease"))
}

// start boots the VM and waits for VZ to report it running or failed.
func (v *virtualMachine) start() error {
	result := make(chan string, 1)
	v.queue.sync(func() {
		completion := errorCompletion(func(errorText string, _ int64) { result <- errorText })
		v.instance.Send(sel("startWithCompletionHandler:"), completion)
		completion.Release()
	})
	if errorText := <-result; errorText != "" {
		return fmt.Errorf("start the VM: %s", errorText)
	}
	return nil
}

// forceStop stops the VM at once, as pulling the plug would.
func (v *virtualMachine) forceStop() {
	done := make(chan struct{})
	v.queue.async(func() {
		completion := errorCompletion(func(string, int64) { close(done) })
		v.instance.Send(sel("stopWithCompletionHandler:"), completion)
		completion.Release()
	})
	<-done
	v.markStopped("")
}

// connectVsock connects to guest port and returns the connection's socket,
// duplicated so it outlives the VZVirtioSocketConnection.
func (v *virtualMachine) connectVsock(port uint32) (*os.File, error) {
	type outcome struct {
		fd  int
		err error
	}
	result := make(chan outcome, 1)
	v.queue.async(func() {
		withAutoreleasePool(func() {
			devices := nsArrayItems(sendID(v.instance, sel("socketDevices")))
			if len(devices) == 0 {
				result <- outcome{err: errors.New("the VM has no socket device")}
				return
			}
			completion := objc.NewBlock(func(_ objc.Block, connection objc.ID, nsError objc.ID) {
				if connection == 0 {
					result <- outcome{err: fmt.Errorf("vsock connect %d: %s", port, nsErrorText(nsError))}
					return
				}
				fd, err := syscall.Dup(int(objc.Send[int32](connection, sel("fileDescriptor"))))
				result <- outcome{fd: fd, err: err}
			})
			devices[0].Send(sel("connectToPort:completionHandler:"), port, completion)
			completion.Release()
		})
	})
	got := <-result
	if got.err != nil {
		return nil, got.err
	}
	syscall.CloseOnExec(got.fd)
	return os.NewFile(uintptr(got.fd), fmt.Sprintf("vsock:%d", port)), nil
}
