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

package cli

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"strings"
)

// spctlNotarizedSource is how spctl -vv names a notarized Developer ID binary.
const spctlNotarizedSource = "source=Notarized Developer ID"

// checkMetalAgentQuarantine handles com.apple.quarantine on the agent binary
// bin before launchd first starts it. Started with nobody at the screen, a
// quarantined program waits before main for a Gatekeeper prompt nobody can
// answer, and removing the flag after that does not release the file. When
// Gatekeeper accepts bin as notarized, join removes the flag and says so;
// otherwise it refuses, before the join string is used.
func checkMetalAgentQuarantine(ctx context.Context, host metalHost, bin string, log io.Writer) error {
	if host.goos != "darwin" {
		return nil
	}
	file := bin
	if resolved, err := filepath.EvalSymlinks(bin); err == nil {
		file = resolved
	}
	flag, err := host.quarantine(file)
	if err != nil {
		return fmt.Errorf("%w; the join string has not been used", err)
	}
	if flag == "" {
		return nil
	}
	assessment, assessErr := host.spctl(ctx, "--assess", "--type", "install", "-vv", file)
	source := spctlSource(assessment)
	if assessErr != nil || source != spctlNotarizedSource {
		verdict := strings.TrimSpace(assessment)
		if verdict == "" && assessErr != nil {
			verdict = assessErr.Error()
		}
		return fmt.Errorf("%s is quarantined (com.apple.quarantine), and Gatekeeper does not accept it as "+
			"notarized (spctl: %s). launchd would start it into a Gatekeeper prompt that nobody at a Mac without a "+
			"login can answer, and the agent would wait there before it runs; removing the flag after that first "+
			"launch does not release the file. Install the agent with %s, which Homebrew does not quarantine, or, "+
			"if you trust this binary, remove the flag before anything starts it: xattr -d com.apple.quarantine "+
			"%q. The join string has not been used", file, verdict, brewInstallFormula, file)
	}
	if err := host.removeQuarantine(file); err != nil {
		return fmt.Errorf("%w; the join string has not been used", err)
	}
	_, _ = fmt.Fprintf(log, "removed com.apple.quarantine from %s, which Gatekeeper accepts (%s): launchd would "+
		"otherwise start it into a Gatekeeper prompt, which nobody answers on a Mac without a login\n", file, source)
	return nil
}

// spctlSource is the source= line of spctl -vv output, or "".
func spctlSource(assessment string) string {
	for _, line := range strings.Split(assessment, "\n") {
		if line = strings.TrimSpace(line); strings.HasPrefix(line, "source=") {
			return line
		}
	}
	return ""
}
