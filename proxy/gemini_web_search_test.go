package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/sozercan/vekil/auth"
	"github.com/sozercan/vekil/logger"
	"github.com/sozercan/vekil/models"
)

func TestHandleGeminiGoogleSearchLoopNonStreaming(t *testing.T) {
	var (
		mu            sync.Mutex
		chatRound     int
		capturedCalls []models.OpenAIRequest
	)
	fakeMCP := &fakeGitHubMCP{
		t:          t,
		tools:      []string{"web_search"},
		callResult: `{"content":[{"type":"text","text":"Go 1.26 was released in February 2026. [Source](https://go.dev/doc/go1.26)"}]}`,
	}

	handler := newTestProxyHandler(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/mcp/" {
			fakeMCP.ServeHTTP(w, r)
			return
		}
		if r.URL.Path != "/chat/completions" {
			t.Fatalf("unexpected path %q", r.URL.Path)
		}

		body, _ := io.ReadAll(r.Body)
		var oaiReq models.OpenAIRequest
		if err := json.Unmarshal(body, &oaiReq); err != nil {
			t.Fatalf("unmarshal upstream chat request: %v", err)
		}
		mu.Lock()
		chatRound++
		round := chatRound
		capturedCalls = append(capturedCalls, oaiReq)
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		switch round {
		case 1:
			_, _ = fmt.Fprint(w, "data: {\"id\":\"chatcmpl-1\",\"model\":\"gemini-2.5-pro\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"tool_calls\":[{\"index\":0,\"id\":\"call_ws_1\",\"type\":\"function\",\"function\":{\"name\":\"__vekil_google_search\",\"arguments\":\"{\\\"query\\\":\\\"latest Go release\\\"}\"}}]},\"finish_reason\":null}]}\n\n")
			_, _ = fmt.Fprint(w, "data: {\"id\":\"chatcmpl-1\",\"model\":\"gemini-2.5-pro\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5,\"total_tokens\":15}}\n\n")
			_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
		case 2:
			_, _ = fmt.Fprint(w, "data: {\"id\":\"chatcmpl-2\",\"model\":\"gemini-2.5-pro\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Go 1.26 is the latest release.\"},\"finish_reason\":null}]}\n\n")
			_, _ = fmt.Fprint(w, "data: {\"id\":\"chatcmpl-2\",\"model\":\"gemini-2.5-pro\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":25,\"completion_tokens\":8,\"total_tokens\":33}}\n\n")
			_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
		default:
			t.Fatalf("unexpected chat round %d", round)
		}
	})

	reqBody := `{
		"contents": [{"role": "user", "parts": [{"text": "What is the latest Go release?"}]}],
		"tools": [{"googleSearch": {}}]
	}`
	req := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-2.5-pro:generateContent", strings.NewReader(reqBody))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	handler.HandleGeminiModels(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("StatusCode = %d, want 200: %s", resp.StatusCode, string(body))
	}

	var geminiResp models.GeminiGenerateContentResponse
	if err := json.NewDecoder(resp.Body).Decode(&geminiResp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(geminiResp.Candidates) != 1 || geminiResp.Candidates[0].Content == nil || len(geminiResp.Candidates[0].Content.Parts) != 1 {
		t.Fatalf("unexpected candidates: %#v", geminiResp.Candidates)
	}
	if got := derefString(geminiResp.Candidates[0].Content.Parts[0].Text); got != "Go 1.26 is the latest release." {
		t.Errorf("text = %q, want grounded answer", got)
	}
	if geminiResp.Candidates[0].GroundingMetadata == nil || len(geminiResp.Candidates[0].GroundingMetadata.WebSearchQueries) != 1 || geminiResp.Candidates[0].GroundingMetadata.WebSearchQueries[0] != "latest Go release" {
		t.Errorf("GroundingMetadata = %#v, want [latest Go release]", geminiResp.Candidates[0].GroundingMetadata)
	}
	if geminiResp.UsageMetadata == nil || geminiResp.UsageMetadata.PromptTokenCount != 35 || geminiResp.UsageMetadata.CandidatesTokenCount != 13 || geminiResp.UsageMetadata.TotalTokenCount != 48 {
		t.Errorf("UsageMetadata = %#v, want accumulated usage (35/13/48)", geminiResp.UsageMetadata)
	}

	fakeMCP.mu.Lock()
	rawArgs := string(fakeMCP.callArgs)
	fakeMCP.mu.Unlock()
	if !strings.Contains(rawArgs, `"query":"latest Go release"`) {
		t.Errorf("MCP callArgs = %s, want latest Go release", rawArgs)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(capturedCalls) != 2 {
		t.Fatalf("capturedCalls = %d, want 2", len(capturedCalls))
	}
	if len(capturedCalls[0].Tools) != 1 || capturedCalls[0].Tools[0].Function.Name != geminiSyntheticWebSearchToolName {
		t.Errorf("round 1 tools = %#v, want synthetic web search tool", capturedCalls[0].Tools)
	}
	if len(capturedCalls[1].Messages) != 3 || capturedCalls[1].Messages[2].Role != "tool" || capturedCalls[1].Messages[2].ToolCallID != "call_ws_1" {
		t.Errorf("round 2 messages = %#v, want assistant + tool message", capturedCalls[1].Messages)
	}
}

func TestHandleGeminiGoogleSearchLoopStreaming(t *testing.T) {
	fakeMCP := &fakeGitHubMCP{
		t:          t,
		tools:      []string{"web_search"},
		callResult: `{"content":[{"type":"text","text":"Result from Bing"}]}`,
	}
	round := 0
	handler := newTestProxyHandler(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/mcp/" {
			fakeMCP.ServeHTTP(w, r)
			return
		}
		round++
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if round == 1 {
			_, _ = fmt.Fprint(w, "data: {\"id\":\"c1\",\"model\":\"gemini-2.5-pro\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"__vekil_google_search\",\"arguments\":\"{\\\"query\\\":\\\"vekil\\\"}\"}}]},\"finish_reason\":null}]}\n\n")
			_, _ = fmt.Fprint(w, "data: {\"id\":\"c1\",\"model\":\"gemini-2.5-pro\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n")
			_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		_, _ = fmt.Fprint(w, "data: {\"id\":\"c2\",\"model\":\"gemini-2.5-pro\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Grounded stream reply.\"},\"finish_reason\":null}]}\n\n")
		_, _ = fmt.Fprint(w, "data: {\"id\":\"c2\",\"model\":\"gemini-2.5-pro\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	})

	reqBody := `{
		"contents": [{"role": "user", "parts": [{"text": "Search vekil"}]}],
		"tools": [{"google_search": {}}]
	}`
	req := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-2.5-pro:streamGenerateContent?alt=sse", strings.NewReader(reqBody))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	handler.HandleGeminiModels(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("StatusCode = %d, want 200: %s", resp.StatusCode, string(body))
	}
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		t.Errorf("Content-Type = %q, want text/event-stream", ct)
	}
	rawBody, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(rawBody), "Grounded stream reply.") || !strings.Contains(string(rawBody), `"webSearchQueries":["vekil"]`) {
		t.Errorf("stream body = %s, want grounded reply and webSearchQueries", string(rawBody))
	}
	if strings.Contains(string(rawBody), geminiSyntheticWebSearchToolName) {
		t.Errorf("stream body leaked synthetic tool name: %s", string(rawBody))
	}
}

func TestHandleGeminiGoogleSearchBoundedRounds(t *testing.T) {
	fakeMCP := &fakeGitHubMCP{
		t:          t,
		tools:      []string{"web_search"},
		callResult: `{"content":[{"type":"text","text":"search hit"}]}`,
	}
	rounds := 0
	var lastTools []models.OpenAITool
	handler := newTestProxyHandler(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/mcp/" {
			fakeMCP.ServeHTTP(w, r)
			return
		}
		rounds++
		body, _ := io.ReadAll(r.Body)
		var oaiReq models.OpenAIRequest
		_ = json.Unmarshal(body, &oaiReq)
		lastTools = oaiReq.Tools

		if len(oaiReq.Tools) == 0 {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(models.OpenAIResponse{
				ID:      "final",
				Object:  "chat.completion",
				Model:   "gemini-2.5-pro",
				Choices: []models.OpenAIChoice{{Index: 0, Message: models.OpenAIMessage{Role: "assistant", Content: json.RawMessage(`"Final answer after cap."`)}, FinishReason: strPtr("stop")}},
			})
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "data: {\"id\":\"r%d\",\"model\":\"gemini-2.5-pro\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"tool_calls\":[{\"index\":0,\"id\":\"call_%d\",\"type\":\"function\",\"function\":{\"name\":\"__vekil_google_search\",\"arguments\":\"{\\\"query\\\":\\\"q%d\\\"}\"}}]},\"finish_reason\":null}]}\n\n", rounds, rounds, rounds)
		_, _ = fmt.Fprintf(w, "data: {\"id\":\"r%d\",\"model\":\"gemini-2.5-pro\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n", rounds)
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	})

	reqBody := `{
		"contents": [{"role": "user", "parts": [{"text": "Keep searching"}]}],
		"tools": [{"googleSearch": {}}]
	}`
	req := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-2.5-pro:generateContent", strings.NewReader(reqBody))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	handler.HandleGeminiModels(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", w.Code, w.Body.String())
	}
	if rounds != geminiMaxWebSearchRounds+1 {
		t.Errorf("rounds = %d, want %d", rounds, geminiMaxWebSearchRounds+1)
	}
	if len(lastTools) != 0 {
		t.Errorf("final round tools = %#v, want empty (synthetic tool removed at cap)", lastTools)
	}
}

func TestHandleGeminiGoogleSearchUnsupportedWithoutCopilot(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("upstream should not be called when googleSearch is unavailable")
	}))
	defer upstream.Close()

	cfg := ProvidersConfig{
		Providers: []ProviderConfig{{
			ID:      "azure",
			Type:    "azure-openai",
			BaseURL: upstream.URL + "/openai/v1",
			APIKey:  "test-key",
			Models: []ProviderModelConfig{{
				PublicID:   "gemini-2.5-pro",
				Deployment: "gemini-2.5-pro",
				Endpoints:  []string{providerEndpointChatCompletions},
			}},
		}},
	}
	handler, err := NewProxyHandler(auth.NewTestAuthenticator("test-token"), logger.New(logger.LevelError), WithProvidersConfig(cfg))
	if err != nil {
		t.Fatalf("NewProxyHandler() error = %v", err)
	}

	reqBody := `{
		"contents": [{"role": "user", "parts": [{"text": "Search the web"}]}],
		"tools": [{"googleSearch": {}}]
	}`
	req := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-2.5-pro:generateContent", strings.NewReader(reqBody))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	handler.HandleGeminiModels(w, req)

	if w.Code != http.StatusNotImplemented {
		t.Fatalf("status = %d, want 501: %s", w.Code, w.Body.String())
	}
}

func TestHandleGeminiGoogleSearchRejectsReservedToolName(t *testing.T) {
	handler := newTestProxyHandler(t, func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("upstream should not be called when client declares reserved search tool name")
	})

	reqBody := `{
		"contents": [{"role": "user", "parts": [{"text": "Search"}]}],
		"tools": [
			{"googleSearch": {}},
			{"functionDeclarations": [{"name": "__vekil_google_search", "description": "colliding tool"}]}
		]
	}`
	req := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-2.5-pro:generateContent", strings.NewReader(reqBody))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	handler.HandleGeminiModels(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), geminiSyntheticWebSearchToolName) {
		t.Errorf("body = %s, want reserved tool name error", w.Body.String())
	}
}

func TestHandleGeminiGoogleSearchSummaryAccumulatesMultiRoundUsage(t *testing.T) {
	fakeMCP := &fakeGitHubMCP{
		t:          t,
		tools:      []string{"web_search"},
		callResult: `{"content":[{"type":"text","text":"search hit"}]}`,
	}
	round := 0
	handler := newTestProxyHandler(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/mcp/" {
			fakeMCP.ServeHTTP(w, r)
			return
		}
		round++
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if round == 1 {
			_, _ = fmt.Fprint(w, "data: {\"id\":\"c1\",\"model\":\"gemini-2.5-pro\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"__vekil_google_search\",\"arguments\":\"{\\\"query\\\":\\\"vekil\\\"}\"}}]},\"finish_reason\":null}]}\n\n")
			_, _ = fmt.Fprint(w, "data: {\"id\":\"c1\",\"model\":\"gemini-2.5-pro\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5,\"total_tokens\":15}}\n\n")
			_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		_, _ = fmt.Fprint(w, "data: {\"id\":\"c2\",\"model\":\"gemini-2.5-pro\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Grounded answer.\"},\"finish_reason\":null}]}\n\n")
		_, _ = fmt.Fprint(w, "data: {\"id\":\"c2\",\"model\":\"gemini-2.5-pro\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":25,\"completion_tokens\":8,\"total_tokens\":33}}\n\n")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	})

	reqBody := `{
		"contents": [{"role": "user", "parts": [{"text": "Search vekil"}]}],
		"tools": [{"googleSearch": {}}]
	}`
	req := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-2.5-pro:generateContent", strings.NewReader(reqBody))
	req.Header.Set("Content-Type", "application/json")
	ctx, summary := WithRequestSummary(req.Context())
	req = req.WithContext(ctx)
	w := httptest.NewRecorder()

	handler.HandleGeminiModels(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", w.Code, w.Body.String())
	}
	if summary.promptTokens == nil || *summary.promptTokens != 35 ||
		summary.completionTokens == nil || *summary.completionTokens != 13 ||
		summary.totalTokens == nil || *summary.totalTokens != 48 {
		t.Fatalf("request summary usage = (%v, %v, %v), want (35, 13, 48)", summary.promptTokens, summary.completionTokens, summary.totalTokens)
	}
}

func TestHandleGeminiGoogleSearchExplicitRouteMultiRound(t *testing.T) {
	fakeMCP := &fakeGitHubMCP{
		t:          t,
		tools:      []string{"web_search"},
		callResult: `{"content":[{"type":"text","text":"Copilot MCP result"}]}`,
	}
	var round int
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/mcp/" {
			fakeMCP.ServeHTTP(w, r)
			return
		}
		if r.URL.Path == "/models" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"data":[{"id":"gemini-2.5-pro","supported_endpoints":["/chat/completions"]}]}`)
			return
		}
		round++
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if round == 1 {
			_, _ = fmt.Fprint(w, "data: {\"id\":\"c1\",\"model\":\"gemini-2.5-pro\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"__vekil_google_search\",\"arguments\":\"{\\\"query\\\":\\\"explicit route\\\"}\"}}]},\"finish_reason\":null}]}\n\n")
			_, _ = fmt.Fprint(w, "data: {\"id\":\"c1\",\"model\":\"gemini-2.5-pro\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n")
			_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		_, _ = fmt.Fprint(w, "data: {\"id\":\"c2\",\"model\":\"gemini-2.5-pro\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Explicit route grounded answer.\"},\"finish_reason\":null}]}\n\n")
		_, _ = fmt.Fprint(w, "data: {\"id\":\"c2\",\"model\":\"gemini-2.5-pro\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer upstream.Close()

	cfg := ProvidersConfig{
		SchemaVersion: ProvidersConfigSchemaVersion2,
		StateBindings: &StateBindingsConfig{Mode: "memory"},
		Providers: []ProviderConfig{{
			ID:   "copilot",
			Type: "copilot",
		}},
		ModelRoutes: []ModelRouteConfig{{
			ID:        "gemini-route",
			PublicID:  "gemini-2.5-pro",
			Endpoints: []string{providerEndpointChatCompletions},
			Targets: []ModelRouteTargetConfig{{
				ID:            "primary",
				Provider:      "copilot",
				UpstreamModel: "gemini-2.5-pro",
			}},
		}},
	}
	authenticator := auth.NewTestAuthenticator("test-token")
	handler, err := NewProxyHandler(authenticator, logger.New(logger.LevelError), WithCopilotBaseURL(upstream.URL), WithProvidersConfig(cfg))
	if err != nil {
		t.Fatalf("NewProxyHandler() error = %v", err)
	}

	reqBody := `{
		"contents": [{"role": "user", "parts": [{"text": "Search via explicit route"}]}],
		"tools": [{"googleSearch": {}}]
	}`
	req := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-2.5-pro:generateContent", strings.NewReader(reqBody))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	handler.HandleGeminiModels(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", w.Code, w.Body.String())
	}
	if round != 2 {
		t.Fatalf("round = %d, want 2", round)
	}
	if !strings.Contains(w.Body.String(), "Explicit route grounded answer.") {
		t.Errorf("body = %s, want grounded answer", w.Body.String())
	}
}

func TestHandleGeminiGoogleSearchStreamingIncrementalDeltas(t *testing.T) {
	handler := newTestProxyHandler(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, "data: {\"id\":\"c1\",\"model\":\"gemini-2.5-pro\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Hello \"},\"finish_reason\":null}]}\n\n")
		_, _ = fmt.Fprint(w, "data: {\"id\":\"c1\",\"model\":\"gemini-2.5-pro\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"world!\"},\"finish_reason\":null}]}\n\n")
		_, _ = fmt.Fprint(w, "data: {\"id\":\"c1\",\"model\":\"gemini-2.5-pro\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":2,\"total_tokens\":7}}\n\n")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	})

	reqBody := `{
		"contents": [{"role": "user", "parts": [{"text": "Say hello"}]}],
		"tools": [{"googleSearch": {}}]
	}`
	req := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-2.5-pro:streamGenerateContent?alt=sse", strings.NewReader(reqBody))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	handler.HandleGeminiModels(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", w.Code, w.Body.String())
	}
	frames := strings.Split(strings.TrimSpace(w.Body.String()), "\n\n")
	if len(frames) < 3 {
		t.Fatalf("frames = %d, want incremental text frames + tail frame: %s", len(frames), w.Body.String())
	}
	if !strings.Contains(frames[0], `"text":"Hello "`) || !strings.Contains(frames[1], `"text":"world!"`) {
		t.Errorf("frames = %#v, want separate incremental text frames", frames)
	}
}

func TestHandleGeminiGoogleSearchMixedToolCallsContinueInsteadOfDropping(t *testing.T) {
	fakeMCP := &fakeGitHubMCP{
		t:          t,
		tools:      []string{"web_search"},
		callResult: `{"content":[{"type":"text","text":"search context"}]}`,
	}
	var round int
	var capturedReqs []models.OpenAIRequest
	handler := newTestProxyHandler(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/mcp/" {
			fakeMCP.ServeHTTP(w, r)
			return
		}
		round++
		body, _ := io.ReadAll(r.Body)
		var oaiReq models.OpenAIRequest
		_ = json.Unmarshal(body, &oaiReq)
		capturedReqs = append(capturedReqs, oaiReq)

		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if round == 1 {
			_, _ = fmt.Fprint(w, "data: {\"id\":\"c1\",\"model\":\"gemini-2.5-pro\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"tool_calls\":[{\"index\":0,\"id\":\"call_ws\",\"type\":\"function\",\"function\":{\"name\":\"__vekil_google_search\",\"arguments\":\"{\\\"query\\\":\\\"weather\\\"}\"}},{\"index\":1,\"id\":\"call_client\",\"type\":\"function\",\"function\":{\"name\":\"get_time\",\"arguments\":\"{}\"}}]},\"finish_reason\":null}]}\n\n")
			_, _ = fmt.Fprint(w, "data: {\"id\":\"c1\",\"model\":\"gemini-2.5-pro\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n")
			_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		_, _ = fmt.Fprint(w, "data: {\"id\":\"c2\",\"model\":\"gemini-2.5-pro\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"tool_calls\":[{\"index\":0,\"id\":\"call_client_2\",\"type\":\"function\",\"function\":{\"name\":\"get_time\",\"arguments\":\"{}\"}}]},\"finish_reason\":null}]}\n\n")
		_, _ = fmt.Fprint(w, "data: {\"id\":\"c2\",\"model\":\"gemini-2.5-pro\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	})

	reqBody := `{
		"contents": [{"role": "user", "parts": [{"text": "Check weather and time"}]}],
		"tools": [
			{"googleSearch": {}},
			{"functionDeclarations": [{"name": "get_time", "description": "Get time"}]}
		]
	}`
	req := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-2.5-pro:generateContent", strings.NewReader(reqBody))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	handler.HandleGeminiModels(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", w.Code, w.Body.String())
	}
	if round != 2 {
		t.Fatalf("round = %d, want 2", round)
	}
	if capturedReqs[0].ParallelToolCalls == nil || *capturedReqs[0].ParallelToolCalls {
		t.Errorf("round 1 parallel_tool_calls = %v, want false when mixing googleSearch and functionDeclarations", capturedReqs[0].ParallelToolCalls)
	}
	if len(capturedReqs[1].Messages) != 4 {
		t.Fatalf("round 2 messages = %d, want 4 (user, assistant, search tool result, deferred client tool result)", len(capturedReqs[1].Messages))
	}
	if !strings.Contains(w.Body.String(), `"name":"get_time"`) || !strings.Contains(w.Body.String(), `"webSearchQueries":["weather"]`) {
		t.Errorf("body = %s, want client functionCall and webSearchQueries", w.Body.String())
	}
}

func TestHandleGeminiGoogleSearchStreamingTextBeforeSearchRunsSearch(t *testing.T) {
	fakeMCP := &fakeGitHubMCP{
		t:          t,
		tools:      []string{"web_search"},
		callResult: `{"content":[{"type":"text","text":"Result from Bing"}]}`,
	}
	var mu sync.Mutex
	round := 0
	handler := newTestProxyHandler(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/mcp/" {
			fakeMCP.ServeHTTP(w, r)
			return
		}
		mu.Lock()
		round++
		current := round
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if current == 1 {
			_, _ = fmt.Fprint(w, "data: {\"id\":\"c1\",\"model\":\"gemini-2.5-pro\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"Let me search that. \"},\"finish_reason\":null}]}\n\n")
			_, _ = fmt.Fprint(w, "data: {\"id\":\"c1\",\"model\":\"gemini-2.5-pro\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"__vekil_google_search\",\"arguments\":\"{\\\"query\\\":\\\"vekil\\\"}\"}}]},\"finish_reason\":null}]}\n\n")
			_, _ = fmt.Fprint(w, "data: {\"id\":\"c1\",\"model\":\"gemini-2.5-pro\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n")
			_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		_, _ = fmt.Fprint(w, "data: {\"id\":\"c2\",\"model\":\"gemini-2.5-pro\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Grounded answer.\"},\"finish_reason\":null}]}\n\n")
		_, _ = fmt.Fprint(w, "data: {\"id\":\"c2\",\"model\":\"gemini-2.5-pro\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	})

	reqBody := `{
		"contents": [{"role": "user", "parts": [{"text": "Search vekil"}]}],
		"tools": [{"googleSearch": {}}]
	}`
	req := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-2.5-pro:streamGenerateContent?alt=sse", strings.NewReader(reqBody))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	handler.HandleGeminiModels(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", w.Code, w.Body.String())
	}
	mu.Lock()
	rounds := round
	mu.Unlock()
	if rounds != 2 {
		t.Fatalf("upstream chat rounds = %d, want 2 (search must run after streamed preamble)", rounds)
	}
	body := w.Body.String()
	if strings.Count(body, "Let me search that. ") != 1 || !strings.Contains(body, "Grounded answer.") {
		t.Fatalf("stream body = %s, want preamble once followed by grounded answer", body)
	}
	if !strings.Contains(body, `"webSearchQueries":["vekil"]`) {
		t.Fatalf("stream body = %s, want webSearchQueries", body)
	}
	if strings.Contains(body, geminiSyntheticWebSearchToolName) || strings.Contains(body, "functionCall") {
		t.Fatalf("stream body leaked synthetic search call: %s", body)
	}
	if got := strings.Count(body, `"finishReason"`); got != 1 {
		t.Fatalf("finishReason frames = %d, want 1: %s", got, body)
	}
}

func TestHandleGeminiGoogleSearchStreamingFailureKeepsCopilotUsage(t *testing.T) {
	handler := newTestProxyHandler(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, "data: {\"id\":\"c1\",\"model\":\"gemini-2.5-pro\",\"choices\":[],\"copilot_usage\":{\"total_nano_aiu\":27,\"compute_units\":2}}\n\n")
	})

	reqBody := `{
		"contents": [{"role": "user", "parts": [{"text": "Search vekil"}]}],
		"tools": [{"googleSearch": {}}]
	}`
	req := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-2.5-pro:streamGenerateContent?alt=sse", strings.NewReader(reqBody))
	req.Header.Set("Content-Type", "application/json")
	ctx, summary := WithRequestSummary(req.Context())
	req = req.WithContext(ctx)
	w := httptest.NewRecorder()

	handler.HandleGeminiModels(w, req)

	if w.Code == http.StatusOK && !strings.Contains(w.Body.String(), `"error"`) {
		t.Fatalf("status = %d body = %s, want a failure for a stream without [DONE]", w.Code, w.Body.String())
	}
	if summary.copilotUsage.TotalNanoAIU != 27 || summary.copilotUsage.ComputeUnits != 2 {
		t.Fatalf("copilot usage = %#v, want reported accounting kept on failure", summary.copilotUsage)
	}
}

func TestAccumulateOpenAIUsageSumsNestedDetails(t *testing.T) {
	first := &models.OpenAIUsage{
		PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15,
		PromptTokensDetails:     &models.OpenAIPromptTokensDetails{CachedTokens: 4},
		CompletionTokensDetails: &models.OpenAICompletionTokensDetails{ReasoningTokens: 2},
	}
	second := &models.OpenAIUsage{
		PromptTokens: 20, CompletionTokens: 7, TotalTokens: 27,
		PromptTokensDetails:     &models.OpenAIPromptTokensDetails{CachedTokens: 6},
		CompletionTokensDetails: &models.OpenAICompletionTokensDetails{ReasoningTokens: 3},
	}

	total := accumulateOpenAIUsage(accumulateOpenAIUsage(nil, first), second)

	if total.PromptTokens != 30 || total.CompletionTokens != 12 || total.TotalTokens != 42 {
		t.Fatalf("totals = %+v, want 30/12/42", total)
	}
	if total.PromptTokensDetails == nil || total.PromptTokensDetails.CachedTokens != 10 {
		t.Fatalf("cached tokens = %+v, want 10", total.PromptTokensDetails)
	}
	if total.CompletionTokensDetails == nil || total.CompletionTokensDetails.ReasoningTokens != 5 {
		t.Fatalf("reasoning tokens = %+v, want 5", total.CompletionTokensDetails)
	}
	if first.PromptTokensDetails.CachedTokens != 4 || first.CompletionTokensDetails.ReasoningTokens != 2 ||
		second.PromptTokensDetails.CachedTokens != 6 || second.CompletionTokensDetails.ReasoningTokens != 3 {
		t.Fatalf("inputs were modified: first=%+v second=%+v", first, second)
	}
	onlySecond := accumulateOpenAIUsage(&models.OpenAIUsage{PromptTokens: 1}, second)
	if onlySecond.PromptTokensDetails == second.PromptTokensDetails || onlySecond.PromptTokensDetails.CachedTokens != 6 {
		t.Fatalf("details = %+v, want a fresh copy of the later round's details", onlySecond.PromptTokensDetails)
	}
}

func TestNormalizeGeminiGoogleSearchRoundErrorMapsLifecycleShutdown(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	if got := normalizeGeminiGoogleSearchRoundError(ctx, context.Canceled); got != context.Canceled {
		t.Fatalf("live context error = %v, want unchanged", got)
	}
	cancel(errProxyLifecycleShutdown)
	if got := normalizeGeminiGoogleSearchRoundError(ctx, context.Canceled); !errors.Is(got, errProxyLifecycleShutdown) {
		t.Fatalf("shutdown error = %v, want errProxyLifecycleShutdown", got)
	}
	other := errors.New("boom")
	if got := normalizeGeminiGoogleSearchRoundError(ctx, other); got != other {
		t.Fatalf("unrelated error = %v, want unchanged", got)
	}

	clientCtx, clientCancel := context.WithCancel(context.Background())
	clientCancel()
	if got := normalizeGeminiGoogleSearchRoundError(clientCtx, context.Canceled); errors.Is(got, errProxyLifecycleShutdown) {
		t.Fatalf("client cancellation = %v, must not be treated as shutdown", got)
	}
}

func TestHandleGeminiGoogleSearchStreamingContinuationFailureUsesSSEError(t *testing.T) {
	fakeMCP := &fakeGitHubMCP{
		t:          t,
		tools:      []string{"web_search"},
		callResult: `{"content":[{"type":"text","text":"Result from Bing"}]}`,
	}
	var mu sync.Mutex
	round := 0
	handler := newTestProxyHandler(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/mcp/" {
			fakeMCP.ServeHTTP(w, r)
			return
		}
		mu.Lock()
		round++
		current := round
		mu.Unlock()
		if current > 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprint(w, `{"error":{"message":"continuation rejected","type":"invalid_request_error"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, "data: {\"id\":\"c1\",\"model\":\"gemini-2.5-pro\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"Let me search that. \"},\"finish_reason\":null}]}\n\n")
		_, _ = fmt.Fprint(w, "data: {\"id\":\"c1\",\"model\":\"gemini-2.5-pro\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"__vekil_google_search\",\"arguments\":\"{\\\"query\\\":\\\"vekil\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\n")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	})

	reqBody := `{
		"contents": [{"role": "user", "parts": [{"text": "Search vekil"}]}],
		"tools": [{"googleSearch": {}}]
	}`
	req := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-2.5-pro:streamGenerateContent?alt=sse", strings.NewReader(reqBody))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	handler.HandleGeminiModels(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want committed 200: %s", w.Code, w.Body.String())
	}
	frames := parseGeminiSSEFrames(w.Body.String())
	if len(frames) != 2 || !strings.Contains(frames[0], "Let me search that. ") {
		t.Fatalf("frames = %#v, want preamble then error frame\nraw:\n%s", frames, w.Body.String())
	}
	var errResp models.GeminiErrorResponse
	if err := json.Unmarshal([]byte(frames[1]), &errResp); err != nil {
		t.Fatalf("unmarshal error frame: %v", err)
	}
	if errResp.Error.Code != http.StatusBadRequest || !strings.Contains(errResp.Error.Message, "continuation rejected") {
		t.Fatalf("error frame = %#v, want 400 continuation rejected", errResp.Error)
	}
}

func TestHandleGeminiGoogleSearchStreamingExhaustedRoundsKeepClientCallsAfterPreamble(t *testing.T) {
	fakeMCP := &fakeGitHubMCP{
		t:          t,
		tools:      []string{"web_search"},
		callResult: `{"content":[{"type":"text","text":"Result from Bing"}]}`,
	}
	var mu sync.Mutex
	round := 0
	searchCall := "data: {\"id\":\"c\",\"model\":\"gemini-2.5-pro\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":%d,\"id\":\"call_s%d\",\"type\":\"function\",\"function\":{\"name\":\"__vekil_google_search\",\"arguments\":\"{\\\"query\\\":\\\"vekil\\\"}\"}}]},\"finish_reason\":null}]}\n\n"
	handler := newTestProxyHandler(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/mcp/" {
			fakeMCP.ServeHTTP(w, r)
			return
		}
		mu.Lock()
		round++
		current := round
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if current == 1 {
			_, _ = fmt.Fprint(w, "data: {\"id\":\"c\",\"model\":\"gemini-2.5-pro\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"Let me search that. \"},\"finish_reason\":null}]}\n\n")
		}
		if current == geminiMaxWebSearchRounds+1 {
			_, _ = fmt.Fprint(w, "data: {\"id\":\"c\",\"model\":\"gemini-2.5-pro\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_lookup\",\"type\":\"function\",\"function\":{\"name\":\"lookup\",\"arguments\":\"{\\\"id\\\":\\\"42\\\"}\"}}]},\"finish_reason\":null}]}\n\n")
			_, _ = fmt.Fprintf(w, searchCall, 1, current)
		} else {
			_, _ = fmt.Fprintf(w, searchCall, 0, current)
		}
		_, _ = fmt.Fprint(w, "data: {\"id\":\"c\",\"model\":\"gemini-2.5-pro\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	})

	reqBody := `{
		"contents": [{"role": "user", "parts": [{"text": "Search vekil"}]}],
		"tools": [{"googleSearch": {}}, {"functionDeclarations": [{"name": "lookup", "parameters": {"type": "object", "properties": {"id": {"type": "string"}}}}]}]
	}`
	req := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-2.5-pro:streamGenerateContent?alt=sse", strings.NewReader(reqBody))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	handler.HandleGeminiModels(w, req)

	mu.Lock()
	rounds := round
	mu.Unlock()
	if rounds != geminiMaxWebSearchRounds+1 {
		t.Fatalf("upstream chat rounds = %d, want %d", rounds, geminiMaxWebSearchRounds+1)
	}
	body := w.Body.String()
	if strings.Count(body, "Let me search that. ") != 1 {
		t.Fatalf("stream body = %s, want preamble exactly once", body)
	}
	if !strings.Contains(body, `"name":"lookup"`) || strings.Count(body, `"functionCall"`) != 1 {
		t.Fatalf("stream body = %s, want exactly the client lookup functionCall", body)
	}
	if strings.Contains(body, geminiSyntheticWebSearchToolName) {
		t.Fatalf("stream body leaked synthetic search call: %s", body)
	}
}

func TestHandleGeminiGoogleSearchSumsCopilotBillingAcrossRounds(t *testing.T) {
	fakeMCP := &fakeGitHubMCP{
		t:          t,
		tools:      []string{"web_search"},
		callResult: `{"content":[{"type":"text","text":"search hit"}]}`,
	}
	round := 0
	handler := newTestProxyHandler(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/mcp/" {
			fakeMCP.ServeHTTP(w, r)
			return
		}
		round++
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if round == 1 {
			_, _ = fmt.Fprint(w, "data: {\"id\":\"c1\",\"model\":\"gemini-2.5-pro\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"__vekil_google_search\",\"arguments\":\"{\\\"query\\\":\\\"vekil\\\"}\"}}]},\"finish_reason\":null}]}\n\n")
			_, _ = fmt.Fprint(w, "data: {\"id\":\"c1\",\"model\":\"gemini-2.5-pro\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}],\"copilot_usage\":{\"total_nano_aiu\":27,\"compute_units\":3}}\n\n")
			_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		_, _ = fmt.Fprint(w, "data: {\"id\":\"c2\",\"model\":\"gemini-2.5-pro\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Grounded.\"},\"finish_reason\":null}]}\n\n")
		_, _ = fmt.Fprint(w, "data: {\"id\":\"c2\",\"model\":\"gemini-2.5-pro\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"copilot_usage\":{\"total_nano_aiu\":27,\"compute_units\":4}}\n\n")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	})

	reqBody := `{
		"contents": [{"role": "user", "parts": [{"text": "Search vekil"}]}],
		"tools": [{"googleSearch": {}}]
	}`
	req := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-2.5-pro:streamGenerateContent?alt=sse", strings.NewReader(reqBody))
	req.Header.Set("Content-Type", "application/json")
	ctx, summary := WithRequestSummary(req.Context())
	req = req.WithContext(ctx)
	w := httptest.NewRecorder()

	handler.HandleGeminiModels(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", w.Code, w.Body.String())
	}
	if summary.copilotUsage.TotalNanoAIU != 54 || summary.copilotUsage.ComputeUnits != 7 {
		t.Fatalf("copilotUsage = %+v, want {TotalNanoAIU:54 ComputeUnits:7}", summary.copilotUsage)
	}
}

func TestHandleGeminiGoogleSearchStreamingFlushesBufferedTextAfterClientToolCall(t *testing.T) {
	handler := newTestProxyHandler(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, "data: {\"id\":\"c1\",\"model\":\"gemini-2.5-pro\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"Preamble. \"},\"finish_reason\":null}]}\n\n")
		_, _ = fmt.Fprint(w, "data: {\"id\":\"c1\",\"model\":\"gemini-2.5-pro\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_lookup\",\"type\":\"function\",\"function\":{\"name\":\"lookup\",\"arguments\":\"{\\\"id\\\":\\\"1\\\"}\"}}]},\"finish_reason\":null}]}\n\n")
		_, _ = fmt.Fprint(w, "data: {\"id\":\"c1\",\"model\":\"gemini-2.5-pro\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Trailing note.\"},\"finish_reason\":null}]}\n\n")
		_, _ = fmt.Fprint(w, "data: {\"id\":\"c1\",\"model\":\"gemini-2.5-pro\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	})

	reqBody := `{
		"contents": [{"role": "user", "parts": [{"text": "Lookup 1"}]}],
		"tools": [{"googleSearch": {}}, {"functionDeclarations": [{"name": "lookup", "parameters": {"type": "object", "properties": {"id": {"type": "string"}}}}]}]
	}`
	req := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-2.5-pro:streamGenerateContent?alt=sse", strings.NewReader(reqBody))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	handler.HandleGeminiModels(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	if !strings.Contains(body, "Preamble. ") || !strings.Contains(body, "Trailing note.") || !strings.Contains(body, `"name":"lookup"`) {
		t.Fatalf("stream body = %s, want preamble, trailing note, and lookup functionCall", body)
	}
}

func TestGeminiGoogleSearchClientStreamSyncsReplayAssistantContent(t *testing.T) {
	store := newResponsesChatReplayStore()
	route := responsesChatReplayRoute{ProviderID: "copilot", PublicModel: "gpt-5", UpstreamModel: "gpt-5"}
	outputItem := json.RawMessage(`{"type":"function_call","call_id":"call_upstream","name":"lookup","arguments":"{\"id\":\"1\"}"}`)
	published, err := store.Publish(responsesChatReplayPublishRequest{
		Route:            route,
		AssistantContent: json.RawMessage(`"After search."`),
		OutputItems:      []json.RawMessage{outputItem},
		Calls: []responsesChatReplayPublishCall{{
			UpstreamCallID:   "call_upstream",
			Name:             "lookup",
			VisibleArguments: `{"id":"1"}`,
			OutputItemIndex:  0,
		}},
	})
	if err != nil {
		t.Fatalf("Publish() error = %v", err)
	}

	w := httptest.NewRecorder()
	clientStream := newGeminiGoogleSearchClientStream(w, true)
	clientStream.state = newGeminiStreamState(clientStream.tracked)
	if !clientStream.emitText("Let me search. ") || !clientStream.emitText("After search.") {
		t.Fatal("emitText() returned false")
	}
	if err := clientStream.syncReplayAssistantContent(store, []models.OpenAIToolCall{{
		ID:       published.Projection.Calls[0].ID,
		Type:     "function",
		Function: models.OpenAIFunctionCall{Name: "lookup", Arguments: `{"id":"1"}`},
	}}); err != nil {
		t.Fatalf("syncReplayAssistantContent() error = %v", err)
	}

	resolved, err := store.Resolve(route, responsesChatReplayAssistantProjection{
		Content: json.RawMessage(`"Let me search. After search."`),
		Calls:   published.Projection.Calls,
	})
	if err != nil {
		t.Fatalf("Resolve() error = %v", err)
	}
	if resolved.ProjectionMatch != responsesChatReplayProjectionVisible {
		t.Fatalf("ProjectionMatch = %v, want visible", resolved.ProjectionMatch)
	}
}

func TestGeminiGoogleSearchClientStreamSyncReplayReturnsErrorOnLimitExceeded(t *testing.T) {
	store := newResponsesChatReplayStoreWithOptions(responsesChatReplayStoreOptions{
		MaxGroupBytes: 256,
		MaxTotalBytes: 512,
	})
	route := responsesChatReplayRoute{ProviderID: "copilot", PublicModel: "gpt-5", UpstreamModel: "gpt-5"}
	outputItem := json.RawMessage(`{"type":"function_call","call_id":"call_upstream","name":"lookup","arguments":"{\"id\":\"1\"}"}`)
	published, err := store.Publish(responsesChatReplayPublishRequest{
		Route:            route,
		AssistantContent: json.RawMessage(`"ok"`),
		OutputItems:      []json.RawMessage{outputItem},
		Calls: []responsesChatReplayPublishCall{{
			UpstreamCallID:   "call_upstream",
			Name:             "lookup",
			VisibleArguments: `{"id":"1"}`,
			OutputItemIndex:  0,
		}},
	})
	if err != nil {
		t.Fatalf("Publish() error = %v", err)
	}

	w := httptest.NewRecorder()
	clientStream := newGeminiGoogleSearchClientStream(w, true)
	clientStream.state = newGeminiStreamState(clientStream.tracked)
	if !clientStream.emitText(strings.Repeat("x", 300)) {
		t.Fatal("emitText() returned false")
	}

	err = clientStream.syncReplayAssistantContent(store, []models.OpenAIToolCall{{
		ID:       published.Projection.Calls[0].ID,
		Type:     "function",
		Function: models.OpenAIFunctionCall{Name: "lookup", Arguments: `{"id":"1"}`},
	}})
	if err == nil {
		t.Fatal("syncReplayAssistantContent() = nil, want error when group byte limit exceeded")
	}
}
