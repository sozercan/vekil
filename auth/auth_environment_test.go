package auth

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestProxyURLFromEnvironment(t *testing.T) {
	names := []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy"}
	for _, tc := range []struct {
		name, scheme, want string
		env                map[string]string
	}{
		{"unset", "https", "", nil},
		{"https first", "https", "127.0.0.1:1", map[string]string{"HTTPS_PROXY": "http://127.0.0.1:1", "HTTP_PROXY": "http://127.0.0.1:2"}},
		{"http ignores https", "http", "127.0.0.1:2", map[string]string{"HTTPS_PROXY": "http://127.0.0.1:1", "HTTP_PROXY": "http://127.0.0.1:2"}},
		{"bare host and port", "https", "localhost:3128", map[string]string{"HTTPS_PROXY": "localhost:3128"}},
		{"all proxy fallback", "http", "[::1]:3", map[string]string{"ALL_PROXY": "socks5://[::1]:3"}},
		{"skips malformed", "https", "127.0.0.1:4", map[string]string{"HTTPS_PROXY": "http://%zz", "ALL_PROXY": "http://127.0.0.1:4"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, name := range names {
				t.Setenv(name, "")
			}
			for name, value := range tc.env {
				t.Setenv(name, value)
			}
			got := ""
			if proxyURL := proxyURLFromEnvironment(tc.scheme); proxyURL != nil {
				got = proxyURL.Host
			}
			if got != tc.want {
				t.Fatalf("proxy host = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestGitHubCLIExecutableFallsBackToCommonPaths(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("executable bits are not available on Windows")
	}
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	plain, executable := filepath.Join(dir, "plain"), filepath.Join(dir, "gh-common")
	if err := os.WriteFile(plain, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(executable, nil, 0o700); err != nil {
		t.Fatal(err)
	}
	previous := githubCLICommonPaths
	t.Cleanup(func() { githubCLICommonPaths = previous })

	githubCLICommonPaths = []string{filepath.Join(dir, "missing"), dir, plain, executable}
	if got, err := (&Authenticator{}).gitHubCLIExecutable(); err != nil || got != executable {
		t.Fatalf("gitHubCLIExecutable() = %q, %v; want %q", got, err, executable)
	}
	githubCLICommonPaths = []string{dir, plain}
	if got, err := (&Authenticator{}).gitHubCLIExecutable(); !IsInteractiveLoginRequired(err) {
		t.Fatalf("gitHubCLIExecutable() = %q, %v; want a login-required error", got, err)
	}
}

func TestAtomicWriteFileFailureKeepsExistingTarget(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	if err := os.MkdirAll(filepath.Join(target, "occupied"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := atomicWriteFile(target, []byte("secret"), 0o600); err == nil {
		t.Fatal("atomicWriteFile replaced a directory")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "target" {
		t.Fatalf("temporary files left behind: %v", entries)
	}
}
