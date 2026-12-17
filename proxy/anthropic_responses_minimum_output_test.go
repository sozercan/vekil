package proxy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/sozercan/vekil/logger"
	"github.com/sozercan/vekil/models"
)

const claudeCodeProbeAgent = "claude-cli/1.0.83 (external, cli)"
const claudeCodeProbeBody = `{"model":%q,"max_tokens":1,"messages":[{"role":"user","content":[{"type":"text","text":"Hi","cache_control":{"type":"ephemeral"}}]}]}`

func claudeCodeProbeRequest(model string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(fmt.Sprintf(claudeCodeProbeBody, model)))
	req.Header.Set("User-Agent", claudeCodeProbeAgent)
	return req
}

func TestHandleAnthropicMessagesResponsesBackedClaudeCodeProbe(t *testing.T) {
	fixture, err := os.ReadFile("testdata/chat_over_responses/stream_text.sse")
	if err != nil {
		t.Fatal(err)
	}
	var upstreamRequest map[string]any
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&upstreamRequest); err != nil {
			t.Error(err)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write(fixture)
	}))
	defer upstream.Close()

	h := newChatExecutionTestHandler(t, upstream.URL, []string{providerEndpointResponses})
	rec := httptest.NewRecorder()
	h.HandleAnthropicMessages(rec, claudeCodeProbeRequest("gpt-public"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if upstreamRequest["max_output_tokens"] != float64(responsesChatMinimumOutputTokens) {
		t.Fatalf("upstream max_output_tokens = %v, want %d", upstreamRequest["max_output_tokens"], responsesChatMinimumOutputTokens)
	}
	var response models.AnthropicResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.Type != "message" || response.Model != "gpt-public" {
		t.Fatalf("response = %#v", response)
	}
}

func TestHandleAnthropicMessagesResponsesBackedRejectsSmallGenerationLimits(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("unexpected upstream dispatch")
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer upstream.Close()
	h := newChatExecutionTestHandler(t, upstream.URL, []string{providerEndpointResponses})
	probe := fmt.Sprintf(claudeCodeProbeBody, "gpt-public")
	for _, tt := range []struct{ name, agent, body string }{
		{"other client", "other/1.0", probe},
		{"classification", claudeCodeProbeAgent, strings.Replace(probe, `"Hi"`, `"Is 2 prime? Y/N"`, 1)},
		{"uncached", claudeCodeProbeAgent, strings.Replace(probe, `,"cache_control":{"type":"ephemeral"}`, "", 1)},
		{"streaming", claudeCodeProbeAgent, strings.Replace(probe, `"messages"`, `"stream":true,"messages"`, 1)},
		{"system prompt", claudeCodeProbeAgent, strings.Replace(probe, `"messages"`, `"system":"Classify the greeting","messages"`, 1)},
		{"larger limit", claudeCodeProbeAgent, strings.Replace(probe, `"max_tokens":1`, `"max_tokens":15`, 1)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(tt.body))
			req.Header.Set("User-Agent", tt.agent)
			rec := httptest.NewRecorder()
			h.HandleAnthropicMessages(rec, req)
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "at least 16") {
				t.Fatalf("status = %d body=%s, want the local minimum rejection", rec.Code, rec.Body.String())
			}
		})
	}
}

func TestHandleAnthropicMessagesNativeChatKeepsSmallOutputLimit(t *testing.T) {
	var upstreamRequest map[string]any
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&upstreamRequest); err != nil {
			t.Fatal(err)
		}
		writeChatTextStream(w, "gpt-upstream", "H")
	}))
	defer upstream.Close()

	h := newChatExecutionTestHandler(t, upstream.URL, []string{providerEndpointChatCompletions})
	rec := httptest.NewRecorder()
	h.HandleAnthropicMessages(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewBufferString(`{"model":"gpt-public","max_tokens":1,"messages":[{"role":"user","content":"Hi"}]}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	limit := upstreamRequest["max_tokens"]
	if limit == nil {
		limit = upstreamRequest["max_completion_tokens"]
	}
	if limit != float64(1) {
		t.Fatalf("upstream output limit = %v, want the client's 1", limit)
	}
}

func TestHandleOpenAIChatCompletionsResponsesBackedStillRejectsSmallOutputLimit(t *testing.T) {
	upstreamCalls := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls++
		http.Error(w, "unexpected", http.StatusInternalServerError)
	}))
	defer upstream.Close()

	h := newChatExecutionTestHandler(t, upstream.URL, []string{providerEndpointResponses})
	rec := httptest.NewRecorder()
	h.HandleOpenAIChatCompletions(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(`{"model":"gpt-public","max_tokens":1,"messages":[{"role":"user","content":"Hi"}]}`)))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "at least 16") {
		t.Fatalf("status = %d body=%s, want the local minimum rejection", rec.Code, rec.Body.String())
	}
	if upstreamCalls != 0 {
		t.Fatalf("upstream calls = %d, want 0", upstreamCalls)
	}
}

func TestHandleAnthropicMessagesPolicyClaudeCodeProbeRaisesLimitOnlyOverResponses(t *testing.T) {
	fixture, err := os.ReadFile("testdata/chat_over_responses/stream_text.sse")
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name                  string
		baselineRoute         int
		limitField            string
		wantLimit             float64
		respondsOverResponses bool
	}{
		{name: "native Chat baseline keeps the client limit", baselineRoute: 1, limitField: "max_tokens", wantLimit: 1},
		{name: "Responses baseline raises the limit", baselineRoute: 0, limitField: "max_output_tokens", wantLimit: responsesChatMinimumOutputTokens, respondsOverResponses: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var terminal map[string]any
			lightRequests := 0
			light := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer func() { _ = r.Body.Close() }()
				lightRequests++
				if err := json.NewDecoder(r.Body).Decode(&terminal); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				if tt.respondsOverResponses {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = w.Write(fixture)
					return
				}
				writeChatTextStream(w, "light-model", "Hi")
			}))
			defer light.Close()
			powerful := newPolicyIntegrationUpstream(t, policyClassifierSignals{})
			cfg := policyIntegrationConfig(light.URL, powerful.server.URL, policyConfigModeOff)
			cfg.ModelRoutes[tt.baselineRoute].Endpoints = []string{providerEndpointResponses}
			h, err := NewProxyHandler(nil, logger.NewWithWriter(logger.LevelError, io.Discard),
				WithProvidersConfig(cfg),
				WithPolicyRoutingMode(PolicyRoutingModeOff),
			)
			if err != nil {
				t.Fatal(err)
			}

			rec := httptest.NewRecorder()
			h.HandleAnthropicMessages(rec, claudeCodeProbeRequest("coding-economy"))
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
			}
			if lightRequests != 1 {
				t.Fatalf("light requests = %d, want 1", lightRequests)
			}
			limit := terminal[tt.limitField]
			if limit == nil && tt.limitField == "max_tokens" {
				limit = terminal["max_completion_tokens"]
			}
			if limit != tt.wantLimit {
				t.Fatalf("terminal %s = %v, want %v", tt.limitField, limit, tt.wantLimit)
			}
		})
	}
}

func writeChatTextStream(w http.ResponseWriter, model, text string) {
	w.Header().Set("Content-Type", "text/event-stream")
	for _, chunk := range []string{
		fmt.Sprintf(`{"id":"chat-1","object":"chat.completion.chunk","model":%q,"choices":[{"index":0,"delta":{"role":"assistant","content":%q},"finish_reason":null}]}`, model, text),
		fmt.Sprintf(`{"id":"chat-1","object":"chat.completion.chunk","model":%q,"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`, model),
		fmt.Sprintf(`{"id":"chat-1","object":"chat.completion.chunk","model":%q,"choices":[],"usage":{"prompt_tokens":2,"completion_tokens":1,"total_tokens":3}}`, model),
		"[DONE]",
	} {
		_, _ = fmt.Fprintf(w, "data: %s\n\n", chunk)
	}
}
