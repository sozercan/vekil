package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sozercan/vekil/models"
)

func TestHandleGeminiListAndGetModels(t *testing.T) {
	handler := newTestProxyHandler(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/models" {
			t.Fatalf("unexpected upstream path %q", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"gemini-2.5-pro","name":"Gemini 2.5 Pro"},{"id":"gpt-5.4","name":"GPT-5.4"}]}`))
	})

	listReq := httptest.NewRequest(http.MethodGet, "/v1beta/models", nil)
	listW := httptest.NewRecorder()
	handler.HandleGeminiListModels(listW, listReq)

	if listW.Code != http.StatusOK {
		t.Fatalf("list status = %d, want 200: %s", listW.Code, listW.Body.String())
	}
	var listResp models.GeminiModelListResponse
	if err := json.Unmarshal(listW.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("decode list response: %v", err)
	}
	if len(listResp.Models) != 2 {
		t.Fatalf("len(Models) = %d, want 2", len(listResp.Models))
	}
	if listResp.Models[0].Name != "models/gemini-2.5-pro" || listResp.Models[0].DisplayName != "Gemini 2.5 Pro" {
		t.Errorf("Models[0] = %#v", listResp.Models[0])
	}
	if len(listResp.Models[0].SupportedGenerationMethods) != 3 {
		t.Errorf("SupportedGenerationMethods = %v", listResp.Models[0].SupportedGenerationMethods)
	}

	getReq := httptest.NewRequest(http.MethodGet, "/v1beta/models/gemini-2.5-pro", nil)
	getW := httptest.NewRecorder()
	handler.HandleGeminiGetModel(getW, getReq)
	if getW.Code != http.StatusOK {
		t.Fatalf("get status = %d, want 200: %s", getW.Code, getW.Body.String())
	}
	var gotModel models.GeminiModel
	if err := json.Unmarshal(getW.Body.Bytes(), &gotModel); err != nil {
		t.Fatalf("decode get response: %v", err)
	}
	if gotModel.Name != "models/gemini-2.5-pro" {
		t.Errorf("Name = %q, want models/gemini-2.5-pro", gotModel.Name)
	}

	missingReq := httptest.NewRequest(http.MethodGet, "/v1beta/models/no-such-model", nil)
	missingW := httptest.NewRecorder()
	handler.HandleGeminiGetModel(missingW, missingReq)
	if missingW.Code != http.StatusNotFound {
		t.Fatalf("missing status = %d, want 404: %s", missingW.Code, missingW.Body.String())
	}
}

func TestTranslateOpenAIToGeminiReasoningAndExtendedUsage(t *testing.T) {
	oaiResp := &models.OpenAIResponse{
		ID:    "chatcmpl-reason",
		Model: "gemini-2.5-pro",
		Choices: []models.OpenAIChoice{{
			Index: 0,
			Message: models.OpenAIMessage{
				Role:             "assistant",
				ReasoningContent: json.RawMessage(`"Step 1: check inputs"`),
				Content:          json.RawMessage(`"Final answer"`),
			},
			FinishReason: strPtr("stop"),
		}},
		Usage: &models.OpenAIUsage{
			PromptTokens:            100,
			CompletionTokens:        40,
			TotalTokens:             140,
			PromptTokensDetails:     &models.OpenAIPromptTokensDetails{CachedTokens: 60},
			CompletionTokensDetails: &models.OpenAICompletionTokensDetails{ReasoningTokens: 25},
		},
	}

	got := TranslateOpenAIToGemini(oaiResp)
	if len(got.Candidates) != 1 || got.Candidates[0].Content == nil || len(got.Candidates[0].Content.Parts) != 2 {
		t.Fatalf("unexpected candidates: %#v", got.Candidates)
	}
	p0 := got.Candidates[0].Content.Parts[0]
	if p0.Thought == nil || !*p0.Thought || derefString(p0.Text) != "Step 1: check inputs" {
		t.Errorf("parts[0] = %#v, want thought part", p0)
	}
	p1 := got.Candidates[0].Content.Parts[1]
	if p1.Thought != nil || derefString(p1.Text) != "Final answer" {
		t.Errorf("parts[1] = %#v, want text part", p1)
	}
	if got.UsageMetadata == nil ||
		got.UsageMetadata.PromptTokenCount != 100 ||
		got.UsageMetadata.CandidatesTokenCount != 15 ||
		got.UsageMetadata.TotalTokenCount != 140 ||
		got.UsageMetadata.CachedContentTokenCount != 60 ||
		got.UsageMetadata.ThoughtsTokenCount != 25 {
		t.Errorf("UsageMetadata = %#v, want prompt=100 candidates=15 total=140 cached=60 thoughts=25", got.UsageMetadata)
	}
}

func TestBuildGeminiUsageMetadataClampsCandidatesTokenCountAtZero(t *testing.T) {
	got := buildGeminiUsageMetadata(&models.OpenAIUsage{
		PromptTokens:     10,
		CompletionTokens: 5,
		TotalTokens:      15,
		ReasoningTokens:  12,
	})
	if got.CandidatesTokenCount != 0 || got.ThoughtsTokenCount != 12 || got.TotalTokenCount != 15 {
		t.Fatalf("buildGeminiUsageMetadata() = %#v, want candidates=0 thoughts=12 total=15", got)
	}
}

func TestHandleGeminiGenerateContentForceStreamPreservesThoughtParts(t *testing.T) {
	handler := newTestProxyHandler(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			t.Fatalf("unexpected upstream path %q", r.URL.Path)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, strings.Join([]string{
			`data: {"id":"c1","model":"gemini-2.5-pro","choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"Plan tool call"},"finish_reason":null}]}`,
			`data: {"id":"c1","model":"gemini-2.5-pro","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{\"q\":\"go\"}"}}]},"finish_reason":"tool_calls"}]}`,
			`data: {"id":"c1","model":"gemini-2.5-pro","choices":[],"usage":{"prompt_tokens":20,"completion_tokens":30,"total_tokens":50,"completion_tokens_details":{"reasoning_tokens":18}}}`,
			`data: [DONE]`,
			``,
		}, "\n\n"))
	})

	reqBody := `{"contents":[{"role":"user","parts":[{"text":"lookup go"}]}],"tools":[{"functionDeclarations":[{"name":"lookup","parameters":{"type":"object","properties":{"q":{"type":"string"}}}}]}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-2.5-pro:generateContent", strings.NewReader(reqBody))
	w := httptest.NewRecorder()
	handler.HandleGeminiModels(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", w.Code, w.Body.String())
	}
	var resp models.GeminiGenerateContentResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(resp.Candidates) != 1 || resp.Candidates[0].Content == nil || len(resp.Candidates[0].Content.Parts) != 2 {
		t.Fatalf("unexpected candidates: %#v", resp.Candidates)
	}
	p0 := resp.Candidates[0].Content.Parts[0]
	if p0.Thought == nil || !*p0.Thought || derefString(p0.Text) != "Plan tool call" {
		t.Errorf("parts[0] = %#v, want thought part", p0)
	}
	p1 := resp.Candidates[0].Content.Parts[1]
	if p1.FunctionCall == nil || p1.FunctionCall.Name != "lookup" {
		t.Errorf("parts[1] = %#v, want functionCall lookup", p1)
	}
	if resp.UsageMetadata == nil || resp.UsageMetadata.CandidatesTokenCount != 12 || resp.UsageMetadata.ThoughtsTokenCount != 18 || resp.UsageMetadata.TotalTokenCount != 50 {
		t.Errorf("UsageMetadata = %#v, want candidates=12 thoughts=18 total=50", resp.UsageMetadata)
	}
}

func TestHandleGeminiListModelsFiltersUnsupportedEntries(t *testing.T) {
	handler := newTestProxyHandler(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/models" {
			t.Fatalf("unexpected upstream path %q", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"gemini-2.5-pro","name":"Gemini 2.5 Pro","supported_endpoints":["/chat/completions"]},{"id":"gpt-5.4","name":"GPT-5.4","supported_endpoints":["/responses"]},{"id":"claude-messages-only","name":"Claude Messages Only","supported_endpoints":["/v1/messages"]}]}`))
	})

	req := httptest.NewRequest(http.MethodGet, "/v1beta/models", nil)
	w := httptest.NewRecorder()
	handler.HandleGeminiListModels(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", w.Code, w.Body.String())
	}
	var resp models.GeminiModelListResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode list response: %v", err)
	}
	if len(resp.Models) != 2 {
		t.Fatalf("len(Models) = %d, want 2: %#v", len(resp.Models), resp.Models)
	}
	if resp.Models[0].Name != "models/gemini-2.5-pro" || resp.Models[1].Name != "models/gpt-5.4" {
		t.Fatalf("Models = %#v, want gemini-2.5-pro and gpt-5.4", resp.Models)
	}

	missingReq := httptest.NewRequest(http.MethodGet, "/v1beta/models/claude-messages-only", nil)
	missingW := httptest.NewRecorder()
	handler.HandleGeminiGetModel(missingW, missingReq)
	if missingW.Code != http.StatusNotFound {
		t.Fatalf("messages-only get status = %d, want 404: %s", missingW.Code, missingW.Body.String())
	}
}

func TestStreamOpenAIToGeminiEmitsThoughtPartsAndExtendedUsage(t *testing.T) {
	streamBody := strings.Join([]string{
		`data: {"id":"c1","model":"gemini-2.5-pro","choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"Thinking..."},"finish_reason":null}]}`,
		`data: {"id":"c1","model":"gemini-2.5-pro","choices":[{"index":0,"delta":{"content":"Done."},"finish_reason":"stop"}]}`,
		`data: {"id":"c1","model":"gemini-2.5-pro","choices":[],"usage":{"prompt_tokens":50,"completion_tokens":20,"total_tokens":70,"prompt_tokens_details":{"cached_tokens":30},"completion_tokens_details":{"reasoning_tokens":12}}}`,
		`data: [DONE]`,
		``,
	}, "\n\n")

	w := httptest.NewRecorder()
	StreamOpenAIToGemini(w, io.NopCloser(strings.NewReader(streamBody)))

	out := w.Body.String()
	if !strings.Contains(out, `"thought":true`) || !strings.Contains(out, `"text":"Thinking..."`) {
		t.Errorf("stream output missing thought frame: %s", out)
	}
	if !strings.Contains(out, `"text":"Done."`) {
		t.Errorf("stream output missing text frame: %s", out)
	}
	if !strings.Contains(out, `"cachedContentTokenCount":30`) || !strings.Contains(out, `"thoughtsTokenCount":12`) || !strings.Contains(out, `"candidatesTokenCount":8`) {
		t.Errorf("stream output missing extended usage metadata: %s", out)
	}
}

func TestGeminiThinkingConfigBudgetAndLevelMapping(t *testing.T) {
	cases := []struct {
		name   string
		config string
		want   string
	}{
		{name: "level overrides budget", config: `{"thinkingLevel":"HIGH","thinkingBudget":512}`, want: "high"},
		{name: "minimal level", config: `{"thinkingLevel":"MINIMAL"}`, want: "low"},
		{name: "low budget", config: `{"thinkingBudget":1024}`, want: "low"},
		{name: "medium budget", config: `{"thinkingBudget":8192}`, want: "medium"},
		{name: "high budget", config: `{"thinkingBudget":24576}`, want: "high"},
		{name: "zero budget omitted", config: `{"thinkingBudget":0}`, want: ""},
		{name: "dynamic negative budget omitted", config: `{"thinkingBudget":-1}`, want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := &models.GeminiGenerateContentRequest{
				Contents: []models.GeminiContent{{Role: "user", Parts: []models.GeminiPart{{Text: stringPtr("hi")}}}},
				GenerationConfig: &models.GeminiGenerationConfig{
					ThinkingConfig: json.RawMessage(tc.config),
				},
			}
			got, err := TranslateGeminiToOpenAI(req, "gemini-2.5-pro", false)
			if err != nil {
				t.Fatalf("TranslateGeminiToOpenAI() error = %v", err)
			}
			if got.ReasoningEffort != tc.want {
				t.Errorf("ReasoningEffort = %q, want %q", got.ReasoningEffort, tc.want)
			}
		})
	}
}

func TestGeminiSSEKeepAliveWritesBlankFrames(t *testing.T) {
	w := httptest.NewRecorder()
	kw := startGeminiSSEKeepAlive(w, 15*time.Millisecond)
	time.Sleep(55 * time.Millisecond)
	kw.Close()

	got := w.Body.String()
	if !strings.Contains(got, "\n\n") {
		t.Fatalf("keepalive body = %q, want blank SSE frame", got)
	}
	if strings.Contains(got, ":") {
		t.Fatalf("keepalive body = %q, must not contain SSE comment lines", got)
	}
}

type failingKeepAliveResponseWriter struct {
	header http.Header
}

func (w *failingKeepAliveResponseWriter) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}

func (w *failingKeepAliveResponseWriter) WriteHeader(int) {}

func (w *failingKeepAliveResponseWriter) Write([]byte) (int, error) {
	return 0, io.ErrClosedPipe
}

func TestGeminiSSEKeepAliveWriteFailureInvokesCallback(t *testing.T) {
	failed := make(chan struct{}, 1)
	kw := startGeminiSSEKeepAliveWithFailureCallback(&failingKeepAliveResponseWriter{}, 10*time.Millisecond, func() {
		select {
		case failed <- struct{}{}:
		default:
		}
	})
	defer kw.Close()

	select {
	case <-failed:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for keepalive write failure callback")
	}
	if !kw.Failed() {
		t.Fatal("Failed() = false, want true")
	}
}

func TestAddChatStreamChunkForToolCaptureDropsReasoningFields(t *testing.T) {
	agg := newOpenAIResponseAggregator()
	addChatStreamChunkForToolCapture(agg, models.OpenAIStreamChunk{
		ID:    "c1",
		Model: "gemini-2.5-pro",
		Choices: []models.OpenAIStreamChoice{{
			Index: 0,
			Delta: models.OpenAIMessage{
				Role:             "assistant",
				ReasoningContent: json.RawMessage(`"internal thought"`),
				ReasoningText:    json.RawMessage(`"alt thought"`),
				Content:          json.RawMessage(`"visible text"`),
				ToolCalls: []models.OpenAIToolCall{{
					ID:   "call_1",
					Type: "function",
					Function: models.OpenAIFunctionCall{
						Name:      "lookup",
						Arguments: `{"q":"go"}`,
					},
				}},
			},
		}},
	})
	resp := agg.buildResponse()
	if len(resp.Choices) != 1 {
		t.Fatalf("len(Choices) = %d, want 1", len(resp.Choices))
	}
	msg := resp.Choices[0].Message
	if len(msg.ReasoningContent) != 0 || len(msg.ReasoningText) != 0 || len(msg.Content) != 0 {
		t.Fatalf("tool-capture message retained text/reasoning: %#v", msg)
	}
	if len(msg.ToolCalls) != 1 || msg.ToolCalls[0].Function.Name != "lookup" {
		t.Fatalf("ToolCalls = %#v, want lookup", msg.ToolCalls)
	}
}

const geminiLookupRequest = `{"contents":[{"role":"user","parts":[{"text":"lookup"}]}],"tools":[{"functionDeclarations":[{"name":"lookup","parameters":{"type":"OBJECT","properties":{"id":{"type":"INTEGER"}}}}]}]}`

func TestGeminiInterruptedToolCalls(t *testing.T) {
	for _, tc := range []struct{ reason, want string }{
		{"length", "MAX_TOKENS"},
		{"content_filter", "SAFETY"},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.Copy(w, buildSSEStream(
					`{"choices":[{"index":0,"delta":{"content":"prefix"}}]}`,
					`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"complete","type":"function","function":{"name":"lookup","arguments":"{\"id\":3}"}}]}}]}`,
					`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"partial","type":"function","function":{"name":"lookup","arguments":"{\"id\":"}},{"index":2,"id":"empty","type":"function","function":{"name":"lookup","arguments":""}}]}}]}`,
					`{"choices":[{"index":0,"delta":{},"finish_reason":"`+tc.reason+`"}]}`,
					`{"choices":[],"usage":{"prompt_tokens":2,"completion_tokens":6,"total_tokens":8}}`,
					"[DONE]",
				))
			}))
			defer upstream.Close()
			h := newChatExecutionTestHandler(t, upstream.URL, []string{providerEndpointChatCompletions})
			for _, action := range []string{"generateContent", "streamGenerateContent"} {
				w := httptest.NewRecorder()
				h.HandleGeminiModels(w, httptest.NewRequest(http.MethodPost, "/v1beta/models/gpt-public:"+action, strings.NewReader(geminiLookupRequest)))
				got := w.Body.String()
				if w.Code != http.StatusOK || strings.Contains(got, `"error"`) || !strings.Contains(got, `"finishReason":"`+tc.want+`"`) || !strings.Contains(got, `"totalTokenCount":8`) {
					t.Errorf("%s lost finish or usage: %d %s", action, w.Code, got)
				}
				if !strings.Contains(got, `"text":"prefix"`) || strings.Count(got, `"functionCall"`) != 1 || !strings.Contains(got, `"id":"complete"`) || !strings.Contains(got, `"args":{"id":3}`) {
					t.Errorf("%s should keep only the text and complete call: %s", action, got)
				}
			}
		})
	}
}

func TestGeminiToolArgumentIntegrity(t *testing.T) {
	const exact = `{"id":9007199254740993}`
	if args, err := normalizeGeminiArguments(json.RawMessage(exact)); err != nil || args != exact {
		t.Fatalf("translated request arguments = %q, %v", args, err)
	}
	for _, tc := range []struct{ name, args, reason string }{
		{"lookup", exact, "tool_calls"}, {"lookup", `{"id":`, "tool_calls"}, {"lookup", `{}{}`, "tool_calls"},
		{"lookup", `[]`, "tool_calls"}, {"lookup", "null", "tool_calls"}, {"lookup", ` [1,`, "length"},
		{"lookup", "{}\u00a0", "tool_calls"}, {"lookup", "\u00a0{}", "content_filter"},
		{"lookup", `{"id":`, "stop"}, {"", `{"id":`, "tool_calls"}, {" ", `{}`, "tool_calls"},
	} {
		t.Run(tc.reason+"/"+tc.name+"/"+tc.args, func(t *testing.T) {
			args := tc.args
			encoded, _ := json.Marshal(args)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, `data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"`+tc.name+`","arguments":`+string(encoded)+`}}]},"finish_reason":"`+tc.reason+`"}]}

data: [DONE]

`)
			}))
			defer upstream.Close()
			h := newChatExecutionTestHandler(t, upstream.URL, []string{providerEndpointChatCompletions})
			for _, action := range []string{"generateContent", "streamGenerateContent"} {
				w := httptest.NewRecorder()
				h.HandleGeminiModels(w, httptest.NewRequest(http.MethodPost, "/v1beta/models/gpt-public:"+action, strings.NewReader(geminiLookupRequest)))
				got := w.Body.String()
				if args == exact {
					if w.Code != http.StatusOK || !strings.Contains(got, exact) {
						t.Errorf("%s lost precision: %d %s", action, w.Code, got)
					}
					continue
				}
				want := http.StatusBadGateway
				if action == "streamGenerateContent" {
					want = http.StatusOK
				}
				if w.Code != want || !strings.Contains(got, `"code":502`) || strings.Contains(got, `"functionCall"`) || strings.Contains(got, `"STOP"`) {
					t.Errorf("%s invalid arguments: %d %s", action, w.Code, got)
				}
			}
		})
	}
}
