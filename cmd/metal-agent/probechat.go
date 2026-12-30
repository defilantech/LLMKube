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
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/defilantech/llmkube/pkg/agent"
)

// probeChatOptions are the flags of the probe chat subcommand.
type probeChatOptions struct {
	Port       int
	Model      string
	PathPrefix string
	Timeout    time.Duration
}

// probeChatUsage is the subcommand's usage.
const probeChatUsage = "llmkube-metal-agent probe chat --port N --model NAME [--path-prefix /v1] [--timeout D]: " +
	"exit 0 when the engine on 127.0.0.1:N answers a one-token chat completion from NAME\n"

// probeChatTimeoutWithoutAgent is --timeout's default outside a probe the
// agent runs.
const probeChatTimeoutWithoutAgent = 30 * time.Second

// probeChatReplyMargin is taken off the time the agent gives the probe, so it
// reports its own reason before the agent's deadline kills it.
const probeChatReplyMargin = 500 * time.Millisecond

// defaultProbeChatTimeout is the time the agent's probe has left
// (agent.ProbeTimeoutEnvVar) less probeChatReplyMargin, or
// probeChatTimeoutWithoutAgent outside a probe.
func defaultProbeChatTimeout(lookupEnv func(string) (string, bool)) time.Duration {
	value, ok := lookupEnv(agent.ProbeTimeoutEnvVar)
	if !ok {
		return probeChatTimeoutWithoutAgent
	}
	left, err := time.ParseDuration(value)
	if err != nil || left <= 0 {
		return probeChatTimeoutWithoutAgent
	}
	if left > 2*probeChatReplyMargin {
		return left - probeChatReplyMargin
	}
	return left
}

// parseProbeChatArgs parses the flags after "probe chat"; defaultTimeout is
// --timeout's default.
func parseProbeChatArgs(args []string, defaultTimeout time.Duration, stderr io.Writer) (probeChatOptions, error) {
	var opts probeChatOptions
	fs := flag.NewFlagSet(agent.ProbeCommand+" "+agent.ProbeChatCommand, flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		_, _ = fmt.Fprint(stderr, probeChatUsage)
		fs.PrintDefaults()
	}
	fs.IntVar(&opts.Port, "port", 0, "The engine's port on 127.0.0.1")
	fs.StringVar(&opts.Model, "model", "", "The model the completion asks for")
	fs.StringVar(&opts.PathPrefix, "path-prefix", "/v1", "The path the engine serves its OpenAI-compatible routes under")
	fs.DurationVar(&opts.Timeout, "timeout", defaultTimeout,
		"How long the completion may take. Default: what the agent's probe has left of its timeoutSeconds, "+
			"or 30s outside a probe")
	if err := fs.Parse(args); err != nil {
		return probeChatOptions{}, err
	}
	switch {
	case fs.NArg() > 0:
		return probeChatOptions{}, fmt.Errorf("unexpected argument %q", fs.Arg(0))
	case opts.Port < 1 || opts.Port > 65535:
		return probeChatOptions{}, fmt.Errorf("--port %d must be 1-65535", opts.Port)
	case opts.Model == "":
		return probeChatOptions{}, errors.New("--model is required")
	case !strings.HasPrefix(opts.PathPrefix, "/") || strings.HasSuffix(opts.PathPrefix, "/"):
		return probeChatOptions{}, fmt.Errorf("--path-prefix %q must start with / and not end with /", opts.PathPrefix)
	case opts.Timeout <= 0:
		return probeChatOptions{}, fmt.Errorf("--timeout %s must be positive", opts.Timeout)
	}
	return opts, nil
}

// runProbeCommand runs "probe <kind>" and returns the process exit code: 0
// when the probe passes, 1 when it fails, with its reason on one stderr line,
// and 2 for bad arguments.
func runProbeCommand(args []string, stderr io.Writer) int {
	if len(args) == 0 || args[0] != agent.ProbeChatCommand {
		_, _ = fmt.Fprint(stderr, probeChatUsage)
		return 2
	}
	opts, err := parseProbeChatArgs(args[1:], defaultProbeChatTimeout(os.LookupEnv), stderr)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		_, _ = fmt.Fprintln(stderr, err)
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), opts.Timeout)
	defer cancel()
	if err := agent.ProbeChatCompletion(ctx, opts.Port, opts.PathPrefix, opts.Model); err != nil {
		_, _ = fmt.Fprintln(stderr, strings.ReplaceAll(err.Error(), "\n", " "))
		return 1
	}
	return 0
}
