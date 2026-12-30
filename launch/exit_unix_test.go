//go:build darwin || linux

package launch

import (
	"os"
	"os/exec"
	"syscall"
	"testing"
)

type unknownSignal struct{}

func (unknownSignal) String() string { return "unknown" }
func (unknownSignal) Signal()        {}

func TestProcessSignalExitCodeFollowsShellConvention(t *testing.T) {
	for signal, want := range map[os.Signal]int{
		syscall.SIGINT: 130, syscall.SIGTERM: 143, syscall.SIGHUP: 129, os.Interrupt: 130, unknownSignal{}: 1,
	} {
		if got := processSignalExitCode(signal); got != want {
			t.Errorf("processSignalExitCode(%v) = %d, want %d", signal, got, want)
		}
	}
}

func TestProcessStateExitCode(t *testing.T) {
	if got := processStateExitCode(nil); got != 1 {
		t.Errorf("nil state = %d", got)
	}
	for script, want := range map[string]int{"exit 0": 0, "exit 7": 7, "kill -TERM $$": 143} {
		cmd := exec.Command("/bin/sh", "-c", script)
		_ = cmd.Run()
		if got := processStateExitCode(cmd.ProcessState); got != want {
			t.Errorf("%q = %d, want %d", script, got, want)
		}
	}
}
