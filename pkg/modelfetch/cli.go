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

package modelfetch

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
)

// runOptions is the process surface a run can substitute, so a test can present
// a FUSE cache and capture the two output streams.
type runOptions struct {
	fs         CacheFS
	stdout     io.Writer
	stderr     io.Writer
	getenv     func(string) string
	onMultiRun func(*multiRun)
}

// Option adjusts one run.
type Option func(*runOptions)

// WithCacheFS runs the plan against fs instead of the host filesystem.
func WithCacheFS(fs CacheFS) Option {
	return func(o *runOptions) { o.fs = fs }
}

// WithWriters sends the run's output to stdout and stderr instead of the
// process's own streams.
func WithWriters(stdout, stderr io.Writer) Option {
	return func(o *runOptions) {
		o.stdout = stdout
		o.stderr = stderr
	}
}

// Run is the /manager fetch subcommand. A failure it prints goes to stderr and
// is returned for the caller's exit status, so the line is not repeated; the one
// exception is the uncached-local refusal, which the generated shell writes to
// stdout and which returns errReported instead.
func Run(ctx context.Context, args []string, opts ...Option) error {
	o := runOptions{fs: OSCacheFS{}, stdout: os.Stdout, stderr: os.Stderr, getenv: os.Getenv}
	for _, opt := range opts {
		opt(&o)
	}
	plan, err := parsePlan(args)
	if err == nil {
		err = plan.validate()
	}
	if err != nil {
		_, _ = fmt.Fprintf(o.stderr, "ERROR: %v\n", err)
		return err
	}
	f := &fetcher{
		plan:       plan,
		fs:         o.fs,
		stdout:     &lineWriter{w: o.stdout},
		stderr:     &lineWriter{w: o.stderr},
		getenv:     o.getenv,
		progress:   progressInterval(o.getenv),
		onMultiRun: o.onMultiRun,
	}
	err = f.run(ctx)
	if err != nil && !errors.Is(err, errReported) {
		f.stderr.line("ERROR: %v", err)
	}
	return err
}

// run dispatches one validated plan on its mode. Only staging builds an HTTP
// client, and only staging touches the cache: a verify plan reads a mount the
// operator already produced, and the helper modes do one thing and exit.
func (f *fetcher) run(ctx context.Context) error {
	switch f.plan.Mode {
	case ModeVerifyPVC:
		return f.verifyPVC()
	case ModeVerifyPrefetch:
		return f.verifyPrefetch()
	case ModeCachePrep:
		return f.cachePrep()
	case ModeDone:
		return f.done()
	case ModeFail:
		return f.fail()
	}
	if len(f.plan.Files) > 0 {
		return f.stageMultiFile(ctx)
	}
	if err := f.buildClient(); err != nil {
		return err
	}
	return f.stage(ctx)
}

// parsePlan reads the plan from --plan's inline JSON or from --plan-file.
func parsePlan(args []string) (*Plan, error) {
	flags := flag.NewFlagSet("fetch", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	inline := flags.String("plan", "", "the plan as inline JSON")
	file := flags.String("plan-file", "", "a file holding the plan's JSON")
	if err := flags.Parse(args); err != nil {
		return nil, err
	}
	var data []byte
	switch {
	case *inline != "" && *file != "":
		return nil, errors.New("--plan and --plan-file are mutually exclusive")
	case *inline != "":
		data = []byte(*inline)
	case *file != "":
		read, err := os.ReadFile(*file)
		if err != nil {
			return nil, fmt.Errorf("could not read the plan: %w", err)
		}
		data = read
	default:
		return nil, errors.New("no plan: pass --plan <json> or --plan-file <path>")
	}
	plan := &Plan{}
	if err := json.Unmarshal(data, plan); err != nil {
		return nil, fmt.Errorf("could not decode the plan: %w", err)
	}
	return plan, nil
}
