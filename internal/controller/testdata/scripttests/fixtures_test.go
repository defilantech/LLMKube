// Fixtures for TestScriptTestRuleBites. testdata is not compiled; the rule
// only parses these files.

package controller

import (
	"os/exec"
	"testing"
)

func runScript(script string) error { return exec.Command("sh", "-c", script).Run() }

type variant struct{ run func() error }

var variants = []variant{{run: func() error { return exec.Command("/bin/sh", "-c", "true").Run() }}}

func sharedTestEnv(t *testing.T) {}

func TestDirectSerial(t *testing.T) { _ = exec.Command("sh", "-c", "true").Run() }

func TestHelperSerial(t *testing.T) { _ = runScript("true") }

func TestVariantSerial(t *testing.T) {
	for _, v := range variants {
		_ = v.run()
	}
}

func TestDirectParallel(t *testing.T) {
	t.Parallel()
	_ = exec.Command("bash", "-c", "true").Run()
}

// serial: asserts a wall-clock bound that load would stretch.
func TestSerialWithReason(t *testing.T) { _ = runScript("sleep 1") }

func TestEnvtestSerial(t *testing.T) {
	sharedTestEnv(t)
	_ = runScript("true")
}

func TestNoShell(t *testing.T) { _ = exec.Command("true").Run() }

func runVariableShell() error {
	shell := []string{"sh"}
	bin, err := exec.LookPath(shell[0])
	if err != nil {
		return err
	}
	return exec.Command(bin, "-c", "true").Run()
}

func TestVariableShellSerial(t *testing.T) { _ = runVariableShell() }

func TestEnvtestParallel(t *testing.T) {
	t.Parallel()
	sharedTestEnv(t)
	_ = runScript("true")
}
