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
	"regexp"
	"strings"
)

// segmentPattern bounds a key to one path segment that cannot be read as a
// flag.
const segmentPattern = `^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`

var segmentRe = regexp.MustCompile(segmentPattern)

// ValidateSegment rejects any key that is not a single path segment. The key
// is interpolated into a shell command that removes a directory under the
// cache mount, in the CLI's purge pod and in the controller's reclaim Job, so
// a key that could contain a separator or start with a dash is the one thing
// standing between "delete this entry" and "delete the volume".
func ValidateSegment(key string) error {
	if !segmentRe.MatchString(key) {
		return fmt.Errorf("invalid cache key %q: expected a single path segment", key)
	}
	return nil
}

// keyPattern is the form of every key the operator writes: Compute's 16 hex
// characters.
const keyPattern = `^[0-9a-f]{16}$`

var keyRe = regexp.MustCompile(keyPattern)

// IsKey reports whether key has the form of a cache key the operator writes.
// It is narrower than ValidateSegment, for a caller that removes a directory
// on the word of an object's status and not of a person at a command line.
func IsKey(key string) bool {
	return keyRe.MatchString(key)
}

// quotePaths single-quotes each path for a shell word list. Callers pass
// paths built from a mount path and a key ValidateSegment accepted, so no
// path carries a quote.
func quotePaths(paths []string) string {
	quoted := make([]string, len(paths))
	for i, p := range paths {
		quoted[i] = "'" + p + "'"
	}
	return strings.Join(quoted, " ")
}

// RemoveScript is the sh script that removes each of paths. It prints
// "removed <path>" for one it removed and "absent <path>" for one that was
// not there, and exits 1 at the first path rm could not remove.
func RemoveScript(paths []string) string {
	return `for p in ` + quotePaths(paths) + `; do ` +
		`if [ -e "$p" ]; then rm -rf "$p" && echo "removed $p" || exit 1; ` +
		`else echo "absent $p"; fi; done`
}

// StillPresentScript is the sh script that prints "still <path>" for each of
// paths that exists, and exits 0 either way: the caller reads the output.
func StillPresentScript(paths []string) string {
	return `for p in ` + quotePaths(paths) + `; do [ -e "$p" ] && echo "still $p"; done; exit 0`
}

// ReclaimScript is the sh script a reclaim Job runs: it removes each of
// paths, then fails when any of them is still there. Unlike RemoveScript it
// goes on after a path rm could not remove, so one unremovable directory does
// not keep the others, and it writes what was left to the container's
// termination message, where the controller reads it.
func ReclaimScript(paths []string) string {
	return `left=""; for p in ` + quotePaths(paths) + `; do ` +
		`if [ -e "$p" ]; then rm -rf "$p" 2>&1 | tail -n 3; fi; ` +
		`if [ -e "$p" ]; then echo "still $p"; left="$left $p"; else echo "gone $p"; fi; done; ` +
		`if [ -n "$left" ]; then printf 'left behind:%s' "$left" > /dev/termination-log; exit 1; fi`
}
