package main

import (
	"os"
	"os/exec"
	"strconv"
	"testing"
	"time"
)

func TestStartAndReapLeavesNoZombie(t *testing.T) {
	path, err := exec.LookPath("true")
	if err != nil {
		t.Skip("true is unavailable")
	}
	cmd := exec.Command(path)
	startAndReap(cmd)
	proc := "/proc/" + strconv.Itoa(cmd.Process.Pid)
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if _, err := os.Stat(proc); os.IsNotExist(err) {
			return
		}
	}
	t.Fatal("finished helper process was not reaped")
}

func TestStartAndReapToleratesMissingHelper(t *testing.T) {
	startAndReap(exec.Command("/nonexistent/vekil-helper"))
}
