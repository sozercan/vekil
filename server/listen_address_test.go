package server

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/sozercan/vekil/auth"
	"github.com/sozercan/vekil/logger"
)

func TestListenAddress(t *testing.T) {
	for _, tc := range []struct{ host, want string }{
		{"127.0.0.1", "127.0.0.1:1337"},
		{"localhost", "localhost:1337"},
		{"", ":1337"},
		{"::1", "[::1]:1337"},
		{"[::1]", "[::1]:1337"},
		{"::", "[::]:1337"},
	} {
		if got := listenAddress(tc.host, "1337"); got != tc.want {
			t.Errorf("listenAddress(%q) = %q, want %q", tc.host, got, tc.want)
		}
	}
}

func TestServerListensOnIPv6Loopback(t *testing.T) {
	probe, err := net.Listen("tcp", "[::1]:0")
	if err != nil {
		t.Skipf("IPv6 loopback is unavailable: %v", err)
	}
	_ = probe.Close()
	srv, err := New(auth.NewTestAuthenticator("token"), logger.NewWithWriter(logger.LevelError, io.Discard), "::1", "0")
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Stop(t.Context()) })
	resp, err := http.Get("http://" + srv.Addr() + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /healthz = %d", resp.StatusCode)
	}
}

func TestProviderValidationGateWritesValidJSON(t *testing.T) {
	want := "profile \x01 \"quoted\" \u2028 failed"
	gate := withProviderValidationGate(http.NotFoundHandler(), fakeStartupReadinessGate{policyPending: true, policyDiagnostic: want})
	recorder := httptest.NewRecorder()
	gate.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	var body struct {
		Error struct{ Message, Type string }
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatalf("invalid JSON %q: %v", recorder.Body.String(), err)
	}
	if recorder.Code != http.StatusServiceUnavailable || body.Error.Message != want || body.Error.Type != "service_unavailable" {
		t.Fatalf("status=%d body=%+v", recorder.Code, body)
	}
}
