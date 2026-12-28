package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"testing/iotest"
	"time"

	"github.com/sozercan/vekil/auth"
	"github.com/sozercan/vekil/logger"
)

func TestExecuteChatCompletionsUsesNativeChatWhenAvailable(t *testing.T) {
	var gotPath string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"chatcmpl-native","object":"chat.completion","created":1,"model":"gpt-upstream","choices":[{"index":0,"message":{"role":"assistant","content":"native"},"finish_reason":"stop"}]}`)
	}))
	defer upstream.Close()

	h := newChatExecutionTestHandler(t, upstream.URL, []string{providerEndpointChatCompletions, providerEndpointResponses})
	result, err := h.executeChatCompletions(context.Background(), []byte(`{"model":"gpt-public","messages":[{"role":"user","content":"hello"}]}`), chatExecutionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = result.Response.Body.Close() }()
	if result.Backend != chatBackendNativeChat || result.Response == nil || result.Completion != nil || result.Stream != nil {
		t.Fatalf("result = %#v", result)
	}
	if gotPath != providerEndpointChatCompletions {
		t.Fatalf("upstream path = %q", gotPath)
	}
}

func TestExecuteChatCompletionsConvertsResponsesJSON(t *testing.T) {
	fixture, err := os.ReadFile("testdata/chat_over_responses/nonstream_text.json")
	if err != nil {
		t.Fatal(err)
	}
	var gotPath string
	var gotBody map[string]any
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Errorf("decode upstream request: %v", err)
		}
		w.Header().Set("X-Request-Id", "req-synthetic")
		w.Header().Set("Set-Cookie", "fixture=discarded")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(fixture)
	}))
	defer upstream.Close()

	h := newChatExecutionTestHandler(t, upstream.URL, []string{providerEndpointResponses})
	result, err := h.executeChatCompletions(context.Background(), []byte(`{"model":"gpt-public","messages":[{"role":"user","content":"hello"}],"max_tokens":64}`), chatExecutionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if result.Backend != chatBackendResponses || result.Completion == nil || result.Response != nil || result.Stream != nil {
		t.Fatalf("result = %#v", result)
	}
	if gotPath != providerEndpointResponses || gotBody["model"] != "gpt-upstream" || gotBody["max_output_tokens"] != float64(64) {
		t.Fatalf("path/body = %q %#v", gotPath, gotBody)
	}
	if result.Completion.Model != "gpt-public" || result.Completion.Choices[0].Message.Role != "assistant" {
		t.Fatalf("completion = %#v", result.Completion)
	}
	if result.Headers.Get("X-Request-Id") != "req-synthetic" || result.Headers.Get("Set-Cookie") != "" || result.Headers.Get("Content-Type") != "" {
		t.Fatalf("safe headers = %#v", result.Headers)
	}
}

func newChatExecutionTestHandler(t *testing.T, baseURL string, endpoints []string) *ProxyHandler {
	t.Helper()
	h, err := NewProxyHandler(
		auth.NewTestAuthenticator("fixture"),
		logger.NewWithWriter(logger.LevelError, io.Discard),
		WithProvidersConfig(ProvidersConfig{Providers: []ProviderConfig{{
			ID:             "test-provider",
			Type:           string(providerTypeOpenAICompatible),
			Default:        true,
			BaseURL:        baseURL,
			AuthType:       string(providerAuthTypeNone),
			ModelDiscovery: string(providerModelDiscoveryStatic),
			Models: []ProviderModelConfig{{
				PublicID:   "gpt-public",
				Deployment: "gpt-upstream",
				Endpoints:  endpoints,
			}},
		}}}),
	)
	if err != nil {
		t.Fatalf("NewProxyHandler() error = %v", err)
	}
	h.retryBaseDelay = time.Millisecond
	t.Cleanup(h.BeginShutdown)
	return h
}

func TestExecuteChatCompletionsPinsReplayIDsToResponsesBackend(t *testing.T) {
	upstreamCalls := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls++
		http.Error(w, "unexpected", http.StatusInternalServerError)
	}))
	defer upstream.Close()
	h := newChatExecutionTestHandler(t, upstream.URL, []string{providerEndpointChatCompletions, providerEndpointResponses})
	body := []byte(`{"model":"gpt-public","messages":[{"role":"assistant","tool_calls":[{"id":"call_vekil_AAAAAAAAAAAAAAAAAAAAAA","type":"function","function":{"name":"f","arguments":"{}"}}]},{"role":"tool","tool_call_id":"call_vekil_AAAAAAAAAAAAAAAAAAAAAA","content":"ok"}]}`)
	_, err := h.executeChatCompletions(context.Background(), body, chatExecutionOptions{})
	var executionErr *chatExecutionError
	if !errors.As(err, &executionErr) || executionErr.Code != responsesChatReplayMissingCode {
		t.Fatalf("error = %#v", err)
	}
	if upstreamCalls != 0 {
		t.Fatalf("upstream calls = %d; replay ID must not be sent to native Chat", upstreamCalls)
	}
}

func TestExecuteChatCompletionsCanonicalErrorRetainsSafeHeaders(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "4")
		w.Header().Set("X-Request-Id", "req-error")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, "plain failure")
	}))
	defer upstream.Close()
	h := newChatExecutionTestHandler(t, upstream.URL, []string{providerEndpointResponses})
	result, err := h.executeChatCompletions(context.Background(), []byte(`{"model":"gpt-public","messages":[{"role":"user","content":"hello"}]}`), chatExecutionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = result.Response.Body.Close() }()
	if result.Headers.Get("Retry-After") != "4" || result.Headers.Get("X-Request-Id") != "req-error" {
		t.Fatalf("headers = %#v response headers=%#v", result.Headers, result.Response.Header)
	}
}

func TestCaptureNativeChatHTTPErrorClassifiersPreservesBodyReadError(t *testing.T) {
	const body = `{"error":{"type":"invalid_request_error","code":"bad_value","param":"messages"}}`
	readErr := errors.New("upstream body failed")
	resp := &http.Response{
		StatusCode: http.StatusBadRequest,
		Body: io.NopCloser(io.MultiReader(
			bytes.NewBufferString(body),
			iotest.ErrReader(readErr),
		)),
	}

	ctx, summary := WithRequestSummary(context.Background())
	capture := captureNativeChatHTTPErrorClassifiers(resp)
	capture.observe(ctx)
	replayed, err := io.ReadAll(resp.Body)
	if string(replayed) != body {
		t.Fatalf("replayed body = %q, want %q", replayed, body)
	}
	if !errors.Is(err, readErr) {
		t.Fatalf("replayed error = %v, want %v", err, readErr)
	}
	classifiers := map[string]string{}
	for _, field := range summary.LoggerFields() {
		if value, ok := field.Value.(string); ok {
			classifiers[field.Key] = value
		}
	}
	if classifiers["error_type"] != "invalid_request_error" || classifiers["error_code"] != "bad_value" || classifiers["error_param"] != "messages" {
		t.Fatalf("classifiers = %#v", classifiers)
	}
}

func TestCaptureNativeChatHTTPErrorClassifiersDoesNotReadAhead(t *testing.T) {
	const body = `{"error":{"type":"invalid_request_error","code":"bad_value","param":"messages"}}`
	started := make(chan struct{})
	release := make(chan struct{})
	resp := &http.Response{
		StatusCode: http.StatusBadRequest,
		Body: &gatedErrorBody{
			Reader:  bytes.NewBufferString(body),
			started: started,
			release: release,
		},
	}
	done := make(chan *upstreamErrorClassifierCapture, 1)
	go func() { done <- captureNativeChatHTTPErrorClassifiers(resp) }()
	var capture *upstreamErrorClassifierCapture
	select {
	case capture = <-done:
	case <-time.After(200 * time.Millisecond):
		close(release)
		t.Fatal("classifier capture blocked waiting for the upstream error body")
	}
	select {
	case <-started:
		close(release)
		t.Fatal("classifier capture read the body before passthrough consumption")
	default:
	}

	ctx, summary := WithRequestSummary(context.Background())
	capture.observe(ctx)
	close(release)
	replayed, err := io.ReadAll(resp.Body)
	if err != nil || string(replayed) != body {
		t.Fatalf("replayed body = %q, err = %v", replayed, err)
	}
	fields := map[string]string{}
	for _, field := range summary.LoggerFields() {
		if value, ok := field.Value.(string); ok {
			fields[field.Key] = value
		}
	}
	if fields["error_type"] != "invalid_request_error" || fields["error_code"] != "bad_value" || fields["error_param"] != "messages" {
		t.Fatalf("classifiers = %#v", fields)
	}
}

type gatedErrorBody struct {
	io.Reader
	started chan struct{}
	release chan struct{}
	read    bool
}

func (b *gatedErrorBody) Read(p []byte) (int, error) {
	if !b.read {
		b.read = true
		close(b.started)
		<-b.release
	}
	return b.Reader.Read(p)
}

func (*gatedErrorBody) Close() error { return nil }

func TestParseResponsesChatErrorDetailsCopiesFlatCopilotMessage(t *testing.T) {
	details := parseResponsesChatErrorDetails(http.StatusBadRequest, []byte(
		`{"code":"invalid_request_body","message":"  invalid reasoning effort  "}`,
	))
	if details.message != "invalid reasoning effort" || details.code != "invalid_request_body" {
		t.Fatalf("flat error details = %#v", details)
	}
}

func TestExecuteChatCompletionsDoesNotRerouteReplayLikeNativeIDs(t *testing.T) {
	upstreamCalls := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls++
		if r.URL.Path != providerEndpointChatCompletions {
			t.Fatalf("path = %q", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"chatcmpl-native","object":"chat.completion","created":1,"model":"gpt-upstream","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
	}))
	defer upstream.Close()
	h := newChatExecutionTestHandler(t, upstream.URL, []string{providerEndpointChatCompletions, providerEndpointResponses})
	body := []byte(`{"model":"gpt-public","messages":[{"role":"assistant","tool_calls":[{"id":"call_vekil_call_customer_job","type":"function","function":{"name":"f","arguments":"{}"}}]},{"role":"tool","tool_call_id":"call_vekil_call_customer_job","content":"ok"}]}`)
	result, err := h.executeChatCompletions(context.Background(), body, chatExecutionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = result.Response.Body.Close() }()
	if result.Backend != chatBackendNativeChat || upstreamCalls != 1 {
		t.Fatalf("backend/calls = %v/%d", result.Backend, upstreamCalls)
	}
}

func TestChatRequestContainsResponsesReplayIDCaseInsensitiveFallback(t *testing.T) {
	tests := []struct {
		name string
		body string
		want bool
	}{
		{
			name: "nested fallback",
			body: `{"messages":[{"Role":"assistant","Tool_Calls":[{"ID":"call_vekil_AAAAAAAAAAAAAAAAAAAAAA"}]},{"Role":"tool","Tool_Call_ID":"call_vekil_AAAAAAAAAAAAAAAAAAAAAA"}]}`,
			want: true,
		},
		{
			name: "top-level fallback",
			body: `{"Messages":[{"role":"tool","tool_call_id":"call_vekil_AAAAAAAAAAAAAAAAAAAAAA"}]}`,
			want: true,
		},
		{
			name: "exact key preferred over folded sibling",
			body: `{"messages":[{"role":"user","content":"hello"}],"MESSAGES":[{"role":"tool","tool_call_id":"call_vekil_AAAAAAAAAAAAAAAAAAAAAA"}]}`,
			want: false,
		},
		{
			name: "unicode-escaped replay prefix",
			body: `{"messages":[{"role":"tool","tool_call_id":"call\u005fvekil\u005fAAAAAAAAAAAAAAAAAAAAAA"}]}`,
			want: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := chatRequestContainsResponsesReplayID([]byte(tc.body)); got != tc.want {
				t.Fatalf("chatRequestContainsResponsesReplayID(%s) = %v, want %v", tc.body, got, tc.want)
			}
		})
	}
}

func TestChatExecutionErrorFromStreamTermination(t *testing.T) {
	if got := chatExecutionErrorFromStreamTermination(context.DeadlineExceeded); got == nil || got.StatusCode != http.StatusGatewayTimeout || got.Code != "gateway_timeout" {
		t.Fatalf("deadline mapping = %#v", got)
	}
	if got := chatExecutionErrorFromStreamTermination(errChatStreamClientWriteFailed); got != nil {
		t.Fatalf("client write mapping = %#v", got)
	}
}
