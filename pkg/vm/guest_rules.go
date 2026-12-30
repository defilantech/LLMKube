//go:build darwin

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
	"regexp"
	"strings"
)

// deviceLimits is what one VM's guest may use on this Mac. Each limit fails
// the request that would cross it instead of letting a guest exhaust the
// Mac's memory or file descriptors.
type deviceLimits struct {
	// MaxContexts is live contexts (render-node opens) at once.
	MaxContexts int
	// MaxBlobs is live blobs.
	MaxBlobs int
	// MaxBlobBytes is bytes of live blobs, mappable or not.
	MaxBlobBytes uint64
	// MaxRequestBytes is one control request's bytes; Linux does not bound
	// an EXECBUFFER's size.
	MaxRequestBytes uint64
	// MaxInFlightPerContext is command buffers one context may have
	// outstanding.
	MaxInFlightPerContext int
	// MaxObjectsPerContext is libraries, pipelines and events one context
	// may hold, compiles in flight included.
	MaxObjectsPerContext int
}

// defaultDeviceLimits bounds blob memory by what Metal recommends the
// device keep resident.
func defaultDeviceLimits(recommendedMaxWorkingSetSize uint64) deviceLimits {
	return deviceLimits{
		MaxContexts:           64,
		MaxBlobs:              16_384,
		MaxBlobBytes:          recommendedMaxWorkingSetSize,
		MaxRequestBytes:       64 << 20,
		MaxInFlightPerContext: 32,
		MaxObjectsPerContext:  4096,
	}
}

// Metal limits the device checks itself: release Metal writes at an
// index-scaled offset without checking the threadgroup memory index, and
// asserts on a function constant index of 65,536 or more.
const (
	maxThreadgroupMemoryIndex = 31
	maxFunctionConstantIndex  = 65_536
)

// preprocessorMacroIsSafe reports whether a guest may define name=value:
// Metal passes each macro to the compiler front end, which splits a value
// on whitespace into further arguments, so names are identifiers and values
// are short, printable and free of spaces, quotes and backslashes.
func preprocessorMacroIsSafe(name, value string) bool {
	if len(name) < 1 || len(name) > 256 || len(value) > 256 {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		letter := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '_'
		digit := c >= '0' && c <= '9'
		if !letter && (i == 0 || !digit) {
			return false
		}
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if c <= 0x20 || c >= 0x7f || c == '"' || c == '\'' || c == '\\' {
			return false
		}
	}
	return true
}

var compilerDiagnosticHeader = regexp.MustCompile(`^(.+?):\d+:\d+: (fatal error|error|warning|note|remark):`)

// guestSafeDiagnostics keeps only compiler diagnostics about the guest's own
// source (program_source): Metal quotes every file a source #includes, so
// the rest could show the guest host files the compiler service can read.
func guestSafeDiagnostics(text string) string {
	keep := true
	var out []string
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(line, "In file included from") {
			continue
		}
		if m := compilerDiagnosticHeader.FindStringSubmatch(line); m != nil {
			keep = m[1] == "program_source"
		}
		if keep {
			out = append(out, line)
		}
	}
	return strings.Join(out, "\n")
}

// commandBufferHeader is the sequence number and status slot a command
// buffer's CB_BEGIN record names, or 0, 0 when it has none.
func commandBufferHeader(payload []byte) (seq, slot uint32) {
	if len(payload) < 16 {
		return 0, 0
	}
	r := guestReader{data: payload}
	op, _ := r.u32()
	if op != mtlvOpCommandBufferBegin {
		return 0, 0
	}
	_ = r.skip(4)
	seq, _ = r.u32()
	slot, _ = r.u32()
	return seq, slot
}

// gpuFamilyCandidates are the MTLGPUFamily raw values the caps probe: past
// the families this was written against, since llama.cpp tunes kernels per
// family and supportsFamily: answers false for values a device lacks.
func gpuFamilyCandidates() []int64 {
	var candidates []int64
	for v := int64(1001); v <= 1020; v++ {
		candidates = append(candidates, v)
	}
	candidates = append(candidates, 2001, 2002, 3001, 3002, 3003)
	for v := int64(5001); v <= 5010; v++ {
		candidates = append(candidates, v)
	}
	return candidates
}
