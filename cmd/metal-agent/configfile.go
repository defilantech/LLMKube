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
	"errors"
	"flag"
	"fmt"
	"os"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// configFileFlagsRefused are flags a config file may not set: the file cannot
// name another config file, and --version would make the agent exit.
var configFileFlagsRefused = []string{"config", "version"}

// applyConfigFile sets each flag in fs that the YAML file at path names and
// the command line did not set. The file maps flag names, without dashes, to
// single values; a flag on the command line wins over the file.
func applyConfigFile(fs *flag.FlagSet, path string) error {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%s does not exist; llmkube metal join --service brew writes it", path)
	}
	if err != nil {
		return err
	}
	var entries map[string]yaml.Node
	if err := yaml.Unmarshal(raw, &entries); err != nil {
		return fmt.Errorf("%s is not a YAML map of flag names to values: %w", path, err)
	}
	onCommandLine := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { onCommandLine[f.Name] = true })
	names := make([]string, 0, len(entries))
	for name := range entries {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		value := entries[name]
		switch {
		case slices.Contains(configFileFlagsRefused, name):
			return fmt.Errorf("%s: --%s cannot be set in a config file", path, name)
		case strings.HasPrefix(name, "-"):
			return fmt.Errorf("%s: %q: write flag names without dashes", path, name)
		case fs.Lookup(name) == nil:
			return fmt.Errorf("%s: llmkube-metal-agent has no --%s flag", path, name)
		case value.Kind != yaml.ScalarNode || value.Tag == "!!null":
			return fmt.Errorf("%s: %s needs a single value", path, name)
		case onCommandLine[name]:
			continue
		}
		if err := fs.Set(name, value.Value); err != nil {
			return fmt.Errorf("%s: %s: %w", path, name, err)
		}
	}
	return nil
}
