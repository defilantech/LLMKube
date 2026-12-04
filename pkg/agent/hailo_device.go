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
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
)

// checkHailoSource refuses a hailo:// Model on a runtime other than ollama
// (RuntimeCannotServeSource) and one whose host Hailo device another service
// owns (DeviceInUse). For a hailo:// Model it admits, key owns the
// device (claimHailoDevice); reconcileProcess gives it up when the start
// leaves no process. A service whose Model is no longer hailo:// gives up a
// device it owned.
func (a *MetalAgent) checkHailoSource(
	ctx context.Context, isvc *inferencev1alpha1.InferenceService, key string,
	model *inferencev1alpha1.Model, runtime string,
) error {
	if err := inferencev1alpha1.HailoSourceRuntimeError(model, runtime); err != nil {
		return a.refuseStart(ctx, isvc, EventReasonRuntimeCannotServeSource, err.Error())
	}
	if !inferencev1alpha1.IsHailoSource(model.Spec.Source) {
		a.releaseHailoDevice(key)
		return nil
	}
	if owner := a.claimHailoDevice(key); owner != "" {
		return a.refuseStart(ctx, isvc, EventReasonDeviceInUse, hailoDeviceInUseMessage(owner))
	}
	return nil
}

// claimHailoDevice makes key the owner of the host's Hailo device and returns
// "", or returns the key of the service that already owns it and claims
// nothing. hailo-ollama serves one model on the device at a time, so one
// service owns it from its claim until releaseHailoDevice: through its
// engine's health restarts and the agent's own restarts (adoption restores
// the owner from the engine record).
func (a *MetalAgent) claimHailoDevice(key string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.hailoOwner != "" && a.hailoOwner != key {
		return a.hailoOwner
	}
	a.hailoOwner = key
	return ""
}

// releaseHailoDevice gives up the device if key owns it. It is called where
// a service stops being served for good: deleteProcess, a scale to zero, a
// dropped restart, and a start that ended without storing its process.
// deleteProcess releases even when its teardown failed with errStopFailed and
// the engine may still hold the device: keeping the claim would lock the
// device to a deleted service until the agent restarts, which is worse than
// the next hailo:// service possibly loading next to it.
func (a *MetalAgent) releaseHailoDevice(key string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.hailoOwner == key {
		a.hailoOwner = ""
	}
}

// releaseUnstoredHailoStart gives up the device after key's start unless the
// start stored its process.
func (a *MetalAgent) releaseUnstoredHailoStart(key string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if _, stored := a.processes[key]; !stored && a.hailoOwner == key {
		a.hailoOwner = ""
	}
}

// hailoDeviceInUseMessage is the DeviceInUse refusal message for the Hailo
// device.
func hailoDeviceInUseMessage(owner string) string {
	return fmt.Sprintf("the host's Hailo device already serves InferenceService %s; the agent serves one "+
		"hailo:// InferenceService per host: delete or scale that one to zero, or place this one on another host",
		owner)
}

// hailoDaemonTimeout bounds every GET one adoption pass sends to tell
// hailo-ollama from stock Ollama, together.
var hailoDaemonTimeout = 5 * time.Second

// hailoDaemonProbes asks each port's daemon once per adoption pass whether it
// is hailo-ollama, every ask under one deadline, so daemons that accept but do
// not answer delay agent startup by hailoDaemonTimeout at most.
type hailoDaemonProbes struct {
	parent  context.Context
	probe   func(ctx context.Context, port int) bool
	ctx     context.Context
	cancel  context.CancelFunc
	answers map[int]bool
}

func newHailoDaemonProbes(ctx context.Context, probe func(context.Context, int) bool) *hailoDaemonProbes {
	return &hailoDaemonProbes{parent: ctx, probe: probe, answers: map[int]bool{}}
}

// isHailo reports whether the daemon on port is hailo-ollama, asking it on
// the first call for that port and starting the pass's deadline on the first
// call of all.
func (p *hailoDaemonProbes) isHailo(port int) bool {
	if p.probe == nil {
		return false
	}
	if answer, ok := p.answers[port]; ok {
		return answer
	}
	if p.ctx == nil {
		p.ctx, p.cancel = context.WithTimeout(p.parent, hailoDaemonTimeout)
	}
	answer := p.probe(p.ctx, port)
	p.answers[port] = answer
	return answer
}

// close ends the pass's deadline.
func (p *hailoDaemonProbes) close() {
	if p.cancel != nil {
		p.cancel()
	}
}

// probeHailoDaemon reports whether the Ollama-compatible daemon on port is
// hailo-ollama: it answers GET /hailo/v1/list with a model list. Every model
// hailo-ollama serves is a HEF on the host's Hailo device.
func probeHailoDaemon(ctx context.Context, port int) bool {
	ctx, cancel := context.WithTimeout(ctx, hailoDaemonTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		fmt.Sprintf("http://127.0.0.1:%d/hailo/v1/list", port), nil)
	if err != nil {
		return false
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false
	}
	defer drainAndClose(resp)
	var list hailoListResponse
	return resp.StatusCode == http.StatusOK && json.NewDecoder(resp.Body).Decode(&list) == nil
}
