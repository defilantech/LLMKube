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
	"io"
	"math"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestControlHeaderRoundTrip(t *testing.T) {
	var w guestWriter
	w.u32(virtioGPUCmdSubmit3D)
	w.u32(virtioGPUFlagFence | virtioGPUFlagInfoRingIdx | 1<<7)
	w.u64(42)
	w.u32(7)
	w.u8(1)
	w.zeros(3)
	header, err := readControlHeader(&guestReader{data: w.data})
	if err != nil {
		t.Fatal(err)
	}
	if header.commandType != virtioGPUCmdSubmit3D || header.fenceID != 42 ||
		header.contextID != 7 || header.ringIndex != 1 {
		t.Fatalf("header = %+v", header)
	}
	response := header.responseBytes(virtioGPURespOkNodata, []byte{9})
	back, err := readControlHeader(&guestReader{data: response})
	if err != nil {
		t.Fatal(err)
	}
	if back.commandType != virtioGPURespOkNodata || back.flags != virtioGPUFlagFence|virtioGPUFlagInfoRingIdx ||
		back.fenceID != 42 || back.contextID != 7 || back.ringIndex != 1 ||
		len(response) != virtioGPUControlHeaderSize+1 {
		t.Errorf("response header = %+v (%d bytes); want the request's fence and ring, unknown flags dropped",
			back, len(response))
	}
	if header.fenceRingKey() != 7<<8|1 {
		t.Errorf("fence ring key = %#x", header.fenceRingKey())
	}
	header.flags &^= virtioGPUFlagInfoRingIdx
	if header.fenceRingKey() != 7<<8 {
		t.Errorf("fence ring key without RING_IDX = %#x, want ring 0", header.fenceRingKey())
	}
}

func TestGuestReaderRefusesShortReads(t *testing.T) {
	r := &guestReader{data: []byte{1, 2, 3}}
	if _, err := r.u32(); err == nil {
		t.Error("u32 over 3 bytes succeeded")
	}
	r = &guestReader{data: []byte{5, 0, 0, 0, 'a', 'b'}}
	if _, err := r.str(); err == nil {
		t.Error("str with a length past the end succeeded")
	}
	r = &guestReader{data: []byte{3, 0, 0, 0, 'a', 'b', 'c', 0}}
	if s, err := r.str(); err != nil || s != "abc" || r.remaining() != 0 {
		t.Errorf("str = %q, %v, %d left; want abc with its padding consumed", s, err, r.remaining())
	}
}

func TestRangeFitsDoesNotOverflow(t *testing.T) {
	if rangeFits(1, math.MaxUint64, 4096) || rangeFits(4097, 0, 4096) {
		t.Error("an out-of-range span fits")
	}
	if !rangeFits(4096, 0, 4096) || !rangeFits(0, 4096, 4096) {
		t.Error("a span at the buffer's end does not fit")
	}
}

func TestGuestLogTextEscapesAndCuts(t *testing.T) {
	if got := guestLogText("a\nb\x1b[31m"); got != `a\nb\u{1b}[31m` {
		t.Errorf("guestLogText = %q", got)
	}
	if got := guestLogText(strings.Repeat("x", 1005)); !strings.HasSuffix(got, "... (5 more)") {
		t.Errorf("long text not cut: %q", got[len(got)-20:])
	}
}

func TestDeviceLogLimiter(t *testing.T) {
	l := &deviceLogLimiter{perSecond: 2}
	now := time.Unix(100, 0)
	for i, want := range []bool{true, true, false, false} {
		if got := l.deviceLogLine(now, "line") != ""; got != want {
			t.Errorf("line %d admitted = %t, want %t", i, got, want)
		}
	}
	if got := l.deviceLogLine(now.Add(time.Second), "next"); !strings.Contains(got, "[2 earlier lines dropped") {
		t.Errorf("first line of the next second = %q, want the dropped count", got)
	}
}

func TestPreprocessorMacroIsSafe(t *testing.T) {
	for _, tc := range []struct {
		name, value string
		want        bool
	}{
		{"N_SIMDWIDTH", "32", true},
		{"_x1", "", true},
		{"1x", "1", false},
		{"A-B", "1", false},
		{"A", "1 -include /etc/passwd", false},
		{"A", `"q"`, false},
		{"A", `a\b`, false},
		{"", "1", false},
		{strings.Repeat("A", 257), "1", false},
	} {
		if got := preprocessorMacroIsSafe(tc.name, tc.value); got != tc.want {
			t.Errorf("preprocessorMacroIsSafe(%q, %q) = %t, want %t", tc.name, tc.value, got, tc.want)
		}
	}
}

func TestGuestSafeDiagnosticsKeepsOnlyProgramSource(t *testing.T) {
	text := strings.Join([]string{
		"program_source:3:1: error: unknown type name 'flot'",
		"flot x;",
		"In file included from program_source:1:",
		"/System/Library/Frameworks/Metal.framework/secret.h:9:2: note: declared here",
		"secret contents",
		"program_source:4:2: warning: unused",
	}, "\n")
	got := guestSafeDiagnostics(text)
	if strings.Contains(got, "secret") || strings.Contains(got, "In file included") {
		t.Errorf("host file diagnostics leaked: %q", got)
	}
	if !strings.Contains(got, "flot x;") || !strings.Contains(got, "warning: unused") {
		t.Errorf("program_source diagnostics dropped: %q", got)
	}
}

func TestCommandBufferHeader(t *testing.T) {
	var w guestWriter
	w.u32(mtlvOpCommandBufferBegin)
	w.u32(16)
	w.u32(11)
	w.u32(22)
	if seq, slot := commandBufferHeader(w.data); seq != 11 || slot != 22 {
		t.Errorf("header = %d, %d; want 11, 22", seq, slot)
	}
	if seq, slot := commandBufferHeader(w.data[:12]); seq != 0 || slot != 0 {
		t.Errorf("short payload header = %d, %d; want 0, 0", seq, slot)
	}
}

func TestParseOptions(t *testing.T) {
	opts, err := ParseOptions([]string{
		"--image-store", "/s/images", "--state", "/s/svc", "--kernel", "/s/k", "--image", "r/i:1",
		"--listen", "127.0.0.1:9", "--guest-socket", "/run/e.sock", "--read-only-share", "/h/m:/models",
		"--env", "A=1", "--env", "B=2", "--command", "/bin/sh", "--metal-gpu", "--", "--model", "/models/x",
	}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if !opts.MetalGPU || opts.CPUs != 4 || opts.MemoryMiB != 4096 || len(opts.Shares) != 1 ||
		opts.Shares[0] != (ReadOnlyShare{HostPath: "/h/m", GuestPath: "/models"}) ||
		!slices.Equal(opts.Env, []string{"A=1", "B=2"}) || !slices.Equal(opts.EngineCommand, []string{"/bin/sh"}) ||
		!slices.Equal(opts.EngineArgs, []string{"--model", "/models/x"}) {
		t.Errorf("options = %+v", opts)
	}
	required := []string{"--image-store", "/s", "--state", "/s", "--kernel", "/k", "--image", "i"}
	for _, args := range [][]string{
		{"--image", "r/i:1"},
		append(append([]string{}, required...), "--listen", "nope", "--guest-socket", "/g"),
		append(append([]string{}, required...), "--listen", "a:1", "--guest-socket", "rel"),
		append(append([]string{}, required...), "--listen", "a:1", "--guest-socket", "/g", "--read-only-share", "/h:models"),
	} {
		if _, err := ParseOptions(args, io.Discard); err == nil {
			t.Errorf("ParseOptions(%q) succeeded", args)
		}
	}
}
