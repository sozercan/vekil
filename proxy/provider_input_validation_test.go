package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestParseOpenAICodexLastRefresh(t *testing.T) {
	want := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, raw := range []string{`"2026-01-02T03:04:05Z"`, `" 2026-01-02T05:04:05+02:00 "`, `1767323045`} {
		if got := parseOpenAICodexLastRefresh(json.RawMessage(raw)); got == nil || !got.Equal(want) || got.Location() != time.UTC {
			t.Errorf("%s = %v, want %v", raw, got, want)
		}
	}
	for _, raw := range []string{"", "null", `""`, `"yesterday"`, `{}`, `1.5`} {
		if got := parseOpenAICodexLastRefresh(json.RawMessage(raw)); got != nil {
			t.Errorf("%q = %v, want nil", raw, got)
		}
	}
}

func TestValidProviderHeaderName(t *testing.T) {
	for _, name := range []string{"api-key", "X-Api-Key", "x_custom.1", "!#$%&'*+-.^_`|~"} {
		if !validProviderHeaderName(name) {
			t.Errorf("header name %q was rejected", name)
		}
	}
	for _, name := range []string{"", "two words", "colon:", "line\nbreak", "naïve", "a/b"} {
		if validProviderHeaderName(name) {
			t.Errorf("header name %q was accepted", name)
		}
	}
}

func TestWebSearchMCPRejectsInvalidRequests(t *testing.T) {
	handler := newWebSearchMCPTestHandler(t, &fakeGitHubMCP{t: t})
	for _, tc := range []struct {
		name, body string
		status     int
		code       int
	}{
		{"malformed", `{`, http.StatusBadRequest, jsonRPCInvalidRequest},
		{"batch", `[{"jsonrpc":"2.0","id":1,"method":"ping"}]`, http.StatusBadRequest, jsonRPCInvalidRequest},
		{"wrong version", `{"jsonrpc":"1.0","id":1,"method":"ping"}`, http.StatusBadRequest, jsonRPCInvalidRequest},
		{"missing method", `{"jsonrpc":"2.0","id":1}`, http.StatusBadRequest, jsonRPCInvalidRequest},
		{"too large", `{"jsonrpc":"2.0","id":1,"method":"` + strings.Repeat("x", webSearchMCPRequestBodyLimit) + `"}`, http.StatusRequestEntityTooLarge, jsonRPCInvalidRequest},
		{"unknown method", `{"jsonrpc":"2.0","id":1,"method":"resources/list"}`, http.StatusOK, jsonRPCMethodNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder, message := postWebSearchMCP(t, handler, tc.body)
			if recorder.Code != tc.status || message.Error == nil || message.Error.Code != tc.code {
				t.Fatalf("status = %d, message = %+v", recorder.Code, message)
			}
		})
	}
}

func TestReadMCPResponseEventStream(t *testing.T) {
	read := func(body string) (mcpMessage, error) {
		return readMCPResponse(&http.Response{
			Header: http.Header{"Content-Type": {"text/event-stream; charset=utf-8"}},
			Body:   io.NopCloser(strings.NewReader(body)),
		}, json.RawMessage("2"))
	}
	stream := ": keepalive\n\n" +
		"data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\"}\n\n" +
		"data: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"stale\":true}}\n\n" +
		"event: message\ndata: {\"jsonrpc\":\"2.0\",\ndata: \"id\":2,\"result\":{\"ok\":true}}"
	if message, err := read(stream); err != nil || string(message.Result) != `{"ok":true}` {
		t.Fatalf("message = %+v, %v", message, err)
	}
	if _, err := read("data: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{}}\n\n"); err == nil {
		t.Fatal("a response for another request was accepted")
	}
}
