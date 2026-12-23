package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sozercan/vekil/auth"
)

func TestPolicyResponsesBackedStreamFailureAfterOutputHidesUpstreamDetails(t *testing.T) {
	const private = "deployment gpt-5.6-luna-private exploded"
	for _, tc := range []struct {
		name, path, body, wantType string
		handle                     func(*ProxyHandler) http.HandlerFunc
	}{
		{
			name: "openai", path: providerEndpointChatCompletions, wantType: `"code":"upstream_error"`,
			body:   `{"model":"gpt-5.6-semantic","stream":true,"messages":[{"role":"user","content":"Explain one symbol."}],"max_completion_tokens":256}`,
			handle: func(h *ProxyHandler) http.HandlerFunc { return h.HandleOpenAIChatCompletions },
		},
		{
			name: "anthropic", path: providerEndpointMessages, wantType: `"type":"rate_limit_error"`,
			body:   `{"model":"gpt-5.6-semantic","stream":true,"max_tokens":256,"messages":[{"role":"user","content":"Explain one symbol."}]}`,
			handle: func(h *ProxyHandler) http.HandlerFunc { return h.HandleAnthropicMessages },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := newConversationSignalWriter("hello")
			classifier := newCopilotResponsesPolicyUpstream(t, policyClassifierSignals{
				TurnType: policyTurnTypeLookup, CodeScope: policyCodeScopeNone, RiskLevel: policyRiskLevelLow,
			})
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
					return
				}
				if !strings.Contains(string(body), `"stream":true`) {
					forwarded, _ := http.NewRequest(r.Method, classifier.server.URL+r.URL.RequestURI(), strings.NewReader(string(body)))
					forwarded.Header = r.Header
					resp, err := http.DefaultClient.Do(forwarded)
					if err != nil {
						t.Error(err)
						return
					}
					defer func() { _ = resp.Body.Close() }()
					w.WriteHeader(resp.StatusCode)
					_, _ = io.Copy(w, resp.Body)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				for _, data := range []string{
					`{"type":"response.created","sequence_number":0,"response":{"id":"r1","created_at":1,"status":"in_progress"}}`,
					`{"type":"response.output_item.added","sequence_number":1,"output_index":0,"item":{"type":"message","id":"m1","status":"in_progress","role":"assistant","content":[]}}`,
					`{"type":"response.content_part.added","sequence_number":2,"item_id":"m1","output_index":0,"content_index":0,"part":{"type":"output_text","text":""}}`,
					`{"type":"response.output_text.delta","sequence_number":3,"item_id":"m1","output_index":0,"content_index":0,"delta":"hello"}`,
				} {
					_, _ = io.WriteString(w, "data: "+data+"\n\n")
				}
				w.(http.Flusher).Flush()
				select {
				case <-recorder.matched:
				case <-time.After(5 * time.Second):
					t.Error("client never received output before the failure")
				}
				_, _ = io.WriteString(w, `data: {"type":"response.failed","sequence_number":4,"response":{"id":"r1","status":"failed","error":{"code":"rate_limit_exceeded","message":"`+private+`"}}}`+"\n\n")
			}))
			defer upstream.Close()
			h, err := NewProxyHandler(auth.NewTestAuthenticator("fixture-token"), nil,
				WithCopilotBaseURL(upstream.URL),
				WithProvidersConfig(directCopilotResponsesPolicyConfig(policyConfigModeEnforce)),
				WithPolicyRoutingMode(PolicyRoutingModeEnforce),
			)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(h.BeginShutdown)
			if err := h.InitializePolicyRouting(t.Context()); err != nil {
				t.Fatal(err)
			}

			tc.handle(h)(recorder, httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body)))

			recorder.mu.Lock()
			body := recorder.body.String()
			recorder.mu.Unlock()
			if !strings.Contains(body, "hello") || !strings.Contains(body, "upstream request failed") || !strings.Contains(body, tc.wantType) {
				t.Fatalf("stream = %s, want output followed by a sanitized error", body)
			}
			if strings.Contains(body, "private") || strings.Contains(body, "luna") {
				t.Fatalf("policy stream leaked upstream identity: %s", body)
			}
		})
	}
}

func TestAnthropicNativeChatStreamErrorKeepsRateLimitType(t *testing.T) {
	recorder := httptest.NewRecorder()
	streamOpenAIToAnthropicWithLifecycle(recorder, io.NopCloser(strings.NewReader(
		`data: {"id":"c","choices":[{"index":0,"delta":{"role":"assistant","content":"hi"}}]}`+"\n\n"+
			`data: {"error":{"type":"server_error","code":"rate_limit_exceeded","message":"slow down"}}`+"\n\n")), "model", "msg", nil, nil, streamLifecycleHooks{})
	if body := recorder.Body.String(); !strings.Contains(body, `"type":"rate_limit_error"`) {
		t.Fatalf("stream = %s, want rate_limit_error", body)
	}
}
