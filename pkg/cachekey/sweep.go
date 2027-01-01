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
	"fmt"
	"strconv"
	"strings"
)

// ReportPath is where both scripts write their report: the termination
// message of the container, which the controller reads from the pod's status.
const ReportPath = "/dev/termination-log"

// ListHeader is the first line of what ListScript reports, so an empty claim
// reads differently from a pod that reported nothing.
const ListHeader = "llmkube-cache-list v1"

// ListMore is the last line ListScript reports when the claim holds more
// cache-key directories than it listed.
const ListMore = "more"

// MaxListed is how many cache-key directories ListScript reports. A pod's
// termination message holds 4096 bytes, and a key with its newline is 17.
const MaxListed = 230

// ListScript is the sh script the orphan sweep's listing Job runs: it writes
// ListHeader, then the names at the top of mount that have the form of a cache
// key, in byte order and at most MaxListed of them, then ListMore when there
// were more, to ReportPath. With a cache key as after it lists only the names
// that sort after it, so a claim with more entries than one listing holds is
// read in turns; anything else as after lists from the start.
//
// A claim that could not be read is never reported as an empty one: the
// script fails, and writes nothing, when mount is not a directory, when ls
// fails on it, or when the image lacks one of the tools the listing is made
// with.
func ListScript(mount, after string) string {
	filter := `grep -E '^[0-9a-f]{16}$' | LC_ALL=C sort`
	if IsKey(after) {
		// The concatenations make awk compare strings: a key of digits
		// alone would otherwise be compared as a number.
		filter += ` | awk -v a=` + after + ` '($0 "") > (a "")'`
	}
	limit := fmt.Sprint(MaxListed)
	return `for t in ls grep sort awk head; do command -v $t >/dev/null || exit 1; done; ` +
		`[ -d '` + mount + `' ] || exit 1; names=$(ls -1 '` + mount + `') || exit 1; ` +
		`keys=$(printf '%s\n' "$names" | ` + filter + `); n=$(printf '%s\n' "$keys" | grep -c .); ` +
		`{ echo '` + ListHeader + `'; printf '%s\n' "$keys" | grep . | head -n ` + limit + `; ` +
		`if [ "$n" -gt ` + limit + ` ]; then echo ` + ListMore + `; fi; } > ` + ReportPath
}

// ParseList reads what ListScript reported: the cache-key directory names,
// whether the claim holds more than were listed, and whether message is a
// listing at all. A name that is not a cache key is dropped: the message
// comes from a pod, and nothing in it is trusted to name a directory.
func ParseList(message string) (names []string, more, ok bool) {
	lines := strings.Split(strings.TrimSpace(message), "\n")
	if len(lines) == 0 || strings.TrimSpace(lines[0]) != ListHeader {
		return nil, false, false
	}
	for _, line := range lines[1:] {
		line = strings.TrimSpace(line)
		switch {
		case line == ListMore:
			more = true
		case IsKey(line):
			names = append(names, line)
		}
	}
	return names, more, true
}

// MaxSwept is how many directories one SweepScript run removes, so its report
// fits a termination message.
const MaxSwept = 40

// SweepScript is the sh script the orphan sweep's removal Job runs. For each
// of paths it measures the entry, removes it, and adds one line to
// ReportPath: "removed <path> <KiB>", "left <path>" for one that is still
// there after the rm, or "absent <path>". It reports path by path, so a pod
// that is stopped half way has said what it removed until then. It goes on
// after a path rm could not remove and exits 0 either way: the controller
// reads the report.
func SweepScript(paths []string) string {
	return `: > ` + ReportPath + ` || exit 1; for p in ` + quotePaths(paths) + `; do ` +
		`if [ -e "$p" ] || [ -L "$p" ]; then kb=$(du -sk "$p" 2>/dev/null | cut -f1); rm -rf "$p" 2>/dev/null; ` +
		`if [ -e "$p" ] || [ -L "$p" ]; then echo "left $p"; else echo "removed $p ${kb:-0}"; fi; ` +
		`else echo "absent $p"; fi >> ` + ReportPath + `; done`
}

// SweepResult is what SweepScript reported, by path.
type SweepResult struct {
	// Removed maps a removed path to the bytes it held.
	Removed map[string]int64
	// Left are the paths still there after the rm.
	Left []string
	// Absent are the paths that were not there.
	Absent []string
}

// ParseSweep reads what SweepScript reported. Only a path in asked is taken:
// the message comes from a pod.
func ParseSweep(message string, asked []string) SweepResult {
	known := make(map[string]bool, len(asked))
	for _, p := range asked {
		known[p] = true
	}
	res := SweepResult{Removed: map[string]int64{}}
	for _, line := range strings.Split(message, "\n") {
		f := strings.Fields(line)
		if len(f) < 2 || !known[f[1]] {
			continue
		}
		switch f[0] {
		case "removed":
			var kb int64
			if len(f) > 2 {
				kb, _ = strconv.ParseInt(f[2], 10, 64)
			}
			if kb < 0 {
				kb = 0
			}
			res.Removed[f[1]] = kb * 1024
		case "left":
			res.Left = append(res.Left, f[1])
		case "absent":
			res.Absent = append(res.Absent, f[1])
		}
	}
	return res
}
