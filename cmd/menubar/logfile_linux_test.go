package main

import (
	"path/filepath"
	"testing"
)

func TestMenubarLogPathFollowsXDGCache(t *testing.T) {
	cache := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cache)
	want := filepath.Join(cache, "vekil", "logs", "menubar.log")
	if got, err := menubarLogPath(); err != nil || got != want {
		t.Fatalf("menubarLogPath() = %q, %v; want %q", got, err, want)
	}
}
