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

// Package vm runs one engine container in a Linux VM on Apple silicon, with
// the Mac's Metal GPU attached as a virtio-gpu device. The metal-agent runs
// it as `llmkube-metal-agent vm`, one process per VM.
package vm

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"sort"
	"strings"
)

// Command is the metal-agent subcommand that runs a VM.
const Command = "vm"

// ReadOnlyShare is a host directory the VM mounts read-only at GuestPath.
type ReadOnlyShare struct {
	HostPath  string
	GuestPath string
}

// Options is one VM's configuration: the `vm` subcommand's command line,
// which pkg/agent's VMExecutor writes.
type Options struct {
	// ImageStore caches pulled images' initramfs files, shared by every VM.
	ImageStore string
	// StateDir is this VM's own directory: its run spec share.
	StateDir string
	// Kernel is the guest kernel image.
	Kernel string
	// Image is the engine container image reference.
	Image string
	// OCILayout reads Image from a local OCI layout directory instead of a
	// registry.
	OCILayout string
	// ListenAddress is the host TCP address relayed to the engine.
	ListenAddress string
	// GuestSocketPath is the unix socket the engine listens on in the VM.
	GuestSocketPath string
	Shares          []ReadOnlyShare
	CPUs            int
	MemoryMiB       int
	// MetalGPU attaches the Mac's Metal GPU.
	MetalGPU bool
	// Env is NAME=VALUE entries applied over the image's environment.
	Env []string
	// EngineCommand replaces the image's entrypoint; nil keeps it.
	EngineCommand []string
	// EngineArgs replace the image's cmd.
	EngineArgs []string
	Hostname   string
}

// stringList is a repeatable string flag.
type stringList []string

func (l *stringList) String() string     { return strings.Join(*l, ",") }
func (l *stringList) Set(v string) error { *l = append(*l, v); return nil }

// ParseOptions parses the `vm` subcommand's arguments: flags, then `--` and
// the engine's args.
func ParseOptions(args []string, output io.Writer) (*Options, error) {
	opts := &Options{}
	fs := flag.NewFlagSet(Command, flag.ContinueOnError)
	fs.SetOutput(output)
	var shares, env, command stringList
	fs.StringVar(&opts.ImageStore, "image-store", "", "directory caching pulled images, shared by every VM")
	fs.StringVar(&opts.StateDir, "state", "", "this VM's own state directory")
	fs.StringVar(&opts.Kernel, "kernel", "", "guest kernel image")
	fs.StringVar(&opts.Image, "image", "", "engine container image reference")
	fs.StringVar(&opts.OCILayout, "oci-layout", "", "read --image from this OCI layout directory instead of a registry")
	fs.StringVar(&opts.ListenAddress, "listen", "", "host TCP address relayed to the engine (host:port)")
	fs.StringVar(&opts.GuestSocketPath, "guest-socket", "", "unix socket the engine listens on in the VM")
	fs.Var(&shares, "read-only-share", "HOST:GUEST directory mounted read-only in the VM (repeatable)")
	fs.IntVar(&opts.CPUs, "cpus", 4, "guest CPUs")
	fs.IntVar(&opts.MemoryMiB, "memory-mib", 4096, "guest memory in MiB")
	fs.BoolVar(&opts.MetalGPU, "metal-gpu", false, "attach the Mac's Metal GPU as a virtio-gpu device")
	fs.Var(&env, "env", "NAME=VALUE applied over the image's environment (repeatable)")
	fs.Var(&command, "command", "engine command word replacing the image's entrypoint (repeatable)")
	fs.StringVar(&opts.Hostname, "hostname", "", "guest hostname")
	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	opts.EngineArgs = fs.Args()
	opts.Env = env
	opts.EngineCommand = command
	for _, share := range shares {
		host, guest, ok := strings.Cut(share, ":")
		if !ok || host == "" || !strings.HasPrefix(guest, "/") {
			return nil, fmt.Errorf("--read-only-share %q is not HOST:/GUEST", share)
		}
		opts.Shares = append(opts.Shares, ReadOnlyShare{HostPath: host, GuestPath: guest})
	}
	return opts, opts.validate()
}

func (o *Options) validate() error {
	var missing []string
	for flagName, value := range map[string]string{
		"--image-store": o.ImageStore, "--state": o.StateDir, "--kernel": o.Kernel,
		"--image": o.Image, "--listen": o.ListenAddress, "--guest-socket": o.GuestSocketPath,
	} {
		if value == "" {
			missing = append(missing, flagName)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return fmt.Errorf("missing %s", strings.Join(missing, ", "))
	}
	if _, _, err := net.SplitHostPort(o.ListenAddress); err != nil {
		return fmt.Errorf("--listen %q: %w", o.ListenAddress, err)
	}
	if !strings.HasPrefix(o.GuestSocketPath, "/") {
		return errors.New("--guest-socket must be an absolute guest path")
	}
	if o.CPUs < 1 {
		return fmt.Errorf("--cpus %d must be at least 1", o.CPUs)
	}
	if o.MemoryMiB < 256 {
		return fmt.Errorf("--memory-mib %d must be at least 256", o.MemoryMiB)
	}
	return nil
}
