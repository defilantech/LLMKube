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
	"fmt"
	"sync"

	"github.com/defilantech/llmkube/pkg/metalnode"
)

// powerAssertion is a power assertion that keeps the host out of system sleep.
type powerAssertion interface {
	// Hold takes the assertion under name, or renames the held one.
	Hold(name string) error
	// Release drops the held assertion; with none held it does nothing.
	Release() error
}

// keepAwake is the state of --keep-awake. Its mutex is taken before
// MetalAgent.mu and never under it, so a call into powerd never blocks a
// holder of MetalAgent.mu.
type keepAwake struct {
	mu sync.Mutex
	// mode is a metalnode.KeepAwake* mode.
	mode string
	// assertion is nil on a host without power assertions.
	assertion powerAssertion
	// heldName is the held assertion's name; "" while none is held.
	heldName string
}

// keepAwakeEngines are the engines --keep-awake=serving keeps the host awake
// for.
type keepAwakeEngines struct {
	// running are the engines in MetalAgent.processes, spawned or adopted.
	running int
	// starting are the services with a start in flight or a health restart
	// owed, and no engine running.
	starting int
}

// keepAwakeEnginesLocked counts the engines --keep-awake=serving keeps the
// host awake for. Must be called with a.mu held.
func (a *MetalAgent) keepAwakeEnginesLocked() keepAwakeEngines {
	engines := keepAwakeEngines{running: len(a.processes)}
	starting := make(map[string]bool, len(a.starting)+len(a.restarts))
	for key := range a.starting {
		starting[key] = true
	}
	for key, st := range a.restarts {
		if st.pending || st.attempting {
			starting[key] = true
		}
	}
	for key := range starting {
		if a.processes[key] == nil {
			engines.starting++
		}
	}
	return engines
}

// powerAssertionName is the name the host's assertion list (pmset -g
// assertions) shows for the agent's assertion, or "" when mode holds none
// for engines.
func powerAssertionName(mode string, engines keepAwakeEngines) string {
	switch {
	case mode == metalnode.KeepAwakeAlways:
	case mode == metalnode.KeepAwakeServing && engines.running+engines.starting > 0:
	default:
		return ""
	}
	models := "models"
	if engines.running == 1 {
		models = "model"
	}
	name := fmt.Sprintf("llmkube-metal-agent: serving %d %s", engines.running, models)
	if engines.starting > 0 {
		name += fmt.Sprintf(", starting %d", engines.starting)
	}
	return name
}

// updateKeepAwake holds, renames or releases the power assertion to match
// --keep-awake and the engines now. Call it after a change to a.processes,
// a.starting or a.restarts, without a.mu held; the heartbeat loop also calls
// it, so a change no call follows is picked up within a heartbeat.
func (a *MetalAgent) updateKeepAwake() {
	k := &a.keepAwake
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.assertion == nil {
		return
	}
	a.mu.RLock()
	engines := a.keepAwakeEnginesLocked()
	a.mu.RUnlock()
	name := powerAssertionName(k.mode, engines)
	switch {
	case name == k.heldName:
		return
	case name == "":
		if err := k.assertion.Release(); err != nil {
			a.logger.Warnw("failed to release the power assertion", "error", err)
		}
		k.heldName = ""
		powerAssertionHeld.Set(0)
		a.logger.Infow("released the power assertion; the Mac may sleep", "keepAwake", k.mode)
	default:
		if err := k.assertion.Hold(name); err != nil {
			a.logger.Warnw("failed to hold the power assertion; the Mac may sleep",
				"keepAwake", k.mode, "name", name, "error", err)
			return
		}
		if k.heldName == "" {
			a.logger.Infow("holding a power assertion that keeps the Mac awake", "keepAwake", k.mode, "name", name)
		}
		k.heldName = name
		powerAssertionHeld.Set(1)
	}
}

// keepAwakeReport is the --keep-awake mode and whether the power assertion is
// held, for the MetalNode report; an empty mode on a host without power
// assertions.
func (a *MetalAgent) keepAwakeReport() (mode string, sleepPrevented bool) {
	k := &a.keepAwake
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.assertion == nil {
		return "", false
	}
	return k.mode, k.heldName != ""
}
