package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sozercan/vekil/models"
)

func TestBugReport_OpenAIParallelTools(t *testing.T) {
	handler := newTestProxyHandler(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var oaiReq map[string]json.RawMessage
		if err := json.Unmarshal(body, &oaiReq); err != nil {
			t.Fatalf("upstream received invalid JSON: %v", err)
		}
		if string(oaiReq["parallel_tool_calls"]) != "true" {
			t.Error("expected parallel_tool_calls=true injected by proxy")
		}
		if string(oaiReq["stream"]) != "true" {
			t.Error("expected stream=true forced by proxy")
		}

		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: {\"id\":\"c1\",\"model\":\"claude-opus-4.6-fast\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"I'll delegate both research tasks in parallel...\"}}]}\n\n"))
		_, _ = w.Write([]byte("data: {\"id\":\"c1\",\"model\":\"claude-opus-4.6-fast\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"id\":\"call_abc1\",\"index\":0,\"type\":\"function\",\"function\":{\"name\":\"delegate_task\",\"arguments\":\"\"}}]}}]}\n\n"))
		_, _ = w.Write([]byte("data: {\"id\":\"c1\",\"model\":\"claude-opus-4.6-fast\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"{\\\"agent\\\":\\\"researcher\\\",\\\"prompt\\\":\\\"List 3 pros of Go\\\"}\"}}]}}]}\n\n"))
		_, _ = w.Write([]byte("data: {\"id\":\"c1\",\"model\":\"claude-opus-4.6-fast\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"id\":\"call_abc2\",\"index\":1,\"type\":\"function\",\"function\":{\"name\":\"delegate_task\",\"arguments\":\"\"}}]}}]}\n\n"))
		_, _ = w.Write([]byte("data: {\"id\":\"c1\",\"model\":\"claude-opus-4.6-fast\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":1,\"function\":{\"arguments\":\"{\\\"agent\\\":\\\"researcher\\\",\\\"prompt\\\":\\\"List 3 cons of Go\\\"}\"}}]}}]}\n\n"))
		_, _ = w.Write([]byte("data: {\"id\":\"c1\",\"model\":\"claude-opus-4.6-fast\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}],\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":50,\"total_tokens\":150}}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	})

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{
"model": "claude-opus-4.6-fast",
"messages": [{"role": "user", "content": "Call delegate_task for pros and cons"}],
"tools": [
{"type": "function", "function": {"name": "delegate_task", "parameters": {"type": "object"}}},
{"type": "function", "function": {"name": "wait_for_tasks", "parameters": {"type": "object"}}}
]
}`))
	w := httptest.NewRecorder()
	handler.HandleOpenAIChatCompletions(w, req)

	var resp models.OpenAIResponse
	body, _ := io.ReadAll(w.Result().Body)
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatalf("json.Unmarshal(response) error = %v", err)
	}

	tc := len(resp.Choices[0].Message.ToolCalls)
	fr := ""
	if resp.Choices[0].FinishReason != nil {
		fr = *resp.Choices[0].FinishReason
	}
	t.Logf("LLM response: stop_reason=%s, tool_calls=%d, tools_sent=2", fr, tc)
	if fr != "tool_calls" {
		t.Errorf("finish_reason = %q, want tool_calls", fr)
	}
	if tc != 2 {
		t.Fatalf("tool_calls = %d, want 2 ← THIS WAS THE BUG (was 0 before fix)", tc)
	}
}
