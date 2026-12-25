package proxy

import "testing"

func TestResolveFilterHintRequiresCommandTokenBoundaries(t *testing.T) {
	tests := []struct {
		command string
		want    string
	}{
		{command: "go test", want: "go-test"},
		{command: "git diff --stat", want: "git-diff"},
		{command: "git status --short", want: "git-status"},
		{command: "pytest -q", want: "pytest"},
		{command: "cargo test --workspace", want: "cargo-test"},
		{command: "vitest run", want: "vitest"},
		{command: "vitestify", want: ""},
		{command: "npx vitest run", want: "vitest"},
	}
	for _, tt := range tests {
		t.Run(tt.command, func(t *testing.T) {
			if got := ResolveFilterHint(tt.command); got != tt.want {
				t.Fatalf("ResolveFilterHint(%q) = %q, want %q", tt.command, got, tt.want)
			}
		})
	}
}
