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

// The default configuration: a Model that sets no spec.hardware at all. The
// spawn path must serve it without dereferencing the nil hardware (#2597).

import (
	"context"
	"testing"
)

// hardwarelessExecutor stands in for a runtime: StartProcess returns a
// stored-shaped process without spawning anything.
type hardwarelessExecutor struct{}

func (hardwarelessExecutor) StartProcess(_ context.Context, cfg ExecutorConfig) (*ManagedProcess, error) {
	return &ManagedProcess{
		Name:      cfg.Name,
		Namespace: cfg.Namespace,
		PID:       4242,
		Port:      18080,
		Runtime:   runtimeLlamaServer,
		ModelPath: "/models/" + cfg.Name + ".gguf",
		Healthy:   true,
	}, nil
}

func (hardwarelessExecutor) StopProcess(_ int) error { return nil }

// TestEnsureProcess_ModelWithoutHardwareSpawns pins the default configuration:
// a Model whose spec.hardware is unset spawns through the full reconcile path,
// is stored with its admitted charge, and leaves no scheduling status. Before
// the nil-hardware guard the spawn panicked on model.Spec.Hardware.GPU.
func TestEnsureProcess_ModelWithoutHardwareSpawns(t *testing.T) {
	isvc := cumulativeISVC("phi")
	a, rec := newCumulativeAgent(t, MetalAgentConfig{StateDir: t.TempDir()}, isvc)
	model := sizedModel("8.0 GiB") // no Spec.Hardware
	if err := a.config.K8sClient.Create(context.Background(), model); err != nil {
		t.Fatalf("create Model: %v", err)
	}
	a.executors[runtimeLlamaServer] = hardwarelessExecutor{}
	a.registry = NewServiceRegistry(a.config.K8sClient, "", newNopLogger(), "")

	if err := a.ensureProcess(context.Background(), isvc); err != nil {
		t.Fatalf("ensureProcess on a hardware-less Model: %v", err)
	}
	p := a.processes["default/phi"]
	if p == nil || p.PID != 4242 || !p.Healthy {
		t.Fatalf("process = %+v, want the spawned engine stored", p)
	}
	if got := formatMemory(p.AdmittedBytes); got != "10.1 GB" {
		t.Errorf("AdmittedBytes = %s, want the admitted estimate 10.1 GB", got)
	}
	if status, msg := schedulingStatus(t, a, "phi"); status != "" || msg != "" {
		t.Errorf("a fitting start left SchedulingStatus = %q / %q, want both clear", status, msg)
	}
	if events := drainEvents(rec); len(events) != 0 {
		t.Errorf("events = %q, want none for a fitting start", events)
	}
}
