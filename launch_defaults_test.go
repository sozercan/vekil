//go:build !windows

package main

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/sozercan/vekil/proxy"
)

func TestOpenLaunchLogResolvesHomePaths(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, tc := range []struct{ configured, wantPrefix string }{
		{"", filepath.Join(home, ".config", "vekil", "logs", "launch-codex-")},
		{" ~/custom/proxy.jsonl ", filepath.Join(home, "custom", "proxy.jsonl")},
	} {
		file, path, err := openLaunchLog("codex", tc.configured)
		if err != nil {
			t.Fatal(err)
		}
		_ = file.Close()
		if !strings.HasPrefix(path, tc.wantPrefix) || !strings.HasSuffix(path, ".jsonl") {
			t.Errorf("openLaunchLog(%q) path = %q, want prefix %q", tc.configured, path, tc.wantPrefix)
		}
		info, err := os.Stat(filepath.Dir(path))
		if err != nil || info.Mode().Perm() != 0o700 {
			t.Errorf("log directory mode = %v, %v; want 0700", info, err)
		}
	}
}

func TestLaunchModelInfoFromProviderConfig(t *testing.T) {
	yes, window := true, int64(200000)
	cfg := proxy.ProviderModelConfig{
		PublicID: " coder ", Endpoints: []string{"/responses"}, ReasoningEffort: []string{"low"},
		Vision: &yes, ParallelToolCalls: &yes, ContextWindow: &window,
	}
	model := launchModelInfoFromProviderConfig(cfg)
	if model.ID != "coder" || model.Name != "coder" || model.Capabilities.Limits.MaxContextWindowTokens != window {
		t.Fatalf("model identity = %+v", model)
	}
	supports := model.Capabilities.Supports
	if !supports.Vision || !supports.ParallelToolCalls || !reflect.DeepEqual(supports.ReasoningEffort, []string{"low"}) {
		t.Fatalf("model capabilities = %+v", supports)
	}
	model.SupportedEndpoints[0] = "changed"
	if cfg.Endpoints[0] != "/responses" {
		t.Fatal("model metadata aliases the provider config")
	}
	if plain := launchModelInfoFromProviderConfig(proxy.ProviderModelConfig{PublicID: "p", Name: "Plain"}); plain.Name != "Plain" || plain.Capabilities.Supports.Vision {
		t.Fatalf("defaults = %+v", plain)
	}
}
