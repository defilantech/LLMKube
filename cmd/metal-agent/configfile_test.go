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

package main

import (
	"flag"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// configTestFlags is a flag set with one flag of each kind the agent has.
type configTestFlags struct {
	fs             *flag.FlagSet
	namespace      string
	port           int
	memoryFraction float64
	renew          bool
	interval       time.Duration
}

func newConfigTestFlags() *configTestFlags {
	f := &configTestFlags{fs: flag.NewFlagSet("agent", flag.ContinueOnError)}
	f.fs.SetOutput(io.Discard)
	f.fs.StringVar(&f.namespace, "namespace", "default", "")
	f.fs.IntVar(&f.port, "port", 9090, "")
	f.fs.Float64Var(&f.memoryFraction, "memory-fraction", 0, "")
	f.fs.BoolVar(&f.renew, "renew-service-account-token", false, "")
	f.fs.DurationVar(&f.interval, "memory-watchdog-interval", 10*time.Second, "")
	f.fs.String("config", "", "")
	f.fs.Bool("version", false, "")
	return f
}

func writeConfigFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "metal-agent.yaml")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestApplyConfigFileSetsFlagsTheCommandLineDidNot(t *testing.T) {
	f := newConfigTestFlags()
	if err := f.fs.Parse([]string{"--port=9191"}); err != nil {
		t.Fatal(err)
	}
	path := writeConfigFile(t, `# comment
namespace: "metal"
port: 9091
memory-fraction: 0.80
renew-service-account-token: true
memory-watchdog-interval: 30s
`)
	if err := applyConfigFile(f.fs, path); err != nil {
		t.Fatal(err)
	}
	if f.namespace != "metal" || f.memoryFraction != 0.8 || !f.renew || f.interval != 30*time.Second {
		t.Errorf("flags after the config file: %+v", f)
	}
	if f.port != 9191 {
		t.Errorf("--port %d, want the command line's 9191 over the file's 9091", f.port)
	}
}

func TestApplyConfigFileLeavesDefaultsForFlagsItDoesNotName(t *testing.T) {
	f := newConfigTestFlags()
	if err := f.fs.Parse(nil); err != nil {
		t.Fatal(err)
	}
	if err := applyConfigFile(f.fs, writeConfigFile(t, "")); err != nil {
		t.Fatalf("an empty file: %v", err)
	}
	if f.namespace != "default" || f.port != 9090 {
		t.Errorf("defaults changed by an empty file: %+v", f)
	}
}

func TestApplyConfigFileRefuses(t *testing.T) {
	for name, tc := range map[string]struct{ content, want string }{
		"unknown flag":    {"no-such-flag: 1\n", "has no --no-such-flag flag"},
		"dashes":          {"--namespace: metal\n", "without dashes"},
		"nested config":   {"config: /etc/other.yaml\n", "--config cannot be set"},
		"version":         {"version: true\n", "--version cannot be set"},
		"list value":      {"namespace: [a, b]\n", "needs a single value"},
		"no value":        {"namespace:\n", "needs a single value"},
		"unparsable":      {"port: ninety\n", "port:"},
		"not a map":       {"- namespace\n", "not a YAML map"},
		"bad bool":        {"renew-service-account-token: maybe\n", "renew-service-account-token:"},
		"bad duration":    {"memory-watchdog-interval: 10\n", "memory-watchdog-interval:"},
		"missing nothing": {"", ""},
	} {
		t.Run(name, func(t *testing.T) {
			f := newConfigTestFlags()
			if err := f.fs.Parse(nil); err != nil {
				t.Fatal(err)
			}
			err := applyConfigFile(f.fs, writeConfigFile(t, tc.content))
			if tc.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %v, want it to contain %q", err, tc.want)
			}
		})
	}
}

func TestApplyConfigFileNamesJoinWhenTheFileIsMissing(t *testing.T) {
	f := newConfigTestFlags()
	err := applyConfigFile(f.fs, filepath.Join(t.TempDir(), "metal-agent.yaml"))
	if err == nil || !strings.Contains(err.Error(), "llmkube metal join --service brew") {
		t.Errorf("error %v, want it to say what writes the file", err)
	}
}
