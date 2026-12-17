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

package cachekey

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"testing"
)

func TestParseList(t *testing.T) {
	a, b := Compute("a"), Compute("b")
	names, more, ok := ParseList(ListHeader + "\n" + a + "\n../etc\n" + b + "\n" + ListMore + "\n")
	if !ok || !more || !reflect.DeepEqual(names, []string{a, b}) {
		t.Errorf("ParseList = %v, %v, %v; want [%s %s], true, true", names, more, ok, a, b)
	}
	// An empty claim is a listing; a pod that reported nothing is not.
	if names, more, ok := ParseList(ListHeader + "\n"); !ok || more || len(names) != 0 {
		t.Errorf("empty listing = %v, %v, %v; want none, false, true", names, more, ok)
	}
	for _, msg := range []string{"", a, "left behind: /models/x"} {
		if _, _, ok := ParseList(msg); ok {
			t.Errorf("ParseList(%q) ok, want not a listing", msg)
		}
	}
}

func TestListScript(t *testing.T) {
	got := ListScript("/models", "")
	if strings.Contains(got, "awk -v") {
		t.Errorf("ListScript from the start filters:\n%s", got)
	}
	// From a key on, by string comparison; anything that is not a key is
	// never put into the script.
	from := ListScript("/models", "0123456789abcdef")
	if want := `| LC_ALL=C sort | awk -v a=0123456789abcdef '($0 "") > (a "")'`; !strings.Contains(from, want) {
		t.Errorf("ListScript from a key lacks %q:\n%s", want, from)
	}
	if junk := ListScript("/models", "x'; rm -rf /models; '"); junk != got {
		t.Errorf("ListScript took something that is not a key:\n%s", junk)
	}
	for _, want := range []string{
		"for t in ls grep sort awk head; do command -v $t >/dev/null || exit 1; done",
		"[ -d '/models' ] || exit 1",
		"grep -E '^[0-9a-f]{16}$'",
		"head -n 230",
		"echo '" + ListHeader + "'",
		"> /dev/termination-log",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("ListScript lacks %q:\n%s", want, got)
		}
	}
	// MaxListed keys, the header and the marker fit a termination message.
	if size := len(ListHeader) + 1 + MaxListed*17 + len(ListMore) + 1; size > 4096 {
		t.Errorf("a full listing is %d bytes, over the 4096 of a termination message", size)
	}
}

func TestSweepScriptAndParse(t *testing.T) {
	p1, p2, p3 := "/models/"+Compute("1"), "/models/"+Compute("2"), "/models/"+Compute("3")
	script := SweepScript([]string{p1, p2})
	for _, want := range []string{"'" + p1 + "' '" + p2 + "'", "du -sk", "rm -rf", "> /dev/termination-log"} {
		if !strings.Contains(script, want) {
			t.Errorf("SweepScript lacks %q:\n%s", want, script)
		}
	}

	msg := "removed " + p1 + " 2048\nleft " + p2 + "\nabsent " + p3 + "\nremoved /models/other 9\nremoved\n"
	res := ParseSweep(msg, []string{p1, p2, p3})
	if want := map[string]int64{p1: 2048 * 1024}; !reflect.DeepEqual(res.Removed, want) {
		t.Errorf("Removed = %v, want %v", res.Removed, want)
	}
	if !reflect.DeepEqual(res.Left, []string{p2}) || !reflect.DeepEqual(res.Absent, []string{p3}) {
		t.Errorf("Left = %v, Absent = %v; want [%s], [%s]", res.Left, res.Absent, p2, p3)
	}
	// A size the pod could not measure counts as zero, not as a failure.
	res = ParseSweep("removed "+p1+"\nremoved "+p2+" x\nremoved "+p3+" -4", []string{p1, p2, p3})
	if len(res.Removed) != 3 || res.Removed[p1] != 0 || res.Removed[p2] != 0 || res.Removed[p3] != 0 {
		t.Errorf("unmeasured sizes = %v, want three zeros", res.Removed)
	}
	// A full report of MaxSwept paths fits a termination message.
	if size := MaxSwept * len("removed "+p1+" 99999999999\n"); size > 4096 {
		t.Errorf("a full sweep report is %d bytes, over 4096", size)
	}
}

// runScript runs one of the scripts with sh, its report going to a file in
// place of the termination message, and returns the report and whether the
// script succeeded.
func runSweepScript(t *testing.T, script string) (report string, ok bool) {
	t.Helper()
	out := filepath.Join(t.TempDir(), "report")
	cmd := exec.Command("sh", "-c", strings.ReplaceAll(script, ReportPath, out))
	err := cmd.Run()
	data, _ := os.ReadFile(out)
	return string(data), err == nil
}

func needSh(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the scripts run in a Linux container")
	}
	for _, tool := range []string{"sh", "ls", "grep", "sort", "awk", "head", "du", "rm"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("no %s here", tool)
		}
	}
}

// The listing script, run: key-shaped names only, in byte order, MaxListed at
// a time with the marker, and from a key on by string comparison.
func TestListScriptRuns(t *testing.T) {
	needSh(t)
	mount := t.TempDir()
	want := []string{"0000000000000001", "0000000000000002", "1234567890123456", "1234567890123457",
		"1e10000000000000", "2e10000000000000", "9999999999999999"}
	for i := 0; len(want) < MaxListed+20; i++ {
		want = append(want, Compute(strings.Repeat("k", i+1)))
	}
	others := []string{"local-src", "_runtime-cache", "0123456789ABCDEF", "0123456789abcde", "0123456789abcdef0"}
	for _, name := range append(others, want...) {
		if err := os.Mkdir(filepath.Join(mount, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	sort.Strings(want)

	report, ok := runSweepScript(t, ListScript(mount, ""))
	names, more, parsed := ParseList(report)
	if !ok || !parsed || !more || !equalStrings(names, want[:MaxListed]) {
		t.Fatalf("the first listing: ok %v, parsed %v, more %v, %d names; want the first %d of %d and more",
			ok, parsed, more, len(names), MaxListed, len(want))
	}
	if len(report) > 4096 {
		t.Errorf("the report is %d bytes, over the 4096 of a termination message", len(report))
	}
	report, ok = runSweepScript(t, ListScript(mount, names[len(names)-1]))
	rest, more, parsed := ParseList(report)
	if !ok || !parsed || more || !equalStrings(rest, want[MaxListed:]) {
		t.Fatalf("the second listing: ok %v, parsed %v, more %v, names %v; want the last %d and no more",
			ok, parsed, more, rest, len(want)-MaxListed)
	}
	// Keys of digits alone are compared as strings, not as numbers.
	for after, next := range map[string]string{
		"0000000000000001": "0000000000000002",
		"1234567890123456": "1234567890123457",
		"1e10000000000000": "",
	} {
		report, _ = runSweepScript(t, ListScript(mount, after))
		got, _, _ := ParseList(report)
		if len(got) == 0 || got[0] == after || (next != "" && got[0] != next) {
			t.Errorf("the listing after %s starts with %v, want %q", after, got[:min(len(got), 1)], next)
		}
	}
}

// The listing script, run on what holds no entries: an empty directory is an
// empty listing, and a directory it cannot read is a failure, never an empty
// listing.
func TestListScriptRunsOnNothing(t *testing.T) {
	needSh(t)
	empty := t.TempDir()
	report, ok := runSweepScript(t, ListScript(empty, ""))
	if names, more, parsed := ParseList(report); !ok || !parsed || more || len(names) != 0 {
		t.Errorf("an empty directory: ok %v, report %q; want an empty listing", ok, report)
	}
	for name, dir := range map[string]string{
		"a missing directory": filepath.Join(empty, "nope"),
		"a file":              filepath.Join(empty, "plain"),
	} {
		if name == "a file" {
			if err := os.WriteFile(dir, nil, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if report, ok := runSweepScript(t, ListScript(dir, "")); ok || report != "" {
			t.Errorf("%s: ok %v, report %q; want a failure and no report", name, ok, report)
		}
	}
	if os.Getuid() != 0 {
		locked := filepath.Join(t.TempDir(), "locked")
		if err := os.Mkdir(locked, 0o000); err != nil {
			t.Fatal(err)
		}
		if report, ok := runSweepScript(t, ListScript(locked, "")); ok || report != "" {
			t.Errorf("a directory that cannot be read: ok %v, report %q; want a failure, not an empty listing", ok, report)
		}
	}
}

// The removal script, run: the size of what it removed, what was not there,
// a link that points nowhere, and what it could not remove.
func TestSweepScriptRuns(t *testing.T) {
	needSh(t)
	mount := t.TempDir()
	full, gone, link, stuck := filepath.Join(mount, Compute("full")), filepath.Join(mount, Compute("gone")),
		filepath.Join(mount, Compute("link")), filepath.Join(mount, Compute("stuck"))
	if err := os.MkdirAll(filepath.Join(full, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(full, "sub", "a.gguf"), make([]byte, 300*1024), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(mount, "nowhere"), link); err != nil {
		t.Fatal(err)
	}
	paths := []string{full, gone, link}
	if os.Getuid() != 0 {
		// A directory that cannot be written keeps what is in it.
		if err := os.MkdirAll(filepath.Join(stuck, "held"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(stuck, 0o555); err != nil { //nolint:gosec // G302: a test directory made read-only
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(stuck, 0o755) }) //nolint:gosec // G302: so the temp dir can be removed
		paths = append(paths, stuck)
	}
	report, ok := runSweepScript(t, SweepScript(paths))
	res := ParseSweep(report, paths)
	if !ok || len(res.Removed) != 2 || res.Removed[full] < 300*1024 || res.Removed[full] > 400*1024 {
		t.Fatalf("ok %v, removed %v from report %q; want the directory with about 300 KiB and the link",
			ok, res.Removed, report)
	}
	if _, there := res.Removed[link]; !there || !equalStrings(res.Absent, []string{gone}) {
		t.Errorf("removed %v, absent %v; want the link removed and %s absent", res.Removed, res.Absent, gone)
	}
	for _, p := range []string{full, link} {
		if _, err := os.Lstat(p); !os.IsNotExist(err) {
			t.Errorf("%s is still there (err %v)", p, err)
		}
	}
	if os.Getuid() != 0 {
		if !equalStrings(res.Left, []string{stuck}) {
			t.Errorf("left = %v, want %s", res.Left, stuck)
		}
		if _, err := os.Lstat(stuck); err != nil {
			t.Errorf("the directory that could not be removed is gone: %v", err)
		}
	}
}

func equalStrings(a, b []string) bool {
	return strings.Join(a, "\n") == strings.Join(b, "\n") && len(a) == len(b)
}

// A link that points nowhere and cannot be removed is reported as left, not
// as removed.
func TestSweepScriptLeavesALinkItCannotRemove(t *testing.T) {
	needSh(t)
	if os.Getuid() == 0 {
		t.Skip("root removes it")
	}
	mount := filepath.Join(t.TempDir(), "mount")
	if err := os.Mkdir(mount, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(mount, Compute("dangling"))
	if err := os.Symlink(filepath.Join(mount, "nowhere"), link); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(mount, 0o555); err != nil { //nolint:gosec // G302: a test directory made read-only
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(mount, 0o755) }) //nolint:gosec // G302: so the temp dir can be removed
	report, ok := runSweepScript(t, SweepScript([]string{link}))
	res := ParseSweep(report, []string{link})
	if !ok || len(res.Removed) != 0 || !equalStrings(res.Left, []string{link}) {
		t.Errorf("ok %v, report %q; want the link left", ok, report)
	}
}
