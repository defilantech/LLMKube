//go:build !darwin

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
	"errors"
	"io"
)

var errMacOnly = errors.New("only on macOS")

// readQuarantineAttribute reports no com.apple.quarantine: it is a macOS
// attribute.
func readQuarantineAttribute(string) (string, error) { return "", nil }

func removeQuarantineAttribute(string) error { return errMacOnly }

func fileOwner(string) (int, int, error) { return 0, 0, errMacOnly }

func runAgentAsAccount(context.Context, string, []string, macServiceAccount, io.Writer, io.Writer) error {
	return errMacOnly
}
