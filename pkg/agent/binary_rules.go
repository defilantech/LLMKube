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

package agent

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	goruntime "runtime"
	"slices"
	"strings"

	"github.com/defilantech/llmkube/pkg/agent/policy"
)

// agentBinaryName is the command[0] of an exec probe or lifecycle handler
// that runs this agent's own binary.
const agentBinaryName = "llmkube-metal-agent"

// systemBinaryDirectories are the directories a MetalRuntime binary or exec
// command may not resolve into unless --allowed-binary-roots names one: they
// hold the host's shells and general tools.
var systemBinaryDirectories = []string{"/bin", "/sbin", "/usr/bin", "/usr/sbin"}

// darwinSystemBinaryDirectories are the macOS additions to
// systemBinaryDirectories.
var darwinSystemBinaryDirectories = []string{"/System", "/Library/Apple"}

// refusedBinaryDirectories returns the system binary directories of goos.
func refusedBinaryDirectories(goos string) []string {
	dirs := slices.Clone(systemBinaryDirectories)
	if goos == "darwin" {
		dirs = append(dirs, darwinSystemBinaryDirectories...)
	}
	return dirs
}

// bareProgramNameRE matches a program name with no directory and no
// placeholder, as the MetalRuntime CRD's spec.binary pattern does.
var bareProgramNameRE = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._+-]*$`)

// binaryRules resolves the programs a MetalRuntime runs on this host and
// refuses one that resolves into a system binary directory outside
// --allowed-binary-roots.
type binaryRules struct {
	// refusedDirectories are refusedBinaryDirectories, each also as its
	// symlink-resolved path.
	refusedDirectories []string
	// allowedRoots is --allowed-binary-roots, symlink-resolved.
	allowedRoots policy.Roots
	lookPath     func(file string) (string, error)
	// agentExecutable returns the path of the running agent binary.
	agentExecutable func() (string, error)
}

// newBinaryRules builds the rules of goos with the resolved allowedRoots.
func newBinaryRules(goos string, allowedRoots policy.Roots) binaryRules {
	var refused []string
	for _, dir := range refusedBinaryDirectories(goos) {
		refused = append(refused, dir)
		if resolved, err := filepath.EvalSymlinks(dir); err == nil && resolved != dir {
			refused = append(refused, resolved)
		}
	}
	return binaryRules{
		refusedDirectories: refused,
		allowedRoots:       allowedRoots,
		lookPath:           exec.LookPath,
		agentExecutable:    os.Executable,
	}
}

// ParseAllowedBinaryRoots resolves --allowed-binary-roots: each entry must be
// an absolute path to an existing directory inside one of the system binary
// directories of goos, since a binary anywhere else is allowed without it.
func ParseAllowedBinaryRoots(entries []string, goos string) (policy.Roots, error) {
	var roots []string
	for _, entry := range entries {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		if !filepath.IsAbs(entry) {
			return policy.Roots{}, fmt.Errorf("allowed binary root %q must be an absolute path", entry)
		}
		info, err := os.Stat(entry)
		if err != nil {
			return policy.Roots{}, fmt.Errorf("allowed binary root %q: %w", entry, err)
		}
		if !info.IsDir() {
			return policy.Roots{}, fmt.Errorf("allowed binary root %q is not a directory", entry)
		}
		roots = append(roots, entry)
	}
	resolved, _, err := policy.NewRoots(roots, "")
	if err != nil {
		return policy.Roots{}, err
	}
	rules := newBinaryRules(goos, policy.Roots{})
	for i, dir := range resolved.Dirs() {
		if rules.refusedDirectory(dir) == "" {
			return policy.Roots{}, fmt.Errorf("allowed binary root %q is outside the system binary directories (%s); "+
				"binaries outside them are allowed without --allowed-binary-roots",
				roots[i], strings.Join(refusedBinaryDirectories(goos), ", "))
		}
	}
	return resolved, nil
}

// refusedDirectory returns the system binary directory resolved lies in, or
// "" when it lies in none. Zero-value rules refuse this host's system
// binary directories.
func (r binaryRules) refusedDirectory(resolved string) string {
	refused := r.refusedDirectories
	if refused == nil {
		refused = newBinaryRules(goruntime.GOOS, policy.Roots{}).refusedDirectories
	}
	for _, dir := range refused {
		if resolved == dir || strings.HasPrefix(resolved, strings.TrimSuffix(dir, "/")+"/") {
			return dir
		}
	}
	return ""
}

// BinaryRefusedError is a MetalRuntime program that resolves into a system
// binary directory outside --allowed-binary-roots.
type BinaryRefusedError struct {
	Binary          string
	ResolvedPath    string
	SystemDirectory string
}

func (e *BinaryRefusedError) Error() string {
	return fmt.Sprintf("binary %q resolves to %s, inside the system directory %s, which MetalRuntime programs may "+
		"not run from; install the engine outside the system directories, or start the agent with "+
		"--allowed-binary-roots %s", e.Binary, e.ResolvedPath, e.SystemDirectory, e.SystemDirectory)
}

// errBinaryNotOnPath marks a program the agent's $PATH does not hold.
var errBinaryNotOnPath = errors.New("not on the agent's $PATH")

// resolve returns the path program runs from: the agent's own binary for
// agentBinaryName, otherwise the program found on the agent's $PATH with
// symlinks followed. A program with a directory, one not on $PATH, and one
// that resolves into a system binary directory outside allowedRoots are
// refused.
func (r binaryRules) resolve(program string) (string, error) {
	if !bareProgramNameRE.MatchString(program) {
		return "", fmt.Errorf("binary %q must be a bare program name, looked up on the agent's $PATH, "+
			"with no directory or placeholder", program)
	}
	if program == agentBinaryName {
		agentExecutable := r.agentExecutable
		if agentExecutable == nil {
			agentExecutable = os.Executable
		}
		self, err := agentExecutable()
		if err != nil {
			return "", fmt.Errorf("locate the agent's own binary for %q: %w", program, err)
		}
		if resolved, err := filepath.EvalSymlinks(self); err == nil {
			return resolved, nil
		}
		return self, nil
	}
	lookPath := r.lookPath
	if lookPath == nil {
		lookPath = exec.LookPath
	}
	found, err := lookPath(program)
	if err != nil {
		return "", fmt.Errorf("binary %q is %w", program, errBinaryNotOnPath)
	}
	resolved, err := filepath.EvalSymlinks(found)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", fmt.Errorf("binary %q is %w", program, errBinaryNotOnPath)
		}
		return "", fmt.Errorf("resolve binary %q at %s: %w", program, found, err)
	}
	if dir := r.refusedDirectory(resolved); dir != "" && !r.allowedRoots.Contains(resolved) {
		return "", &BinaryRefusedError{Binary: program, ResolvedPath: resolved, SystemDirectory: dir}
	}
	return resolved, nil
}

// checkCommand refuses an exec command whose command[0] does not resolve,
// and the agent's own binary with any subcommand but ProbeCommand.
// It returns command[0]'s resolved path.
func (r binaryRules) checkCommand(command []string) (string, error) {
	if len(command) == 0 {
		return "", errors.New("exec command is empty")
	}
	if command[0] == agentBinaryName && (len(command) < 2 || command[1] != ProbeCommand) {
		return "", fmt.Errorf("exec command %q: a MetalRuntime may run the agent's own binary only as %q",
			strings.Join(command, " "), agentBinaryName+" "+ProbeCommand)
	}
	return r.resolve(command[0])
}
