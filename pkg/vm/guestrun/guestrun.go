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

// Package guestrun is the contract between the host side of pkg/vm and the
// init process it boots inside the VM (pkg/vm/guestinit): where the init
// finds its run spec, and the vsock ports both sides use.
package guestrun

import (
	"bufio"
	"fmt"
	"io"
	"strconv"
	"strings"
)

const (
	// InitPath is the init binary's path in the VM's initramfs; the kernel
	// command line names it with rdinit=.
	InitPath = "/.llmkube-init"
	// SpecShareTag is the virtiofs tag of the read-only share holding
	// SpecFileName.
	SpecShareTag = "llmkube-run"
	// SpecMountPath is where the init mounts the SpecShareTag share.
	SpecMountPath = "/.llmkube-run"
	// SpecFileName is the run spec's file name in the SpecShareTag share.
	SpecFileName = "spec.json"
	// EngineVsockPort is the guest port the init relays to the engine's unix
	// socket.
	EngineVsockPort = 1024
	// ControlVsockPort is the guest port the host connects to once, to stop
	// the engine and to learn its exit status.
	ControlVsockPort = 1025
)

// Share is a host directory the VM mounts with virtiofs.
type Share struct {
	Tag       string `json:"tag"`
	GuestPath string `json:"guestPath"`
	ReadOnly  bool   `json:"readOnly"`
}

// Spec is what the init runs: the engine process and the shares it mounts
// before starting it.
type Spec struct {
	// Argv is the engine's full command line; Argv[0] is resolved against
	// PATH in Env.
	Argv []string `json:"argv"`
	// Env is NAME=VALUE entries: the image's environment, then the
	// service's.
	Env        []string `json:"env"`
	WorkingDir string   `json:"workingDir,omitempty"`
	Hostname   string   `json:"hostname,omitempty"`
	Shares     []Share  `json:"shares,omitempty"`
	// EngineSocketPath is the unix socket the engine listens on, which the
	// init relays to EngineVsockPort.
	EngineSocketPath string `json:"engineSocketPath"`
	// StopGraceSeconds is how long the init waits after SIGTERM before it
	// kills the engine.
	StopGraceSeconds int `json:"stopGraceSeconds"`
}

// Control messages, one per line, on the ControlVsockPort connection.
const (
	// ControlStop asks the init to stop the engine (host to guest).
	ControlStop = "stop"
	// controlExitPrefix precedes the engine's exit status (guest to host).
	controlExitPrefix = "exit "
)

// ControlExitLine is the line the init writes when the engine exits with
// status.
func ControlExitLine(status int) string {
	return controlExitPrefix + strconv.Itoa(status) + "\n"
}

// ReadControlExit reads lines from r until the engine's exit status.
func ReadControlExit(r io.Reader) (int, error) {
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, controlExitPrefix) {
			continue
		}
		status, err := strconv.Atoi(strings.TrimPrefix(line, controlExitPrefix))
		if err != nil {
			return 0, fmt.Errorf("malformed exit line %q: %w", line, err)
		}
		return status, nil
	}
	if err := scanner.Err(); err != nil {
		return 0, err
	}
	return 0, io.EOF
}
