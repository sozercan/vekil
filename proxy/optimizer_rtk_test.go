//go:build !windows

package proxy

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func fakeRTKBinary(t *testing.T, script string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "rtk")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestRTKReduceOutputForwardsOnlyKnownFilters(t *testing.T) {
	optimizer := newRTKToolOptimizer(ToolOptimizerProviderConfig{Path: fakeRTKBinary(t, `printf '%s|' "$@"; cat`)})
	for filter, want := range map[string]string{
		"git-diff":        "pipe|--filter|git-diff|raw output",
		"":                "pipe|raw output",
		"--config=/tmp/x": "pipe|raw output",
		"unknown-filter":  "pipe|raw output",
	} {
		result, err := optimizer.ReduceOutput(context.Background(), ToolOutputReduceRequest{Output: "raw output", FilterHint: filter})
		if err != nil || !result.Changed || result.Output != want {
			t.Errorf("filter %q = %+v, %v; want output %q", filter, result, err, want)
		}
	}
}

func TestRTKReduceOutputKeepsOriginalWhenUnusable(t *testing.T) {
	for name, script := range map[string]string{
		"blank output": `cat >/dev/null; printf ' \n'`,
		"failure":      `cat >/dev/null; exit 3`,
	} {
		optimizer := newRTKToolOptimizer(ToolOptimizerProviderConfig{Path: fakeRTKBinary(t, script)})
		if result, _ := optimizer.ReduceOutput(context.Background(), ToolOutputReduceRequest{Output: "raw"}); result.Changed {
			t.Errorf("%s replaced the original output: %+v", name, result)
		}
	}
	oversized := newRTKToolOptimizer(ToolOptimizerProviderConfig{Path: fakeRTKBinary(t, `cat`), MaxStdoutBytes: 8})
	if result, err := oversized.ReduceOutput(context.Background(), ToolOutputReduceRequest{Output: strings.Repeat("x", 9)}); err == nil || result.Changed {
		t.Errorf("truncated output was accepted: %+v, %v", result, err)
	}
}
