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

package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
)

// ProbeCommand is the agent subcommand that probes an engine, the only one a
// MetalRuntime may run through the agent's own binary; ProbeChatCommand is
// its completion probe.
const (
	ProbeCommand     = "probe"
	ProbeChatCommand = "chat"
)

// ProbeTimeoutEnvVar carries the time an exec probe or lifecycle handler has
// left, as a Go duration, to the command the agent runs for it, so
// llmkube-metal-agent probe chat stops within the probe's timeoutSeconds and
// no sooner.
const ProbeTimeoutEnvVar = "LLMKUBE_PROBE_TIMEOUT"

// maxProbeChatResponseBytes bounds how much of a completion the probe reads.
const maxProbeChatResponseBytes = 1 << 20

// probeChatRequest is a one-token chat completion.
type probeChatRequest struct {
	Model     string             `json:"model"`
	Messages  []probeChatMessage `json:"messages"`
	MaxTokens int                `json:"max_tokens"`
	Stream    bool               `json:"stream"`
}

type probeChatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// ProbeChatCompletion asks the engine on 127.0.0.1:port for a one-token chat
// completion from model, at <pathPrefix>/chat/completions, and returns nil
// when it answers 200 with a non-empty choices array. A health endpoint can
// report a model loaded while the engine fails its first request; this
// probe sends that request.
func ProbeChatCompletion(ctx context.Context, port int, pathPrefix, model string) error {
	body, err := json.Marshal(probeChatRequest{
		Model:     model,
		Messages:  []probeChatMessage{{Role: "user", Content: "ping"}},
		MaxTokens: 1,
	})
	if err != nil {
		return err
	}
	url := "http://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(port)) + pathPrefix + "/chat/completions"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("POST %s: %w", url, err)
	}
	defer drainAndClose(resp)
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxProbeChatResponseBytes))
	if err != nil {
		return fmt.Errorf("POST %s: read the response: %w", url, err)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("POST %s: status %d: %s", url, resp.StatusCode, lastLine(raw))
	}
	var completion struct {
		Choices []json.RawMessage `json:"choices"`
	}
	if err := json.Unmarshal(raw, &completion); err != nil {
		return fmt.Errorf("POST %s: the response is not a chat completion: %w", url, err)
	}
	if len(completion.Choices) == 0 {
		return fmt.Errorf("POST %s: the completion has no choices", url)
	}
	return nil
}
