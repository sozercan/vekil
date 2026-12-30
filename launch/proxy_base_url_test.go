package launch

import "testing"

func TestProxyBaseURL(t *testing.T) {
	for addr, want := range map[string]string{
		"127.0.0.1:1337":           "http://127.0.0.1:1337",
		":1337":                    "http://127.0.0.1:1337",
		"0.0.0.0:1337":             "http://127.0.0.1:1337",
		"[::]:1337":                "http://[::1]:1337",
		"[::1]:1337":               "http://[::1]:1337",
		"https://proxy.internal/":  "https://proxy.internal",
		" http://127.0.0.1:1337/ ": "http://127.0.0.1:1337",
	} {
		if got, err := proxyBaseURL(addr); err != nil || got != want {
			t.Errorf("proxyBaseURL(%q) = %q, %v; want %q", addr, got, err, want)
		}
	}
	for _, addr := range []string{"", " ", "127.0.0.1", "::1"} {
		if got, err := proxyBaseURL(addr); err == nil {
			t.Errorf("proxyBaseURL(%q) = %q, want an error", addr, got)
		}
	}
}
