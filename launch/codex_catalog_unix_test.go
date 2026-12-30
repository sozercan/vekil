//go:build !windows

package launch

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadCodexModelTemplate(t *testing.T) {
	const catalog = `{"models":[{"slug":"first","marker":1},{"slug":"gpt-5.5","marker":2},{"slug":"pinned","marker":3}]}`
	for _, tc := range []struct {
		name, script, model, want string
	}{
		{"exact model", "echo '" + catalog + "'", "pinned", "pinned"},
		{"known default", "echo '" + catalog + "'", "unlisted", "gpt-5.5"},
		{"first entry", `echo '{"models":[{"slug":"first"}]}'`, "unlisted", "first"},
		{"empty catalog", `echo '{"models":[]}'`, "pinned", "vekil"},
		{"invalid output", `echo 'not json'`, "pinned", "vekil"},
		{"command failure", "exit 2", "pinned", "vekil"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "codex")
			script := "#!/bin/sh\n[ \"$*\" = 'debug models --bundled' ] || exit 9\n" + tc.script + "\n"
			if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			template := loadCodexModelTemplate(resolvedExecutable{path: path}, os.Environ(), tc.model)
			if template["slug"] != tc.want {
				t.Fatalf("template slug = %v, want %q", template["slug"], tc.want)
			}
		})
	}
}
