package proxy

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sozercan/vekil/models"
)

func buildSSEStream(chunks ...string) io.ReadCloser {
	var buf strings.Builder
	for _, c := range chunks {
		buf.WriteString("data: " + c + "\n\n")
	}
	return io.NopCloser(strings.NewReader(buf.String()))
}

func oversizedSSEPayload() string {
	return strings.Repeat("x", 1024*1024+32)
}

type sseEvent struct {
	Event string
	Data  string
}

func parseSSEEvents(body string) []sseEvent {
	var events []sseEvent
	lines := strings.Split(body, "\n")
	var curEvent, curData string
	for _, line := range lines {
		if strings.HasPrefix(line, "event: ") {
			curEvent = strings.TrimPrefix(line, "event: ")
		} else if strings.HasPrefix(line, "data: ") {
			curData = strings.TrimPrefix(line, "data: ")
		} else if line == "" && (curEvent != "" || curData != "") {
			events = append(events, sseEvent{Event: curEvent, Data: curData})
			curEvent = ""
			curData = ""
		}
	}
	return events
}

func mustMarshal(t *testing.T, v interface{}) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("json.Marshal failed: %v", err)
	}
	return string(b)
}

func TestStreamOpenAIPassthrough(t *testing.T) {
	input := "data: {\"choices\":[{\"delta\":{\"content\":\"Hello\"}}]}\n\ndata: {\"choices\":[{\"delta\":{\"content\":\" world\"}}]}\n\ndata: [DONE]\n\n"
	body := io.NopCloser(strings.NewReader(input))

	w := httptest.NewRecorder()
	StreamOpenAIPassthrough(w, body)

	result := w.Body.String()

	if ct := w.Header().Get("Content-Type"); ct != "text/event-stream" {
		t.Errorf("Content-Type = %q, want %q", ct, "text/event-stream")
	}

	if !strings.Contains(result, "data: {\"choices\":[{\"delta\":{\"content\":\"Hello\"}}]}") {
		t.Errorf("output missing first chunk, got:\n%s", result)
	}
	if !strings.Contains(result, "data: {\"choices\":[{\"delta\":{\"content\":\" world\"}}]}") {
		t.Errorf("output missing second chunk, got:\n%s", result)
	}
	if !strings.Contains(result, "data: [DONE]") {
		t.Errorf("output missing [DONE], got:\n%s", result)
	}
}

func TestStreamOpenAIPassthroughStopsAfterDoneWhenBodyStaysOpen(t *testing.T) {
	body := newBlockingSSEReadCloser("data: [DONE]\n\n")
	w := httptest.NewRecorder()
	returned := make(chan time.Duration, 1)

	go func() {
		start := time.Now()
		StreamOpenAIPassthrough(w, body)
		returned <- time.Since(start)
	}()

	elapsed := waitForBlockingStreamReturn(t, returned, body)
	if elapsed >= 500*time.Millisecond {
		t.Fatalf("stream return elapsed = %v, want less than 500ms", elapsed)
	}
	if got := w.Body.String(); got != "data: [DONE]\n\n" {
		t.Fatalf("forwarded stream = %q, want terminal event unchanged", got)
	}
	waitForBlockingSSEBodyClose(t, body.closed)
}

func TestStreamOpenAIPassthroughDoneInvokesFinalOnceWhenBodyStaysOpen(t *testing.T) {
	body := newBlockingSSEReadCloser("data: {\"id\":\"chatcmpl-terminal\",\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"done\"}}]}\n\ndata: [DONE]\n\n")
	w := httptest.NewRecorder()
	type result struct {
		elapsed    time.Duration
		finalCalls int
		errorCalls int
	}
	returned := make(chan result, 1)

	go func() {
		start := time.Now()
		finalCalls := 0
		errorCalls := 0
		streamOpenAIPassthrough(
			w,
			body,
			false,
			func(int) { errorCalls++ },
			func(*models.OpenAIResponse) { finalCalls++ },
			nil,
			false,
			streamLifecycleHooks{},
		)
		returned <- result{
			elapsed:    time.Since(start),
			finalCalls: finalCalls,
			errorCalls: errorCalls,
		}
	}()

	var got result
	select {
	case got = <-returned:
	case <-time.After(500 * time.Millisecond):
		_ = body.Close()
		select {
		case <-returned:
		case <-time.After(time.Second):
		}
		t.Fatal("stream remained blocked after forwarding [DONE]")
	}

	if got.elapsed >= 500*time.Millisecond {
		t.Fatalf("stream return elapsed = %v, want less than 500ms", got.elapsed)
	}
	if got.finalCalls != 1 {
		t.Fatalf("final callback calls = %d, want 1", got.finalCalls)
	}
	if got.errorCalls != 0 {
		t.Fatalf("error callback calls = %d, want 0", got.errorCalls)
	}
	if !strings.Contains(w.Body.String(), "data: [DONE]\n\n") {
		t.Fatalf("forwarded stream missing [DONE]: %q", w.Body.String())
	}
	waitForBlockingSSEBodyClose(t, body.closed)
}

func TestStreamOpenAIPassthroughErrorInvokesErrorOnceWhenBodyStaysOpen(t *testing.T) {
	body := newBlockingSSEReadCloser("data: {\"error\":{\"type\":\"rate_limit_error\",\"code\":\"too_many_requests\",\"message\":\"slow down\"}}\n\n")
	w := httptest.NewRecorder()
	type result struct {
		elapsed       time.Duration
		finalCalls    int
		errorCalls    int
		errorStatuses []int
	}
	returned := make(chan result, 1)

	go func() {
		start := time.Now()
		finalCalls := 0
		errorStatuses := make([]int, 0, 1)
		streamOpenAIPassthrough(
			w,
			body,
			false,
			func(status int) { errorStatuses = append(errorStatuses, status) },
			func(*models.OpenAIResponse) { finalCalls++ },
			nil,
			false,
			streamLifecycleHooks{},
		)
		returned <- result{
			elapsed:       time.Since(start),
			finalCalls:    finalCalls,
			errorCalls:    len(errorStatuses),
			errorStatuses: errorStatuses,
		}
	}()

	var got result
	select {
	case got = <-returned:
	case <-time.After(500 * time.Millisecond):
		_ = body.Close()
		select {
		case <-returned:
		case <-time.After(time.Second):
		}
		t.Fatal("stream remained blocked after forwarding terminal error event")
	}

	if got.elapsed >= 500*time.Millisecond {
		t.Fatalf("stream return elapsed = %v, want less than 500ms", got.elapsed)
	}
	if got.errorCalls != 1 {
		t.Fatalf("error callback calls = %d, want 1", got.errorCalls)
	}
	if got.errorStatuses[0] != http.StatusTooManyRequests {
		t.Fatalf("error callback status = %d, want 429", got.errorStatuses[0])
	}
	if got.finalCalls != 0 {
		t.Fatalf("final callback calls = %d, want 0", got.finalCalls)
	}
	if !strings.Contains(w.Body.String(), `"message":"slow down"`) {
		t.Fatalf("forwarded stream missing terminal error event: %q", w.Body.String())
	}
	waitForBlockingSSEBodyClose(t, body.closed)
}

func TestStreamOpenAIPassthroughConsumesEOFBeforeCloseForConnectionReuse(t *testing.T) {
	tests := []struct {
		name   string
		stream string
	}{
		{
			name:   "done",
			stream: "data: [DONE]\n\n",
		},
		{
			name:   "terminal error",
			stream: "data: {\"error\":{\"type\":\"server_error\",\"message\":\"boom\"}}\n\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := newEOFTrackingSSEReadCloser(tt.stream)
			w := httptest.NewRecorder()

			StreamOpenAIPassthrough(w, body)

			if !body.eofObserved {
				t.Fatal("upstream EOF was not consumed after terminal event; HTTP/1.x connection cannot be reused")
			}
			if body.closedBeforeEOF {
				t.Fatal("upstream body was closed before EOF was observed")
			}
			if !body.closed {
				t.Fatal("upstream body was not closed after EOF")
			}
		})
	}
}

func TestStreamOpenAIPassthrough_PreservesOversizedSSELine(t *testing.T) {
	input := "data: " + oversizedSSEPayload() + "\n\ndata: [DONE]\n\n"
	body := io.NopCloser(strings.NewReader(input))

	w := httptest.NewRecorder()
	StreamOpenAIPassthrough(w, body)

	if got := w.Body.String(); got != input {
		t.Fatalf("passthrough body changed: got %d bytes, want %d bytes", len(got), len(input))
	}
}

type eofTrackingSSEReadCloser struct {
	reader          *strings.Reader
	eofObserved     bool
	closed          bool
	closedBeforeEOF bool
}

func newEOFTrackingSSEReadCloser(stream string) *eofTrackingSSEReadCloser {
	return &eofTrackingSSEReadCloser{reader: strings.NewReader(stream)}
}

func (b *eofTrackingSSEReadCloser) Read(p []byte) (int, error) {
	n, err := b.reader.Read(p)
	if err == io.EOF {
		b.eofObserved = true
	}
	return n, err
}

func (b *eofTrackingSSEReadCloser) Close() error {
	b.closed = true
	b.closedBeforeEOF = !b.eofObserved
	return nil
}

type blockingSSEReadCloser struct {
	prefix    *strings.Reader
	closeOnce sync.Once
	closed    chan struct{}
}

func newBlockingSSEReadCloser(prefix string) *blockingSSEReadCloser {
	return &blockingSSEReadCloser{
		prefix: strings.NewReader(prefix),
		closed: make(chan struct{}),
	}
}

func (b *blockingSSEReadCloser) Read(p []byte) (int, error) {
	if b.prefix.Len() > 0 {
		return b.prefix.Read(p)
	}
	<-b.closed
	return 0, io.ErrClosedPipe
}

func (b *blockingSSEReadCloser) Close() error {
	b.closeOnce.Do(func() { close(b.closed) })
	return nil
}

func waitForBlockingStreamReturn(t *testing.T, returned <-chan time.Duration, body io.Closer) time.Duration {
	t.Helper()
	select {
	case elapsed := <-returned:
		return elapsed
	case <-time.After(500 * time.Millisecond):
		_ = body.Close()
		select {
		case <-returned:
		case <-time.After(time.Second):
		}
		t.Fatal("stream remained blocked after terminal event")
		return 0
	}
}

func waitForBlockingSSEBodyClose(t *testing.T, closed <-chan struct{}) {
	t.Helper()
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for upstream stream body to close")
	}
}

func TestStreamOpenAIPassthroughUsageOnUnrecognizedEvent(t *testing.T) {
	const event = `data: {"id":42,"choices":[{"index":0,"delta":{"content":"hi"}}],"usage":{"total_tokens":18,"prompt_tokens_details":[]},"copilot_usage":{"compute_units":2}}`
	const metadata = `data: {"usage":{"provider_units":42}}`
	const zero = `data: {"usage":{"total_tokens":0},"copilot_usage":{"total_nano_aiu":31}}`
	const partial = `data: {"usage":{"prompt_tokens":11,"prompt_tokens_details":{"cached_tokens":5}}}`
	const stream = zero + "\n\n" + event + "\n\nevent: usage\n" + partial + "\n\nevent: metadata\n" + metadata + "\n\ndata: [DONE]\n\n"
	w := httptest.NewRecorder()
	var final *models.OpenAIResponse
	var tokens []int
	var credits int64
	hooks := streamLifecycleHooks{onCopilotUsage: func(raw json.RawMessage) {
		u, _ := parseCopilotUsage(raw)
		credits += u.ComputeUnits
	}}
	streamOpenAIPassthrough(w, io.NopCloser(strings.NewReader(stream)), false, nil, func(resp *models.OpenAIResponse) {
		final = resp
	}, nil, false, hooks, func(u *models.OpenAIUsage) {
		tokens = append(tokens, u.TotalTokens)
	})
	if w.Body.String() != stream || len(tokens) != 3 || tokens[0] != 0 || tokens[1] != 18 || tokens[2] != 18 || credits != 2 {
		t.Errorf("stream = %q, reported totals = %v, compute units = %d", w.Body.String(), tokens, credits)
	}
	if final == nil {
		t.Fatal("missing final response")
	}
	copilot, ok := parseCopilotUsage(final.CopilotUsage)
	if !ok || copilot != (copilotUsageTotals{TotalNanoAIU: 31, ComputeUnits: 2}) {
		t.Errorf("final Copilot usage = %s, want both counters", final.CopilotUsage)
	}
	if final.Usage == nil || final.Usage.PromptTokens != 11 || final.Usage.TotalTokens != 18 || final.Usage.PromptTokensDetails == nil ||
		final.Usage.PromptTokensDetails.CachedTokens != 5 || len(final.Choices) != 0 {
		t.Fatalf("expected recovered usage without undecodable choices, got %+v", final)
	}
}

func TestStreamOpenAIPassthroughUpdatedTokenCounts(t *testing.T) {
	for _, tc := range []struct {
		name   string
		frames []string
		want   models.OpenAIUsage
	}{
		{"updated counts", []string{
			`{"usage":{"prompt_tokens":10,"completion_tokens":2,"total_tokens":12}}`,
			`{"usage":{"prompt_tokens":10,"completion_tokens":5}}`,
		}, models.OpenAIUsage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15}},
		{"revised counts", []string{
			`{"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`,
			`{"usage":{"prompt_tokens":10,"completion_tokens":3}}`,
		}, models.OpenAIUsage{PromptTokens: 10, CompletionTokens: 3, TotalTokens: 13}},
		{"split breakdown", []string{
			`{"id":42,"usage":{"total_tokens":30}}`,
			`{"usage":{"prompt_tokens":11}}`,
			`{"usage":{"completion_tokens":7}}`,
		}, models.OpenAIUsage{PromptTokens: 11, CompletionTokens: 7, TotalTokens: 30}},
		{"provider correction", []string{
			`{"usage":{"prompt_tokens":11,"completion_tokens":9,"total_tokens":20}}`,
			`{"usage":{"total_tokens":18}}`,
			`{"usage":{"prompt_tokens":11}}`,
		}, models.OpenAIUsage{PromptTokens: 11, CompletionTokens: 9, TotalTokens: 18}},
		{"independent provider total", []string{
			`{"usage":{"prompt_tokens":100,"completion_tokens":10,"total_tokens":130}}`,
			`{"id":42,"usage":{"completion_tokens":11}}`,
		}, models.OpenAIUsage{PromptTokens: 100, CompletionTokens: 11, TotalTokens: 130}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := buildSSEStream(append(tc.frames, "[DONE]")...)
			var final *models.OpenAIResponse
			StreamOpenAIPassthroughWithFinalResponse(httptest.NewRecorder(), body, func(r *models.OpenAIResponse) { final = r })
			if final == nil || final.Usage == nil {
				t.Fatal("missing final usage")
			}
			if *final.Usage != tc.want {
				t.Errorf("updated usage = %+v, want %+v", *final.Usage, tc.want)
			}
		})
	}
}

func TestStreamOpenAIPassthroughDroppingInjectedUsage(t *testing.T) {
	content := models.OpenAIStreamChunk{
		ID:      "chatcmpl-drop",
		Object:  "chat.completion.chunk",
		Model:   "gpt-4o",
		Choices: []models.OpenAIStreamChoice{{Index: 0, Delta: models.OpenAIMessage{Content: json.RawMessage(`"hi"`)}}},
	}
	usageOnly := models.OpenAIStreamChunk{
		ID:     "chatcmpl-drop",
		Object: "chat.completion.chunk",
		Model:  "gpt-4o",
		Usage:  &models.OpenAIUsage{PromptTokens: 7, CompletionTokens: 3, TotalTokens: 10},
	}
	body := buildSSEStream(mustMarshal(t, content), mustMarshal(t, usageOnly), "[DONE]")

	w := httptest.NewRecorder()
	var captured *models.OpenAIUsage
	StreamOpenAIPassthroughDroppingInjectedUsage(w, body, nil, func(u *models.OpenAIUsage) {
		captured = u
	})

	out := w.Body.String()
	if !strings.Contains(out, `"content":"hi"`) {
		t.Fatalf("content chunk missing from output:\n%s", out)
	}
	if !strings.Contains(out, "data: [DONE]") {
		t.Fatalf("[DONE] missing from output:\n%s", out)
	}
	if strings.Contains(out, `"total_tokens":10`) || strings.Contains(out, `"usage"`) {
		t.Fatalf("usage-only chunk leaked to client:\n%s", out)
	}
	if captured == nil || captured.TotalTokens != 10 {
		t.Fatalf("usage callback = %#v, want total tokens 10", captured)
	}
}

func TestStreamOpenAIPassthroughDroppingInjectedUsageAfterOversizedEvent(t *testing.T) {
	content := models.OpenAIStreamChunk{
		ID:      "chatcmpl-oversized",
		Object:  "chat.completion.chunk",
		Model:   "gpt-4o",
		Choices: []models.OpenAIStreamChoice{{Index: 0, Delta: models.OpenAIMessage{Content: json.RawMessage(`"hi"`)}}},
	}
	usageOnly := models.OpenAIStreamChunk{
		ID:     "chatcmpl-oversized",
		Object: "chat.completion.chunk",
		Model:  "gpt-4o",
		Usage:  &models.OpenAIUsage{PromptTokens: 7, CompletionTokens: 3, TotalTokens: 10},
	}

	huge := strings.Repeat("x", openAIStreamScannerMaxBuffer+4096)
	var stream strings.Builder
	stream.WriteString("data: " + mustMarshal(t, content) + "\n\n")
	stream.WriteString("data: " + huge + "\n\n")
	stream.WriteString("data: " + mustMarshal(t, usageOnly) + "\n\n")
	stream.WriteString("data: [DONE]\n\n")

	w := httptest.NewRecorder()
	var captured *models.OpenAIUsage
	StreamOpenAIPassthroughDroppingInjectedUsage(w, io.NopCloser(strings.NewReader(stream.String())), nil, func(u *models.OpenAIUsage) {
		captured = u
	})

	out := w.Body.String()
	if !strings.Contains(out, huge) {
		t.Fatal("oversized event should be forwarded unchanged")
	}
	if !strings.Contains(out, "data: [DONE]") {
		t.Fatal("[DONE] should still be forwarded after oversized event")
	}
	if strings.Contains(out, `"total_tokens":10`) || strings.Contains(out, `"usage"`) {
		t.Fatal("usage-only chunk leaked to client after oversized event")
	}
	if captured == nil || captured.TotalTokens != 10 {
		t.Fatalf("usage callback = %#v, want total tokens 10", captured)
	}
}

func TestStreamOpenAIPassthroughDroppingInjectedUsage_KeepsUsageWithChoices(t *testing.T) {
	withChoices := models.OpenAIStreamChunk{
		ID:      "chatcmpl-keep",
		Object:  "chat.completion.chunk",
		Model:   "gpt-4o",
		Choices: []models.OpenAIStreamChoice{{Index: 0, Delta: models.OpenAIMessage{Content: json.RawMessage(`"done"`)}}},
		Usage:   &models.OpenAIUsage{PromptTokens: 5, CompletionTokens: 2, TotalTokens: 7},
	}
	body := buildSSEStream(mustMarshal(t, withChoices), "[DONE]")

	w := httptest.NewRecorder()
	var captured *models.OpenAIUsage
	StreamOpenAIPassthroughDroppingInjectedUsage(w, body, nil, func(u *models.OpenAIUsage) {
		captured = u
	})

	out := w.Body.String()
	if !strings.Contains(out, `"content":"done"`) || !strings.Contains(out, `"total_tokens":7`) {
		t.Fatalf("content+usage chunk should be forwarded verbatim:\n%s", out)
	}
	if captured == nil || captured.TotalTokens != 7 {
		t.Fatalf("usage callback = %#v, want total tokens 7", captured)
	}
}

func TestStreamOpenAIPassthroughDropsContentLength(t *testing.T) {
	body := buildSSEStream(`{"choices":[{"delta":{"content":"hi"}}]}`, "[DONE]")
	w := httptest.NewRecorder()
	w.Header().Set("Content-Length", "9999")

	StreamOpenAIPassthroughDroppingInjectedUsage(w, body, nil, func(*models.OpenAIUsage) {})

	if cl := w.Header().Get("Content-Length"); cl != "" {
		t.Fatalf("Content-Length should be stripped on a streamed SSE response, got %q", cl)
	}
}

func TestStreamOpenAIPassthroughWithFinalResponse_PreservesOversizedSSELine(t *testing.T) {
	input := "data: " + oversizedSSEPayload() + "\n\ndata: [DONE]\n\n"
	body := io.NopCloser(strings.NewReader(input))

	w := httptest.NewRecorder()
	StreamOpenAIPassthroughWithFinalResponse(w, body, func(resp *models.OpenAIResponse) {})

	if got := w.Body.String(); got != input {
		t.Fatalf("passthrough body changed: got %d bytes, want %d bytes", len(got), len(input))
	}
}

func TestStreamOpenAIPassthroughWithFinalResponse_CapturesStreamedToolCalls(t *testing.T) {
	toolStop := "tool_calls"
	idx := 0
	chunk1 := models.OpenAIStreamChunk{
		ID:      "chatcmpl-passthrough-tool",
		Object:  "chat.completion.chunk",
		Created: 123,
		Model:   "gpt-4o",
		Choices: []models.OpenAIStreamChoice{{
			Index: 0,
			Delta: models.OpenAIMessage{
				Role: "assistant",
				ToolCalls: []models.OpenAIToolCall{{
					ID:    "call_shell_1",
					Type:  "function",
					Index: &idx,
					Function: models.OpenAIFunctionCall{
						Name:      "shell_command",
						Arguments: `{"command":`,
					},
				}},
			},
		}},
	}
	chunk2 := models.OpenAIStreamChunk{
		ID:      "chatcmpl-passthrough-tool",
		Object:  "chat.completion.chunk",
		Created: 123,
		Model:   "gpt-4o",
		Choices: []models.OpenAIStreamChoice{{
			Index: 0,
			Delta: models.OpenAIMessage{
				ToolCalls: []models.OpenAIToolCall{{
					Index: &idx,
					Function: models.OpenAIFunctionCall{
						Arguments: `"echo`,
					},
				}},
			},
		}},
	}
	chunk3 := models.OpenAIStreamChunk{
		ID:      "chatcmpl-passthrough-tool",
		Object:  "chat.completion.chunk",
		Created: 123,
		Model:   "gpt-4o",
		Choices: []models.OpenAIStreamChoice{{
			Index: 0,
			Delta: models.OpenAIMessage{
				ToolCalls: []models.OpenAIToolCall{{
					Index: &idx,
					Function: models.OpenAIFunctionCall{
						Arguments: ` hi"}`,
					},
				}},
			},
		}},
	}
	chunk4 := models.OpenAIStreamChunk{
		ID:      "chatcmpl-passthrough-tool",
		Object:  "chat.completion.chunk",
		Created: 123,
		Model:   "gpt-4o",
		Choices: []models.OpenAIStreamChoice{{
			Index:        0,
			Delta:        models.OpenAIMessage{},
			FinishReason: &toolStop,
		}},
	}
	chunk5 := models.OpenAIStreamChunk{
		ID:      "chatcmpl-passthrough-tool",
		Object:  "chat.completion.chunk",
		Created: 123,
		Model:   "gpt-4o",
		Usage:   &models.OpenAIUsage{PromptTokens: 9, CompletionTokens: 4, TotalTokens: 13},
	}

	body := buildSSEStream(
		mustMarshal(t, chunk1),
		mustMarshal(t, chunk2),
		mustMarshal(t, chunk3),
		mustMarshal(t, chunk4),
		mustMarshal(t, chunk5),
		"[DONE]",
	)

	w := httptest.NewRecorder()
	var final *models.OpenAIResponse
	StreamOpenAIPassthroughWithFinalResponse(w, body, func(resp *models.OpenAIResponse) {
		final = resp
	})

	if !strings.Contains(w.Body.String(), "data: [DONE]") {
		t.Fatalf("passthrough output missing [DONE]:\n%s", w.Body.String())
	}
	if final == nil {
		t.Fatal("final response callback was not invoked")
	}
	if final.ID != "chatcmpl-passthrough-tool" {
		t.Errorf("final.ID = %q, want chatcmpl-passthrough-tool", final.ID)
	}
	if final.Object != "chat.completion" {
		t.Errorf("final.Object = %q, want chat.completion", final.Object)
	}
	if final.Created != 123 {
		t.Errorf("final.Created = %d, want 123", final.Created)
	}
	if final.Model != "gpt-4o" {
		t.Errorf("final.Model = %q, want gpt-4o", final.Model)
	}
	if final.Usage == nil || final.Usage.TotalTokens != 13 {
		t.Fatalf("final.Usage = %#v, want total tokens 13", final.Usage)
	}
	if len(final.Choices) != 1 {
		t.Fatalf("len(final.Choices) = %d, want 1", len(final.Choices))
	}
	choice := final.Choices[0]
	if choice.FinishReason == nil || *choice.FinishReason != "tool_calls" {
		t.Fatalf("finish reason = %v, want tool_calls", choice.FinishReason)
	}
	if len(choice.Message.ToolCalls) != 1 {
		t.Fatalf("len(tool_calls) = %d, want 1", len(choice.Message.ToolCalls))
	}
	toolCall := choice.Message.ToolCalls[0]
	if toolCall.ID != "call_shell_1" {
		t.Errorf("toolCall.ID = %q, want call_shell_1", toolCall.ID)
	}
	if toolCall.Type != "function" {
		t.Errorf("toolCall.Type = %q, want function", toolCall.Type)
	}
	if toolCall.Function.Name != "shell_command" {
		t.Errorf("toolCall.Function.Name = %q, want shell_command", toolCall.Function.Name)
	}
	if toolCall.Function.Arguments != `{"command":"echo hi"}` {
		t.Errorf("toolCall.Function.Arguments = %q, want command JSON", toolCall.Function.Arguments)
	}
}

func TestStreamOpenAIPassthroughWithFinalResponse_CapturesDoneWithoutTrailingNewline(t *testing.T) {
	input := "data: [DONE]"
	body := io.NopCloser(strings.NewReader(input))

	w := httptest.NewRecorder()
	var final *models.OpenAIResponse
	StreamOpenAIPassthroughWithFinalResponse(w, body, func(resp *models.OpenAIResponse) {
		final = resp
	})

	if got := w.Body.String(); got != input {
		t.Fatalf("passthrough body changed: got %q, want %q", got, input)
	}
	if final == nil {
		t.Fatal("final response callback was not invoked")
	}
}

func TestStreamOpenAIPassthroughWithFinalResponse_CapturesMultiLineDataEvent(t *testing.T) {
	input := "event: chat.completion.chunk\n" +
		"data: {\"id\":\"chatcmpl-multiline\",\"object\":\"chat.completion.chunk\",\n" +
		"data: \"created\":123,\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"Hello\"}}]}\n\n" +
		"data:[DONE]"
	body := io.NopCloser(strings.NewReader(input))

	w := httptest.NewRecorder()
	var final *models.OpenAIResponse
	StreamOpenAIPassthroughWithFinalResponse(w, body, func(resp *models.OpenAIResponse) {
		final = resp
	})

	if got := w.Body.String(); got != input {
		t.Fatalf("passthrough body changed: got %q, want %q", got, input)
	}
	if final == nil {
		t.Fatal("final response callback was not invoked")
	}
	if final.ID != "chatcmpl-multiline" {
		t.Fatalf("final.ID = %q, want chatcmpl-multiline", final.ID)
	}
	if len(final.Choices) != 1 {
		t.Fatalf("len(final.Choices) = %d, want 1", len(final.Choices))
	}
	var content string
	if err := json.Unmarshal(final.Choices[0].Message.Content, &content); err != nil {
		t.Fatalf("unmarshal final content: %v", err)
	}
	if content != "Hello" {
		t.Fatalf("final content = %q, want Hello", content)
	}
}

func TestConsumeOpenAIStreamChunks_MultiLineDataEvent(t *testing.T) {
	input := ": upstream comment\n" +
		"data: {\"id\":\"chatcmpl-reader\",\"object\":\"chat.completion.chunk\",\n" +
		"data: \"created\":456,\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"Hi\"}}]}\n\n" +
		"data:[DONE]"

	var chunks []models.OpenAIStreamChunk
	sawDone, err := consumeOpenAIStreamChunks(strings.NewReader(input), func(chunk models.OpenAIStreamChunk) bool {
		chunks = append(chunks, chunk)
		return true
	})
	if err != nil {
		t.Fatalf("consumeOpenAIStreamChunks returned error: %v", err)
	}
	if !sawDone {
		t.Fatal("consumeOpenAIStreamChunks did not report [DONE]")
	}
	if len(chunks) != 1 {
		t.Fatalf("len(chunks) = %d, want 1", len(chunks))
	}
	if chunks[0].ID != "chatcmpl-reader" || chunks[0].Created != 456 {
		t.Fatalf("chunk = %#v, want multiline reader chunk", chunks[0])
	}
	var content string
	if err := json.Unmarshal(chunks[0].Choices[0].Delta.Content, &content); err != nil {
		t.Fatalf("unmarshal chunk content: %v", err)
	}
	if content != "Hi" {
		t.Fatalf("chunk content = %q, want Hi", content)
	}
}

func TestConsumeOpenAIStreamChunksStrictBoundsMultilineEvent(t *testing.T) {
	padding := "data: " + strings.Repeat(" ", openAIStreamScannerMaxBuffer/2) + "\n"
	input := io.MultiReader(strings.NewReader("data: {\n"), strings.NewReader(padding), strings.NewReader(padding), strings.NewReader("data: }\n\ndata: [DONE]\n\n"))
	done, err := consumeOpenAIStreamChunks(input, func(models.OpenAIStreamChunk) bool {
		t.Fatal("oversized SSE event reached the chunk consumer")
		return false
	})
	if done || !errors.Is(err, errOpenAISSEEventTooLong) {
		t.Fatalf("done = %v, error = %v; want an oversized-event error", done, err)
	}
}

func TestSSEDataAccumulatorDiscardsOversizedEventUntilBoundary(t *testing.T) {
	accumulator := sseDataAccumulator{maxBytes: 16}
	var observed []string
	observe := func(_, data string) bool {
		observed = append(observed, data)
		return true
	}
	if !accumulator.consumeLine("data: first\n", observe) || accumulator.consumeLine("data: second\n", observe) {
		t.Fatal("expected the second line to exceed the event budget")
	}
	for _, line := range []string{"data: discard\n", "\n", "data: next\n", "\n"} {
		if !accumulator.consumeLine(line, observe) {
			t.Fatalf("unexpected overflow while consuming %q", line)
		}
	}
	if len(observed) != 1 || observed[0] != "next" {
		t.Fatalf("observed events = %v, want [next]", observed)
	}
}

func TestSSEDataAccumulatorDispatchesSingleAndMultiLineData(t *testing.T) {
	t.Run("single line", func(t *testing.T) {
		var gotEvent, gotData string
		acc := sseDataAccumulator{}
		acc.consumeLine("event: chat.completion.chunk\n", func(eventType, data string) bool {
			gotEvent, gotData = eventType, data
			return true
		})
		acc.consumeLine("data: {\"id\":\"single\"}\n", func(eventType, data string) bool {
			gotEvent, gotData = eventType, data
			return true
		})
		acc.consumeLine("\n", func(eventType, data string) bool {
			gotEvent, gotData = eventType, data
			return true
		})

		if gotEvent != "chat.completion.chunk" {
			t.Fatalf("eventType = %q, want chat.completion.chunk", gotEvent)
		}
		if gotData != `{"id":"single"}` {
			t.Fatalf("data = %q, want single data line", gotData)
		}
	})

	t.Run("multi line", func(t *testing.T) {
		var gotData string
		acc := sseDataAccumulator{}
		acc.consumeLine("data: {\"id\":\"multi\",\n", func(_ string, data string) bool {
			gotData = data
			return true
		})
		acc.consumeLine("data: \"created\":123}\n", func(_ string, data string) bool {
			gotData = data
			return true
		})
		acc.consumeLine("\n", func(_ string, data string) bool {
			gotData = data
			return true
		})

		want := "{\"id\":\"multi\",\n\"created\":123}"
		if gotData != want {
			t.Fatalf("data = %q, want %q", gotData, want)
		}
	})
}

func TestParseOpenAIStreamErrorSemantics(t *testing.T) {
	if streamErr, ok := parseOpenAIStreamError("", `{"choices":[{"delta":{"content":"error"}}]}`); ok || streamErr != nil {
		t.Fatalf("ordinary chunk parsed as stream error: err=%#v ok=%v", streamErr, ok)
	}
	if streamErr, ok := parseOpenAIStreamError("", ` {"error":{"type":"rate_limit_error","code":"rate_limit_exceeded","message":"slow down"}}`); !ok || streamErr.httpStatus() != 429 || streamErr.Error() != "slow down" {
		t.Fatalf("error envelope = (%#v, %v), want rate limit error", streamErr, ok)
	}
	if streamErr, ok := parseOpenAIStreamError(" error ", `{"type":"overloaded_error","message":"busy"}`); !ok || streamErr.httpStatus() != 503 || streamErr.Error() != "busy" {
		t.Fatalf("event error = (%#v, %v), want overloaded error", streamErr, ok)
	}
	if streamErr, ok := parseOpenAIStreamError("error", "upstream disconnected"); !ok || streamErr.Error() != "upstream disconnected" {
		t.Fatalf("plain event error = (%#v, %v), want sanitized message", streamErr, ok)
	}
	for _, tt := range []struct {
		name, eventType, data string
		want                  *openAIStreamError
		wantStatus            int
	}{
		{"numeric code", "", `{"error":{"type":"InternalServerError","code":400,"message":"boom"}}`, &openAIStreamError{Type: "InternalServerError", Code: "400", Message: "boom"}, 502},
		{"numeric rate limit code", "", `{"error":{"type":"RateLimitError","code":429,"message":"slow down"}}`, &openAIStreamError{Type: "RateLimitError", Code: "429", Message: "slow down"}, 429},
		{"null code", "", `{"error":{"code":null,"message":"boom"}}`, &openAIStreamError{Message: "boom"}, 502},
		{"structured message", "", `{"error":{"code":"bad","message":{"detail":"boom"}}}`, &openAIStreamError{Code: "bad"}, 502},
		{"string error", "", `{"error":"boom"}`, &openAIStreamError{Message: "boom"}, 502},
		{"error event with top-level numeric code", "error", `{"code":503,"message":"busy"}`, &openAIStreamError{Code: "503", Message: "busy"}, 503},
		{"null error", "", `{"error":null,"choices":[]}`, nil, 0},
		{"blank error", "", `{"error":"","choices":[]}`, nil, 0},
		{"false error", "", `{"error":false,"choices":[]}`, nil, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := parseOpenAIStreamError(tt.eventType, tt.data)
			if ok != (tt.want != nil) || !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("parseOpenAIStreamError() = (%#v, %v), want %#v", got, ok, tt.want)
			}
			if ok && got.httpStatus() != tt.wantStatus {
				t.Fatalf("status = %d, want %d", got.httpStatus(), tt.wantStatus)
			}
		})
	}
}

func TestHandleAnthropicMessagesReportsMidStreamErrorEnvelopes(t *testing.T) {
	envelopes := []struct {
		name string
		data string
	}{
		{"string_code", `{"error":{"object":"error","message":"boom","type":"InternalServerError","param":null,"code":"400"}}`},
		{"numeric_code", `{"error":{"object":"error","message":"boom","type":"InternalServerError","param":null,"code":400}}`},
		{"string_error", `{"error":"boom"}`},
	}
	for _, envelope := range envelopes {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", envelope.name, stream), func(t *testing.T) {
				handler := newTestProxyHandler(t, func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "text/event-stream")
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(`data: {"id":"c","model":"claude-sonnet-4","choices":[{"index":0,"delta":{"role":"assistant","content":"partial"},"finish_reason":null}]}` + "\n\n" +
						"data: " + envelope.data + "\n\ndata: [DONE]\n\n"))
				})
				body := fmt.Sprintf(`{"model":"claude-sonnet-4","max_tokens":64,"stream":%t,"messages":[{"role":"user","content":"Hello"}]}`, stream)
				req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				recorder := httptest.NewRecorder()
				handler.HandleAnthropicMessages(recorder, req)
				got := recorder.Body.String()
				if !stream {
					if recorder.Code < http.StatusBadRequest {
						t.Fatalf("status = %d, want an error status; body = %s", recorder.Code, got)
					}
					return
				}
				if !strings.Contains(got, "event: error") || strings.Contains(got, "event: message_stop") {
					t.Fatalf("stream = %s, want an error event and no message_stop", got)
				}
			})
		}
	}
}

func TestOpenAIResponseAggregatorInterleavesToolCallArgumentFragments(t *testing.T) {
	idx0, idx1 := 0, 1
	agg := newOpenAIResponseAggregator()
	agg.addChunk(models.OpenAIStreamChunk{
		ID:      "chatcmpl-tools",
		Object:  "chat.completion.chunk",
		Created: 123,
		Model:   "gpt-4o",
		Choices: []models.OpenAIStreamChoice{{
			Index: 0,
			Delta: models.OpenAIMessage{Role: "assistant", ToolCalls: []models.OpenAIToolCall{
				{ID: "call_0", Type: "function", Index: &idx0, Function: models.OpenAIFunctionCall{Name: "first", Arguments: `{"a":`}},
				{ID: "call_1", Type: "function", Index: &idx1, Function: models.OpenAIFunctionCall{Name: "second", Arguments: `{"b":`}},
			}},
		}},
	})
	agg.addChunk(models.OpenAIStreamChunk{
		ID:      "chatcmpl-tools",
		Object:  "chat.completion.chunk",
		Created: 123,
		Model:   "gpt-4o",
		Choices: []models.OpenAIStreamChoice{{
			Index: 0,
			Delta: models.OpenAIMessage{ToolCalls: []models.OpenAIToolCall{
				{Index: &idx1, Function: models.OpenAIFunctionCall{Arguments: `"two"}`}},
				{Index: &idx0, Function: models.OpenAIFunctionCall{Arguments: `"one"}`}},
			}},
		}},
	})

	resp := agg.buildResponse()
	if len(resp.Choices) != 1 || len(resp.Choices[0].Message.ToolCalls) != 2 {
		t.Fatalf("tool calls = %#v, want two calls", resp.Choices)
	}
	calls := resp.Choices[0].Message.ToolCalls
	if calls[0].Function.Arguments != `{"a":"one"}` {
		t.Fatalf("call 0 arguments = %q", calls[0].Function.Arguments)
	}
	if calls[1].Function.Arguments != `{"b":"two"}` {
		t.Fatalf("call 1 arguments = %q", calls[1].Function.Arguments)
	}
}

func TestStreamOpenAIToAnthropic_TextOnly(t *testing.T) {
	stop := "stop"
	idx := 0

	chunk1 := models.OpenAIStreamChunk{
		ID:    "chatcmpl-1",
		Model: "gpt-4",
		Choices: []models.OpenAIStreamChoice{
			{Index: idx, Delta: models.OpenAIMessage{Content: json.RawMessage(`"Hello"`)}},
		},
	}
	chunk2 := models.OpenAIStreamChunk{
		ID:    "chatcmpl-1",
		Model: "gpt-4",
		Choices: []models.OpenAIStreamChoice{
			{Index: idx, Delta: models.OpenAIMessage{Content: json.RawMessage(`" world"`)}},
		},
	}
	chunk3 := models.OpenAIStreamChunk{
		ID:    "chatcmpl-1",
		Model: "gpt-4",
		Choices: []models.OpenAIStreamChoice{
			{Index: idx, Delta: models.OpenAIMessage{}, FinishReason: &stop},
		},
	}
	chunk4 := models.OpenAIStreamChunk{
		ID:    "chatcmpl-1",
		Model: "gpt-4",
		Usage: &models.OpenAIUsage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15},
	}

	body := buildSSEStream(
		mustMarshal(t, chunk1),
		mustMarshal(t, chunk2),
		mustMarshal(t, chunk3),
		mustMarshal(t, chunk4),
		"[DONE]",
	)

	w := httptest.NewRecorder()
	StreamOpenAIToAnthropic(w, body, "claude-3-sonnet", "req-123")

	if ct := w.Header().Get("Content-Type"); ct != "text/event-stream" {
		t.Errorf("Content-Type = %q, want %q", ct, "text/event-stream")
	}

	events := parseSSEEvents(w.Body.String())
	if len(events) == 0 {
		t.Fatalf("no SSE events parsed from output:\n%s", w.Body.String())
	}

	expectedTypes := []string{
		"message_start",
		"content_block_start",
		"content_block_delta",
		"content_block_delta",
		"content_block_stop",
		"message_delta",
		"message_stop",
	}

	if len(events) != len(expectedTypes) {
		t.Fatalf("got %d events, want %d\nevents: %+v\nraw:\n%s", len(events), len(expectedTypes), events, w.Body.String())
	}

	for i, exp := range expectedTypes {
		if events[i].Event != exp {
			t.Errorf("event[%d].Event = %q, want %q", i, events[i].Event, exp)
		}
	}

	var msgStart models.AnthropicStreamEvent
	if err := json.Unmarshal([]byte(events[0].Data), &msgStart); err != nil {
		t.Fatalf("unmarshal message_start: %v", err)
	}
	if msgStart.Message == nil {
		t.Fatal("message_start has nil message")
	}
	if msgStart.Message.ID != "req-123" {
		t.Errorf("message_start ID = %q, want %q", msgStart.Message.ID, "req-123")
	}
	if msgStart.Message.Model != "claude-3-sonnet" {
		t.Errorf("message_start model = %q, want %q", msgStart.Message.Model, "claude-3-sonnet")
	}

	var cbStart models.AnthropicStreamEvent
	if err := json.Unmarshal([]byte(events[1].Data), &cbStart); err != nil {
		t.Fatalf("unmarshal content_block_start: %v", err)
	}
	if cbStart.ContentBlock == nil || cbStart.ContentBlock.Type != "text" {
		t.Errorf("content_block_start type = %v, want text", cbStart.ContentBlock)
	}

	var delta1, delta2 models.AnthropicStreamEvent
	if err := json.Unmarshal([]byte(events[2].Data), &delta1); err != nil {
		t.Fatalf("unmarshal first content_block_delta: %v", err)
	}
	if err := json.Unmarshal([]byte(events[3].Data), &delta2); err != nil {
		t.Fatalf("unmarshal second content_block_delta: %v", err)
	}
	if delta1.Delta == nil || delta1.Delta.Text != "Hello" {
		t.Errorf("delta[0] text = %q, want %q", delta1.Delta.Text, "Hello")
	}
	if delta2.Delta == nil || delta2.Delta.Text != " world" {
		t.Errorf("delta[1] text = %q, want %q", delta2.Delta.Text, " world")
	}

	var msgDelta models.AnthropicStreamEvent
	if err := json.Unmarshal([]byte(events[5].Data), &msgDelta); err != nil {
		t.Fatalf("unmarshal message_delta: %v", err)
	}
	if msgDelta.Delta == nil || msgDelta.Delta.StopReason != "end_turn" {
		t.Errorf("message_delta stop_reason = %q, want %q", msgDelta.Delta.StopReason, "end_turn")
	}
	if msgDelta.Usage == nil || msgDelta.Usage.OutputTokens != 5 {
		t.Errorf("message_delta usage output_tokens = %v, want 5", msgDelta.Usage)
	}
	if msgDelta.Usage.InputTokens != 10 {
		t.Errorf("message_delta usage input_tokens = %v, want 10", msgDelta.Usage.InputTokens)
	}
}

func TestStreamOpenAIToAnthropic_ToolCall(t *testing.T) {
	toolCallStop := "tool_calls"
	idx := 0

	chunk1 := models.OpenAIStreamChunk{
		ID:    "chatcmpl-2",
		Model: "gpt-4",
		Choices: []models.OpenAIStreamChoice{
			{Index: 0, Delta: models.OpenAIMessage{
				ToolCalls: []models.OpenAIToolCall{
					{ID: "call_abc", Index: &idx, Function: models.OpenAIFunctionCall{Name: "get_weather", Arguments: ""}},
				},
			}},
		},
	}
	chunk2 := models.OpenAIStreamChunk{
		ID:    "chatcmpl-2",
		Model: "gpt-4",
		Choices: []models.OpenAIStreamChoice{
			{Index: 0, Delta: models.OpenAIMessage{
				ToolCalls: []models.OpenAIToolCall{
					{Index: &idx, Function: models.OpenAIFunctionCall{Arguments: `{"loc`}},
				},
			}},
		},
	}
	chunk3 := models.OpenAIStreamChunk{
		ID:    "chatcmpl-2",
		Model: "gpt-4",
		Choices: []models.OpenAIStreamChoice{
			{Index: 0, Delta: models.OpenAIMessage{
				ToolCalls: []models.OpenAIToolCall{
					{Index: &idx, Function: models.OpenAIFunctionCall{Arguments: `ation":"NYC"}`}},
				},
			}},
		},
	}
	chunk4 := models.OpenAIStreamChunk{
		ID:    "chatcmpl-2",
		Model: "gpt-4",
		Choices: []models.OpenAIStreamChoice{
			{Index: 0, Delta: models.OpenAIMessage{}, FinishReason: &toolCallStop},
		},
	}

	body := buildSSEStream(
		mustMarshal(t, chunk1),
		mustMarshal(t, chunk2),
		mustMarshal(t, chunk3),
		mustMarshal(t, chunk4),
		"[DONE]",
	)

	w := httptest.NewRecorder()
	StreamOpenAIToAnthropic(w, body, "claude-3-sonnet", "req-456")

	events := parseSSEEvents(w.Body.String())

	expectedTypes := []string{
		"message_start",
		"content_block_start",
		"content_block_delta",
		"content_block_delta",
		"content_block_stop",
		"message_delta",
		"message_stop",
	}

	if len(events) != len(expectedTypes) {
		t.Fatalf("got %d events, want %d\nevents: %+v\nraw:\n%s", len(events), len(expectedTypes), events, w.Body.String())
	}

	for i, exp := range expectedTypes {
		if events[i].Event != exp {
			t.Errorf("event[%d].Event = %q, want %q", i, events[i].Event, exp)
		}
	}

	var cbStart models.AnthropicStreamEvent
	if err := json.Unmarshal([]byte(events[1].Data), &cbStart); err != nil {
		t.Fatalf("unmarshal content_block_start: %v", err)
	}
	if cbStart.ContentBlock == nil {
		t.Fatal("content_block_start has nil content_block")
	}
	if cbStart.ContentBlock.Type != "tool_use" {
		t.Errorf("content_block type = %q, want %q", cbStart.ContentBlock.Type, "tool_use")
	}
	if cbStart.ContentBlock.ID != "call_abc" {
		t.Errorf("content_block id = %q, want %q", cbStart.ContentBlock.ID, "call_abc")
	}
	if cbStart.ContentBlock.Name != "get_weather" {
		t.Errorf("content_block name = %q, want %q", cbStart.ContentBlock.Name, "get_weather")
	}
	if string(cbStart.ContentBlock.Input) != "{}" {
		t.Errorf("content_block input = %q, want %q", string(cbStart.ContentBlock.Input), "{}")
	}

	var delta1 models.AnthropicStreamEvent
	if err := json.Unmarshal([]byte(events[2].Data), &delta1); err != nil {
		t.Fatalf("unmarshal content_block_delta: %v", err)
	}
	if delta1.Delta == nil || delta1.Delta.Type != "input_json_delta" {
		t.Errorf("delta type = %v, want input_json_delta", delta1.Delta)
	}
	if delta1.Delta.PartialJSON != `{"loc` {
		t.Errorf("delta partial_json = %q, want %q", delta1.Delta.PartialJSON, `{"loc`)
	}

	var msgDelta models.AnthropicStreamEvent
	if err := json.Unmarshal([]byte(events[5].Data), &msgDelta); err != nil {
		t.Fatalf("unmarshal message_delta: %v", err)
	}
	if msgDelta.Delta == nil || msgDelta.Delta.StopReason != "tool_use" {
		t.Errorf("message_delta stop_reason = %q, want %q", msgDelta.Delta.StopReason, "tool_use")
	}
}

func TestStreamOpenAIToAnthropic_MultipleToolCalls(t *testing.T) {
	toolCallStop := "tool_calls"
	idx0, idx1 := 0, 1

	chunk1 := models.OpenAIStreamChunk{
		ID: "chatcmpl-3", Model: "gpt-4",
		Choices: []models.OpenAIStreamChoice{{Index: 0, Delta: models.OpenAIMessage{
			ToolCalls: []models.OpenAIToolCall{
				{ID: "call_1", Index: &idx0, Function: models.OpenAIFunctionCall{Name: "delegate_task", Arguments: ""}},
			},
		}}},
	}
	chunk2 := models.OpenAIStreamChunk{
		ID: "chatcmpl-3", Model: "gpt-4",
		Choices: []models.OpenAIStreamChoice{{Index: 0, Delta: models.OpenAIMessage{
			ToolCalls: []models.OpenAIToolCall{
				{Index: &idx0, Function: models.OpenAIFunctionCall{Arguments: `{"agent":"researcher"}`}},
			},
		}}},
	}
	chunk3 := models.OpenAIStreamChunk{
		ID: "chatcmpl-3", Model: "gpt-4",
		Choices: []models.OpenAIStreamChoice{{Index: 0, Delta: models.OpenAIMessage{
			ToolCalls: []models.OpenAIToolCall{
				{ID: "call_2", Index: &idx1, Function: models.OpenAIFunctionCall{Name: "wait_for_tasks", Arguments: ""}},
			},
		}}},
	}
	chunk4 := models.OpenAIStreamChunk{
		ID: "chatcmpl-3", Model: "gpt-4",
		Choices: []models.OpenAIStreamChoice{{Index: 0, Delta: models.OpenAIMessage{
			ToolCalls: []models.OpenAIToolCall{
				{Index: &idx1, Function: models.OpenAIFunctionCall{Arguments: `{}`}},
			},
		}}},
	}
	chunk5 := models.OpenAIStreamChunk{
		ID: "chatcmpl-3", Model: "gpt-4",
		Choices: []models.OpenAIStreamChoice{{Index: 0, Delta: models.OpenAIMessage{}, FinishReason: &toolCallStop}},
	}

	body := buildSSEStream(
		mustMarshal(t, chunk1), mustMarshal(t, chunk2),
		mustMarshal(t, chunk3), mustMarshal(t, chunk4),
		mustMarshal(t, chunk5), "[DONE]",
	)

	w := httptest.NewRecorder()
	StreamOpenAIToAnthropic(w, body, "claude-opus-4.6-fast", "req-789")
	events := parseSSEEvents(w.Body.String())

	expectedTypes := []string{
		"message_start",
		"content_block_start",
		"content_block_delta",
		"content_block_start",
		"content_block_delta",
		"content_block_stop",
		"content_block_stop",
		"message_delta",
		"message_stop",
	}

	if len(events) != len(expectedTypes) {
		t.Fatalf("got %d events, want %d\nevents: %+v\nraw:\n%s", len(events), len(expectedTypes), events, w.Body.String())
	}

	for i, exp := range expectedTypes {
		if events[i].Event != exp {
			t.Errorf("event[%d].Event = %q, want %q", i, events[i].Event, exp)
		}
	}

	var cb1 models.AnthropicStreamEvent
	if err := json.Unmarshal([]byte(events[1].Data), &cb1); err != nil {
		t.Fatalf("unmarshal first tool block: %v", err)
	}
	if cb1.ContentBlock == nil || cb1.ContentBlock.Type != "tool_use" || cb1.ContentBlock.ID != "call_1" || cb1.ContentBlock.Name != "delegate_task" {
		t.Errorf("first tool block = %+v, want tool_use call_1 delegate_task", cb1.ContentBlock)
	}
	if cb1.Index == nil || *cb1.Index != 0 {
		t.Errorf("first tool block index = %v, want 0", cb1.Index)
	}

	var cb2 models.AnthropicStreamEvent
	if err := json.Unmarshal([]byte(events[3].Data), &cb2); err != nil {
		t.Fatalf("unmarshal second tool block: %v", err)
	}
	if cb2.ContentBlock == nil || cb2.ContentBlock.Type != "tool_use" || cb2.ContentBlock.ID != "call_2" || cb2.ContentBlock.Name != "wait_for_tasks" {
		t.Errorf("second tool block = %+v, want tool_use call_2 wait_for_tasks", cb2.ContentBlock)
	}
	if cb2.Index == nil || *cb2.Index != 1 {
		t.Errorf("second tool block index = %v, want 1", cb2.Index)
	}

	var d1, d2 models.AnthropicStreamEvent
	if err := json.Unmarshal([]byte(events[2].Data), &d1); err != nil {
		t.Fatalf("unmarshal first arg delta: %v", err)
	}
	if err := json.Unmarshal([]byte(events[4].Data), &d2); err != nil {
		t.Fatalf("unmarshal second arg delta: %v", err)
	}
	if d1.Index == nil || *d1.Index != 0 {
		t.Errorf("first arg delta index = %v, want 0", d1.Index)
	}
	if d2.Index == nil || *d2.Index != 1 {
		t.Errorf("second arg delta index = %v, want 1", d2.Index)
	}

	var stop1, stop2 models.AnthropicStreamEvent
	if err := json.Unmarshal([]byte(events[5].Data), &stop1); err != nil {
		t.Fatalf("unmarshal first tool stop: %v", err)
	}
	if err := json.Unmarshal([]byte(events[6].Data), &stop2); err != nil {
		t.Fatalf("unmarshal second tool stop: %v", err)
	}
	if stop1.Index == nil || *stop1.Index != 0 {
		t.Errorf("first tool stop index = %v, want 0", stop1.Index)
	}
	if stop2.Index == nil || *stop2.Index != 1 {
		t.Errorf("second tool stop index = %v, want 1", stop2.Index)
	}

	var msgDelta models.AnthropicStreamEvent
	if err := json.Unmarshal([]byte(events[7].Data), &msgDelta); err != nil {
		t.Fatalf("unmarshal message_delta: %v", err)
	}
	if msgDelta.Delta == nil || msgDelta.Delta.StopReason != "tool_use" {
		t.Errorf("message_delta stop_reason = %q, want %q", msgDelta.Delta.StopReason, "tool_use")
	}
}

func TestStreamOpenAIToAnthropic_InterleavedParallelToolCalls(t *testing.T) {
	toolCallStop := "tool_calls"
	idx0, idx1 := 0, 1

	chunk1 := models.OpenAIStreamChunk{
		ID: "chatcmpl-interleaved", Model: "gpt-4",
		Choices: []models.OpenAIStreamChoice{{Index: 0, Delta: models.OpenAIMessage{
			ToolCalls: []models.OpenAIToolCall{
				{ID: "call_1", Index: &idx0, Function: models.OpenAIFunctionCall{Name: "delegate_task"}},
			},
		}}},
	}
	chunk2 := models.OpenAIStreamChunk{
		ID: "chatcmpl-interleaved", Model: "gpt-4",
		Choices: []models.OpenAIStreamChoice{{Index: 0, Delta: models.OpenAIMessage{
			ToolCalls: []models.OpenAIToolCall{
				{ID: "call_2", Index: &idx1, Function: models.OpenAIFunctionCall{Name: "wait_for_tasks"}},
			},
		}}},
	}
	chunk3 := models.OpenAIStreamChunk{
		ID: "chatcmpl-interleaved", Model: "gpt-4",
		Choices: []models.OpenAIStreamChoice{{Index: 0, Delta: models.OpenAIMessage{
			ToolCalls: []models.OpenAIToolCall{
				{Index: &idx0, Function: models.OpenAIFunctionCall{Arguments: `{"agent":"researcher"}`}},
			},
		}}},
	}
	chunk4 := models.OpenAIStreamChunk{
		ID: "chatcmpl-interleaved", Model: "gpt-4",
		Choices: []models.OpenAIStreamChoice{{Index: 0, Delta: models.OpenAIMessage{
			ToolCalls: []models.OpenAIToolCall{
				{Index: &idx1, Function: models.OpenAIFunctionCall{Arguments: `{"ids":["call_1"]}`}},
			},
		}}},
	}
	chunk5 := models.OpenAIStreamChunk{
		ID: "chatcmpl-interleaved", Model: "gpt-4",
		Choices: []models.OpenAIStreamChoice{{Index: 0, Delta: models.OpenAIMessage{}, FinishReason: &toolCallStop}},
	}

	body := buildSSEStream(
		mustMarshal(t, chunk1),
		mustMarshal(t, chunk2),
		mustMarshal(t, chunk3),
		mustMarshal(t, chunk4),
		mustMarshal(t, chunk5),
		"[DONE]",
	)

	w := httptest.NewRecorder()
	StreamOpenAIToAnthropic(w, body, "claude-opus-4.6-fast", "req-interleaved")
	events := parseSSEEvents(w.Body.String())

	expectedTypes := []string{
		"message_start",
		"content_block_start",
		"content_block_start",
		"content_block_delta",
		"content_block_delta",
		"content_block_stop",
		"content_block_stop",
		"message_delta",
		"message_stop",
	}

	if len(events) != len(expectedTypes) {
		t.Fatalf("got %d events, want %d\nevents: %+v\nraw:\n%s", len(events), len(expectedTypes), events, w.Body.String())
	}

	for i, exp := range expectedTypes {
		if events[i].Event != exp {
			t.Errorf("event[%d].Event = %q, want %q", i, events[i].Event, exp)
		}
	}

	var start1, start2, delta1, delta2, stop1, stop2 models.AnthropicStreamEvent
	if err := json.Unmarshal([]byte(events[1].Data), &start1); err != nil {
		t.Fatalf("unmarshal first start: %v", err)
	}
	if err := json.Unmarshal([]byte(events[2].Data), &start2); err != nil {
		t.Fatalf("unmarshal second start: %v", err)
	}
	if err := json.Unmarshal([]byte(events[3].Data), &delta1); err != nil {
		t.Fatalf("unmarshal first delta: %v", err)
	}
	if err := json.Unmarshal([]byte(events[4].Data), &delta2); err != nil {
		t.Fatalf("unmarshal second delta: %v", err)
	}
	if err := json.Unmarshal([]byte(events[5].Data), &stop1); err != nil {
		t.Fatalf("unmarshal first stop: %v", err)
	}
	if err := json.Unmarshal([]byte(events[6].Data), &stop2); err != nil {
		t.Fatalf("unmarshal second stop: %v", err)
	}

	if start1.Index == nil || *start1.Index != 0 {
		t.Errorf("first start index = %v, want 0", start1.Index)
	}
	if start2.Index == nil || *start2.Index != 1 {
		t.Errorf("second start index = %v, want 1", start2.Index)
	}
	if delta1.Index == nil || *delta1.Index != 0 {
		t.Errorf("first delta index = %v, want 0", delta1.Index)
	}
	if delta2.Index == nil || *delta2.Index != 1 {
		t.Errorf("second delta index = %v, want 1", delta2.Index)
	}
	if stop1.Index == nil || *stop1.Index != 0 {
		t.Errorf("first stop index = %v, want 0", stop1.Index)
	}
	if stop2.Index == nil || *stop2.Index != 1 {
		t.Errorf("second stop index = %v, want 1", stop2.Index)
	}
}

func TestStreamOpenAIToAnthropic_TextAfterToolCall(t *testing.T) {
	stop := "stop"
	idx0 := 0

	chunk1 := models.OpenAIStreamChunk{
		ID: "chatcmpl-tool-text", Model: "gpt-4",
		Choices: []models.OpenAIStreamChoice{{Index: 0, Delta: models.OpenAIMessage{
			ToolCalls: []models.OpenAIToolCall{
				{ID: "call_1", Index: &idx0, Function: models.OpenAIFunctionCall{Name: "get_weather"}},
			},
		}}},
	}
	chunk2 := models.OpenAIStreamChunk{
		ID: "chatcmpl-tool-text", Model: "gpt-4",
		Choices: []models.OpenAIStreamChoice{{Index: 0, Delta: models.OpenAIMessage{
			ToolCalls: []models.OpenAIToolCall{
				{Index: &idx0, Function: models.OpenAIFunctionCall{Arguments: `{"location":"NYC"}`}},
			},
		}}},
	}
	chunk3 := models.OpenAIStreamChunk{
		ID: "chatcmpl-tool-text", Model: "gpt-4",
		Choices: []models.OpenAIStreamChoice{{Index: 0, Delta: models.OpenAIMessage{
			Content: json.RawMessage(`"Done."`),
		}}},
	}
	chunk4 := models.OpenAIStreamChunk{
		ID: "chatcmpl-tool-text", Model: "gpt-4",
		Choices: []models.OpenAIStreamChoice{{Index: 0, Delta: models.OpenAIMessage{}, FinishReason: &stop}},
	}

	body := buildSSEStream(
		mustMarshal(t, chunk1),
		mustMarshal(t, chunk2),
		mustMarshal(t, chunk3),
		mustMarshal(t, chunk4),
		"[DONE]",
	)

	w := httptest.NewRecorder()
	StreamOpenAIToAnthropic(w, body, "claude-opus-4.6-fast", "req-tool-text")
	events := parseSSEEvents(w.Body.String())

	expectedTypes := []string{
		"message_start",
		"content_block_start",
		"content_block_delta",
		"content_block_stop",
		"content_block_start",
		"content_block_delta",
		"content_block_stop",
		"message_delta",
		"message_stop",
	}

	if len(events) != len(expectedTypes) {
		t.Fatalf("got %d events, want %d\nevents: %+v\nraw:\n%s", len(events), len(expectedTypes), events, w.Body.String())
	}

	for i, exp := range expectedTypes {
		if events[i].Event != exp {
			t.Errorf("event[%d].Event = %q, want %q", i, events[i].Event, exp)
		}
	}

	var toolStart, toolStop, textStart, textDelta, textStop models.AnthropicStreamEvent
	if err := json.Unmarshal([]byte(events[1].Data), &toolStart); err != nil {
		t.Fatalf("unmarshal tool start: %v", err)
	}
	if err := json.Unmarshal([]byte(events[3].Data), &toolStop); err != nil {
		t.Fatalf("unmarshal tool stop: %v", err)
	}
	if err := json.Unmarshal([]byte(events[4].Data), &textStart); err != nil {
		t.Fatalf("unmarshal text start: %v", err)
	}
	if err := json.Unmarshal([]byte(events[5].Data), &textDelta); err != nil {
		t.Fatalf("unmarshal text delta: %v", err)
	}
	if err := json.Unmarshal([]byte(events[6].Data), &textStop); err != nil {
		t.Fatalf("unmarshal text stop: %v", err)
	}

	if toolStart.Index == nil || *toolStart.Index != 0 {
		t.Errorf("tool start index = %v, want 0", toolStart.Index)
	}
	if toolStop.Index == nil || *toolStop.Index != 0 {
		t.Errorf("tool stop index = %v, want 0", toolStop.Index)
	}
	if textStart.Index == nil || *textStart.Index != 1 {
		t.Errorf("text start index = %v, want 1", textStart.Index)
	}
	if textStart.ContentBlock == nil || textStart.ContentBlock.Type != "text" {
		t.Errorf("text start content block = %+v, want text", textStart.ContentBlock)
	}
	if textDelta.Index == nil || *textDelta.Index != 1 {
		t.Errorf("text delta index = %v, want 1", textDelta.Index)
	}
	if textDelta.Delta == nil || textDelta.Delta.Text != "Done." {
		t.Errorf("text delta = %+v, want Done.", textDelta.Delta)
	}
	if textStop.Index == nil || *textStop.Index != 1 {
		t.Errorf("text stop index = %v, want 1", textStop.Index)
	}
}

func TestConvertFinishReason(t *testing.T) {
	tests := []struct {
		name   string
		input  string
		expect string
	}{
		{"stop", "stop", "end_turn"},
		{"length", "length", "max_tokens"},
		{"tool_calls", "tool_calls", "tool_use"},
		{"content_filter", "content_filter", "end_turn"},
		{"function_call", "function_call", "tool_use"},
		{"unknown", "unknown_reason", "end_turn"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := convertFinishReason(tt.input)
			if got != tt.expect {
				t.Errorf("convertFinishReason(%q) = %q, want %q", tt.input, got, tt.expect)
			}
		})
	}
}

func TestStreamMessageDeltaNoTypeField(t *testing.T) {
	finishReason := "stop"
	body := buildSSEStream(
		`{"id":"1","choices":[{"index":0,"delta":{"content":"Hi"},"finish_reason":null}]}`,
		`{"id":"1","choices":[{"index":0,"delta":{},"finish_reason":"`+finishReason+`"}],"usage":{"prompt_tokens":5,"completion_tokens":2,"total_tokens":7}}`,
		"[DONE]",
	)
	w := httptest.NewRecorder()
	StreamOpenAIToAnthropic(w, body, "claude-test", "msg_test")
	events := parseSSEEvents(w.Body.String())

	var found bool
	for _, evt := range events {
		if evt.Event == "message_delta" {
			found = true
			var raw map[string]json.RawMessage
			if err := json.Unmarshal([]byte(evt.Data), &raw); err != nil {
				t.Fatalf("unmarshal event data: %v", err)
			}
			var delta map[string]json.RawMessage
			if err := json.Unmarshal(raw["delta"], &delta); err != nil {
				t.Fatalf("unmarshal delta: %v", err)
			}
			if _, hasType := delta["type"]; hasType {
				t.Error("message_delta delta should not have a 'type' field")
			}
			if _, hasStopReason := delta["stop_reason"]; !hasStopReason {
				t.Error("message_delta delta should have 'stop_reason' field")
			}
			break
		}
	}
	if !found {
		t.Fatal("did not find message_delta event")
	}
}

func TestAnthropicResponseJSONShape(t *testing.T) {
	resp := &models.OpenAIResponse{
		ID:      "chatcmpl-abc",
		Created: 1000,
		Choices: []models.OpenAIChoice{
			{
				Index:        0,
				Message:      models.OpenAIMessage{Role: "assistant", Content: json.RawMessage(`"Hello"`)},
				FinishReason: strPtr("stop"),
			},
		},
		Usage: &models.OpenAIUsage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15},
	}
	got := TranslateOpenAIToAnthropic(resp, "claude-sonnet-4")

	b, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	requiredFields := []string{"id", "type", "role", "content", "model", "stop_reason", "usage"}
	for _, f := range requiredFields {
		if _, ok := raw[f]; !ok {
			t.Errorf("missing required field %q in response", f)
		}
	}

	var typ string
	if err := json.Unmarshal(raw["type"], &typ); err != nil {
		t.Fatalf("unmarshal type: %v", err)
	}
	if typ != "message" {
		t.Errorf("type = %q, want %q", typ, "message")
	}

	var role string
	if err := json.Unmarshal(raw["role"], &role); err != nil {
		t.Fatalf("unmarshal role: %v", err)
	}
	if role != "assistant" {
		t.Errorf("role = %q, want %q", role, "assistant")
	}

	var content []json.RawMessage
	if err := json.Unmarshal(raw["content"], &content); err != nil {
		t.Fatalf("content is not an array: %v", err)
	}
	if len(content) != 1 {
		t.Fatalf("expected 1 content block, got %d", len(content))
	}

	var block map[string]json.RawMessage
	if err := json.Unmarshal(content[0], &block); err != nil {
		t.Fatalf("unmarshal content block: %v", err)
	}
	if _, ok := block["type"]; !ok {
		t.Error("content block missing 'type' field")
	}
	if _, ok := block["text"]; !ok {
		t.Error("text content block missing 'text' field")
	}

	var usage map[string]json.RawMessage
	if err := json.Unmarshal(raw["usage"], &usage); err != nil {
		t.Fatalf("unmarshal usage: %v", err)
	}
	if _, ok := usage["input_tokens"]; !ok {
		t.Error("usage missing 'input_tokens'")
	}
	if _, ok := usage["output_tokens"]; !ok {
		t.Error("usage missing 'output_tokens'")
	}
}

func TestAnthropicStreamEventShapes(t *testing.T) {
	stop := "stop"
	chunk1 := models.OpenAIStreamChunk{
		ID: "1", Model: "gpt-4",
		Choices: []models.OpenAIStreamChoice{{
			Index: 0,
			Delta: models.OpenAIMessage{Content: json.RawMessage(`"Hello"`)},
		}},
	}
	chunk2 := models.OpenAIStreamChunk{
		ID: "1", Model: "gpt-4",
		Choices: []models.OpenAIStreamChoice{{
			Index:        0,
			Delta:        models.OpenAIMessage{},
			FinishReason: &stop,
		}},
		Usage: &models.OpenAIUsage{PromptTokens: 10, CompletionTokens: 3, TotalTokens: 13},
	}

	body := buildSSEStream(mustMarshal(t, chunk1), mustMarshal(t, chunk2), "[DONE]")
	w := httptest.NewRecorder()
	StreamOpenAIToAnthropic(w, body, "claude-sonnet-4", "msg_123")
	events := parseSSEEvents(w.Body.String())

	for _, evt := range events {
		var raw map[string]json.RawMessage
		if err := json.Unmarshal([]byte(evt.Data), &raw); err != nil {
			t.Fatalf("event %q: unmarshal failed: %v", evt.Event, err)
		}

		if _, ok := raw["type"]; !ok {
			t.Errorf("event %q missing 'type' field", evt.Event)
		}

		switch evt.Event {
		case "message_start":
			if _, ok := raw["message"]; !ok {
				t.Error("message_start missing 'message' field")
			}
			var msg map[string]json.RawMessage
			if err := json.Unmarshal(raw["message"], &msg); err != nil {
				t.Fatalf("message_start.message unmarshal failed: %v", err)
			}
			for _, f := range []string{"id", "type", "role", "model", "content", "usage"} {
				if _, ok := msg[f]; !ok {
					t.Errorf("message_start.message missing '%s'", f)
				}
			}

		case "content_block_start":
			if _, ok := raw["index"]; !ok {
				t.Error("content_block_start missing 'index'")
			}
			if _, ok := raw["content_block"]; !ok {
				t.Error("content_block_start missing 'content_block'")
			}

		case "content_block_delta":
			if _, ok := raw["index"]; !ok {
				t.Error("content_block_delta missing 'index'")
			}
			if _, ok := raw["delta"]; !ok {
				t.Error("content_block_delta missing 'delta'")
			}
			var delta map[string]json.RawMessage
			if err := json.Unmarshal(raw["delta"], &delta); err != nil {
				t.Fatalf("content_block_delta.delta unmarshal failed: %v", err)
			}
			if _, ok := delta["type"]; !ok {
				t.Error("content_block_delta.delta missing 'type'")
			}

		case "content_block_stop":
			if _, ok := raw["index"]; !ok {
				t.Error("content_block_stop missing 'index'")
			}

		case "message_delta":
			if _, ok := raw["delta"]; !ok {
				t.Error("message_delta missing 'delta'")
			}
			var delta map[string]json.RawMessage
			if err := json.Unmarshal(raw["delta"], &delta); err != nil {
				t.Fatalf("message_delta.delta unmarshal failed: %v", err)
			}
			if _, hasType := delta["type"]; hasType {
				t.Error("message_delta.delta should NOT have 'type' field")
			}
			if _, ok := delta["stop_reason"]; !ok {
				t.Error("message_delta.delta missing 'stop_reason'")
			}

		case "message_stop":
		}
	}
}

func TestAnthropicRequestDeserialization(t *testing.T) {
	reqJSON := `{
		"model": "claude-sonnet-4-20250514",
		"max_tokens": 1024,
		"messages": [{"role": "user", "content": "Hello"}],
		"system": "You are helpful",
		"stream": false,
		"stop_sequences": ["STOP"],
		"temperature": 0.7,
		"top_p": 0.9,
		"top_k": 40,
		"metadata": {"user_id": "user-123"},
		"thinking": {"type": "enabled", "budget_tokens": 2000},
		"service_tier": "auto",
		"inference_geo": "us",
		"output_config": {"effort": "high"},
		"tools": [{"name": "get_weather", "description": "Get weather", "input_schema": {"type": "object"}}],
		"tool_choice": {"type": "auto"}
	}`

	var req models.AnthropicRequest
	if err := json.Unmarshal([]byte(reqJSON), &req); err != nil {
		t.Fatalf("failed to deserialize full Anthropic request: %v", err)
	}

	if req.Model != "claude-sonnet-4-20250514" {
		t.Errorf("model = %q", req.Model)
	}
	if req.MaxTokens == nil || *req.MaxTokens != 1024 {
		t.Errorf("max_tokens = %v", req.MaxTokens)
	}
	if req.ServiceTier != "auto" {
		t.Errorf("service_tier = %q, want %q", req.ServiceTier, "auto")
	}
	if req.InferenceGeo != "us" {
		t.Errorf("inference_geo = %q, want %q", req.InferenceGeo, "us")
	}
	if req.OutputConfig == nil || req.OutputConfig.Effort != "high" {
		t.Errorf("output_config.effort = %v", req.OutputConfig)
	}
	if req.Thinking == nil || req.Thinking.Type != "enabled" || req.Thinking.BudgetTokens == nil || *req.Thinking.BudgetTokens != 2000 {
		t.Errorf("thinking = %v", req.Thinking)
	}

	oai, err := TranslateAnthropicToOpenAI(&req)
	if err != nil {
		t.Fatalf("translation error: %v", err)
	}
	if oai.Model != "claude-sonnet-4" {
		t.Errorf("translated model = %q, want %q", oai.Model, "claude-sonnet-4")
	}
}

func TestAnthropicRequestDisabledThinking(t *testing.T) {
	reqJSON := `{
		"model": "claude-sonnet-4",
		"max_tokens": 1024,
		"messages": [{"role": "user", "content": "Hi"}],
		"thinking": {"type": "disabled"}
	}`
	var req models.AnthropicRequest
	if err := json.Unmarshal([]byte(reqJSON), &req); err != nil {
		t.Fatalf("deserialize: %v", err)
	}
	if req.Thinking == nil || req.Thinking.Type != "disabled" {
		t.Errorf("thinking.type = %v, want disabled", req.Thinking)
	}
	if req.Thinking.BudgetTokens != nil {
		t.Errorf("thinking.budget_tokens should be nil for disabled, got %v", *req.Thinking.BudgetTokens)
	}
}

func TestAnthropicRequestAdaptiveThinking(t *testing.T) {
	reqJSON := `{
		"model": "claude-opus-4.6",
		"max_tokens": 1024,
		"messages": [{"role": "user", "content": "Hi"}],
		"thinking": {"type": "adaptive"}
	}`
	var req models.AnthropicRequest
	if err := json.Unmarshal([]byte(reqJSON), &req); err != nil {
		t.Fatalf("deserialize: %v", err)
	}
	if req.Thinking == nil || req.Thinking.Type != "adaptive" {
		t.Errorf("thinking.type = %v, want adaptive", req.Thinking)
	}
	if req.Thinking.BudgetTokens != nil {
		t.Errorf("thinking.budget_tokens should be nil for adaptive, got %v", *req.Thinking.BudgetTokens)
	}
}

func TestAnthropicErrorShape(t *testing.T) {
	w := httptest.NewRecorder()
	writeAnthropicError(w, 400, "invalid_request_error", "test error")

	var raw map[string]json.RawMessage
	if err := json.Unmarshal(w.Body.Bytes(), &raw); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	var typ string
	if err := json.Unmarshal(raw["type"], &typ); err != nil {
		t.Fatalf("type field unmarshal: %v", err)
	}
	if typ != "error" {
		t.Errorf("type = %q, want %q", typ, "error")
	}

	var errObj map[string]string
	if err := json.Unmarshal(raw["error"], &errObj); err != nil {
		t.Fatalf("error field unmarshal: %v", err)
	}
	if errObj["type"] != "invalid_request_error" {
		t.Errorf("error.type = %q, want %q", errObj["type"], "invalid_request_error")
	}
	if errObj["message"] != "test error" {
		t.Errorf("error.message = %q, want %q", errObj["message"], "test error")
	}
}

func TestToolChoiceNone(t *testing.T) {
	req := &models.AnthropicRequest{
		Model:      "claude-sonnet-4",
		MaxTokens:  intPtr(100),
		Messages:   []models.AnthropicMessage{{Role: "user", Content: json.RawMessage(`"Hi"`)}},
		ToolChoice: &models.AnthropicToolChoice{Type: "none"},
	}
	got, err := TranslateAnthropicToOpenAI(req)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var val string
	if err := json.Unmarshal(got.ToolChoice, &val); err != nil {
		t.Fatalf("tool_choice not a string: %v", err)
	}
	if val != "none" {
		t.Errorf("tool_choice = %q, want %q", val, "none")
	}
}

func TestStreamOpenAIToAnthropicWithFinalResponse_CapturesStreamedToolCalls(t *testing.T) {
	idx0 := 0
	finishReason := "tool_calls"
	chunks := []models.OpenAIStreamChunk{
		{
			ID:      "chatcmpl-tool-1",
			Object:  "chat.completion.chunk",
			Created: 1700000000,
			Model:   "gpt-4",
			Choices: []models.OpenAIStreamChoice{{
				Index: 0,
				Delta: models.OpenAIMessage{Role: "assistant"},
			}},
		},
		{
			ID:    "chatcmpl-tool-1",
			Model: "gpt-4",
			Choices: []models.OpenAIStreamChoice{{
				Index: 0,
				Delta: models.OpenAIMessage{
					ToolCalls: []models.OpenAIToolCall{{
						ID:    "call_shell_1",
						Index: &idx0,
						Type:  "function",
						Function: models.OpenAIFunctionCall{
							Name:      "shell_command",
							Arguments: "",
						},
					}},
				},
			}},
		},
		{
			ID:    "chatcmpl-tool-1",
			Model: "gpt-4",
			Choices: []models.OpenAIStreamChoice{{
				Index: 0,
				Delta: models.OpenAIMessage{
					ToolCalls: []models.OpenAIToolCall{{
						Index: &idx0,
						Function: models.OpenAIFunctionCall{
							Arguments: `{"command":"grep `,
						},
					}},
				},
			}},
		},
		{
			ID:    "chatcmpl-tool-1",
			Model: "gpt-4",
			Choices: []models.OpenAIStreamChoice{{
				Index: 0,
				Delta: models.OpenAIMessage{
					ToolCalls: []models.OpenAIToolCall{{
						Index: &idx0,
						Function: models.OpenAIFunctionCall{
							Arguments: `foo big.log"}`,
						},
					}},
				},
			}},
		},
		{
			ID:    "chatcmpl-tool-1",
			Model: "gpt-4",
			Choices: []models.OpenAIStreamChoice{{
				Index:        0,
				Delta:        models.OpenAIMessage{},
				FinishReason: &finishReason,
			}},
			Usage: &models.OpenAIUsage{
				PromptTokens:     12,
				CompletionTokens: 8,
				TotalTokens:      20,
			},
		},
	}

	body := buildSSEStream(
		mustMarshal(t, chunks[0]),
		mustMarshal(t, chunks[1]),
		mustMarshal(t, chunks[2]),
		mustMarshal(t, chunks[3]),
		mustMarshal(t, chunks[4]),
		"[DONE]",
	)

	var captured *models.OpenAIResponse
	w := httptest.NewRecorder()
	StreamOpenAIToAnthropicWithFinalResponse(w, body, "claude-sonnet-4", "msg_tool_1", nil, func(resp *models.OpenAIResponse) {
		captured = resp
	})

	if captured == nil {
		t.Fatalf("expected final response callback")
	}
	if captured.ID != "chatcmpl-tool-1" {
		t.Fatalf("ID = %q, want chatcmpl-tool-1", captured.ID)
	}
	if len(captured.Choices) != 1 {
		t.Fatalf("expected 1 choice, got %d", len(captured.Choices))
	}

	choice := captured.Choices[0]
	if choice.Message.Role != "assistant" {
		t.Fatalf("message role = %q, want assistant", choice.Message.Role)
	}
	if choice.FinishReason == nil || *choice.FinishReason != "tool_calls" {
		t.Fatalf("finish_reason = %v, want tool_calls", choice.FinishReason)
	}
	if len(choice.Message.ToolCalls) != 1 {
		t.Fatalf("expected 1 tool call, got %d", len(choice.Message.ToolCalls))
	}

	call := choice.Message.ToolCalls[0]
	if call.ID != "call_shell_1" {
		t.Fatalf("tool call id = %q, want call_shell_1", call.ID)
	}
	if call.Type != "function" {
		t.Fatalf("tool call type = %q, want function", call.Type)
	}
	if call.Function.Name != "shell_command" {
		t.Fatalf("function name = %q, want shell_command", call.Function.Name)
	}
	if call.Function.Arguments != `{"command":"grep foo big.log"}` {
		t.Fatalf("function arguments = %q", call.Function.Arguments)
	}

	if captured.Usage == nil {
		t.Fatalf("expected usage")
	}
	if captured.Usage.PromptTokens != 12 || captured.Usage.CompletionTokens != 8 || captured.Usage.TotalTokens != 20 {
		t.Fatalf("usage = %+v, want prompt=12 completion=8 total=20", captured.Usage)
	}
}

func TestAggregateStreamToResponse_ParallelToolCalls(t *testing.T) {
	idx0, idx1 := 0, 1
	chunks := []models.OpenAIStreamChunk{
		{ID: "c1", Created: 1700000000, Model: "gpt-4", Choices: []models.OpenAIStreamChoice{{Index: 0, Delta: models.OpenAIMessage{Content: json.RawMessage(`"I'll delegate"`)}}}},
		{ID: "c1", Model: "gpt-4", Choices: []models.OpenAIStreamChoice{{Index: 0, Delta: models.OpenAIMessage{ToolCalls: []models.OpenAIToolCall{{ID: "call_1", Index: &idx0, Type: "function", Function: models.OpenAIFunctionCall{Name: "delegate_task", Arguments: ""}}}}}}},
		{ID: "c1", Model: "gpt-4", Choices: []models.OpenAIStreamChoice{{Index: 0, Delta: models.OpenAIMessage{ToolCalls: []models.OpenAIToolCall{{Index: &idx0, Function: models.OpenAIFunctionCall{Arguments: `{"agent":"r"}`}}}}}}},
		{ID: "c1", Model: "gpt-4", Choices: []models.OpenAIStreamChoice{{Index: 0, Delta: models.OpenAIMessage{ToolCalls: []models.OpenAIToolCall{{ID: "call_2", Index: &idx1, Type: "function", Function: models.OpenAIFunctionCall{Name: "wait", Arguments: ""}}}}}}},
		{ID: "c1", Model: "gpt-4", Choices: []models.OpenAIStreamChoice{{Index: 0, Delta: models.OpenAIMessage{ToolCalls: []models.OpenAIToolCall{{Index: &idx1, Function: models.OpenAIFunctionCall{Arguments: `{}`}}}}}}},
		{ID: "c1", Model: "gpt-4", Choices: []models.OpenAIStreamChoice{{Index: 0, Delta: models.OpenAIMessage{}, FinishReason: strPtr("tool_calls")}}, Usage: &models.OpenAIUsage{PromptTokens: 42, CompletionTokens: 17, TotalTokens: 59}},
	}

	body := buildSSEStream(append(
		func() []string {
			var s []string
			for _, c := range chunks {
				s = append(s, mustMarshal(t, c))
			}
			return s
		}(), "[DONE]")...)

	resp, err := aggregateStreamToResponse(body)
	if err != nil {
		t.Fatalf("aggregateStreamToResponse: %v", err)
	}

	if resp.ID != "c1" {
		t.Errorf("ID = %q, want c1", resp.ID)
	}
	if len(resp.Choices) != 1 {
		t.Fatalf("expected 1 choice, got %d", len(resp.Choices))
	}

	msg := resp.Choices[0].Message
	var text string
	if err := json.Unmarshal(msg.Content, &text); err != nil {
		t.Fatalf("content unmarshal: %v", err)
	}
	if text != "I'll delegate" {
		t.Errorf("content = %q, want 'I'll delegate'", text)
	}

	if len(msg.ToolCalls) != 2 {
		t.Fatalf("expected 2 tool_calls, got %d", len(msg.ToolCalls))
	}
	if msg.ToolCalls[0].ID != "call_1" || msg.ToolCalls[0].Function.Name != "delegate_task" || msg.ToolCalls[0].Function.Arguments != `{"agent":"r"}` {
		t.Errorf("tool_calls[0] = %+v", msg.ToolCalls[0])
	}
	if msg.ToolCalls[1].ID != "call_2" || msg.ToolCalls[1].Function.Name != "wait" || msg.ToolCalls[1].Function.Arguments != `{}` {
		t.Errorf("tool_calls[1] = %+v", msg.ToolCalls[1])
	}

	if resp.Choices[0].FinishReason == nil || *resp.Choices[0].FinishReason != "tool_calls" {
		t.Errorf("finish_reason = %v, want tool_calls", resp.Choices[0].FinishReason)
	}
	if resp.Usage == nil || resp.Usage.PromptTokens != 42 || resp.Usage.CompletionTokens != 17 {
		t.Errorf("usage = %+v, want prompt=42 completion=17", resp.Usage)
	}
}

func TestAggregateStreamToResponse_NullContentDoesNotCreateText(t *testing.T) {
	body := buildSSEStream(
		`{"id":"c-null","created":1000,"model":"gpt-4","choices":[{"index":0,"delta":{"role":"assistant","content":null,"refusal":null}}]}`,
		`{"id":"c-null","model":"gpt-4","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
		"[DONE]",
	)
	response, err := aggregateStreamToResponse(body)
	if err != nil {
		t.Fatal(err)
	}
	message := response.Choices[0].Message
	if message.Content != nil || message.Refusal != nil {
		t.Fatalf("null deltas became content/refusal: %+v", message)
	}
}

func TestAggregateStreamToResponse_PreservesEmptyText(t *testing.T) {
	body := buildSSEStream(
		`{"id":"c-empty","created":1000,"model":"gpt-4","choices":[{"index":0,"delta":{"role":"assistant","content":""}}]}`,
		`{"id":"c-empty","model":"gpt-4","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
		"[DONE]",
	)
	response, err := aggregateStreamToResponse(body)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(response.Choices[0].Message.Content); got != `""` {
		t.Fatalf("content = %s, want explicit empty JSON string", got)
	}
}

func TestAggregateStreamToResponse_TextOnly(t *testing.T) {
	body := buildSSEStream(
		`{"id":"c1","created":1000,"model":"gpt-4","choices":[{"index":0,"delta":{"content":"Hello"}}]}`,
		`{"id":"c1","model":"gpt-4","choices":[{"index":0,"delta":{"content":" world"}}]}`,
		`{"id":"c1","model":"gpt-4","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":2,"total_tokens":7}}`,
		"[DONE]",
	)

	resp, err := aggregateStreamToResponse(body)
	if err != nil {
		t.Fatalf("aggregateStreamToResponse: %v", err)
	}

	var text string
	if err := json.Unmarshal(resp.Choices[0].Message.Content, &text); err != nil {
		t.Fatalf("content unmarshal: %v", err)
	}
	if text != "Hello world" {
		t.Errorf("content = %q, want 'Hello world'", text)
	}
	if len(resp.Choices[0].Message.ToolCalls) != 0 {
		t.Errorf("expected 0 tool_calls, got %d", len(resp.Choices[0].Message.ToolCalls))
	}
	if *resp.Choices[0].FinishReason != "stop" {
		t.Errorf("finish_reason = %q, want stop", *resp.Choices[0].FinishReason)
	}
}

func TestAggregateStreamToResponse_MultipleChoices(t *testing.T) {
	body := buildSSEStream(
		`{"id":"c1","created":1000,"model":"gpt-4","choices":[{"index":1,"delta":{"content":"Beta"}}]}`,
		`{"id":"c1","model":"gpt-4","choices":[{"index":0,"delta":{"content":"Alpha"}}]}`,
		`{"id":"c1","model":"gpt-4","choices":[{"index":1,"delta":{"content":" one"}}]}`,
		`{"id":"c1","model":"gpt-4","choices":[{"index":0,"delta":{"content":" zero"}}]}`,
		`{"id":"c1","model":"gpt-4","choices":[{"index":1,"delta":{},"finish_reason":"stop"},{"index":0,"delta":{},"finish_reason":"length"}],"usage":{"prompt_tokens":7,"completion_tokens":4,"total_tokens":11}}`,
		"[DONE]",
	)

	resp, err := aggregateStreamToResponse(body)
	if err != nil {
		t.Fatalf("aggregateStreamToResponse: %v", err)
	}

	if len(resp.Choices) != 2 {
		t.Fatalf("expected 2 choices, got %d", len(resp.Choices))
	}

	if resp.Choices[0].Index != 0 {
		t.Fatalf("choice[0].Index = %d, want 0", resp.Choices[0].Index)
	}
	if resp.Choices[1].Index != 1 {
		t.Fatalf("choice[1].Index = %d, want 1", resp.Choices[1].Index)
	}

	var text0, text1 string
	if err := json.Unmarshal(resp.Choices[0].Message.Content, &text0); err != nil {
		t.Fatalf("unmarshal choice[0] content: %v", err)
	}
	if err := json.Unmarshal(resp.Choices[1].Message.Content, &text1); err != nil {
		t.Fatalf("unmarshal choice[1] content: %v", err)
	}

	if text0 != "Alpha zero" {
		t.Errorf("choice[0] content = %q, want %q", text0, "Alpha zero")
	}
	if text1 != "Beta one" {
		t.Errorf("choice[1] content = %q, want %q", text1, "Beta one")
	}

	if resp.Choices[0].FinishReason == nil || *resp.Choices[0].FinishReason != "length" {
		t.Errorf("choice[0] finish_reason = %v, want length", resp.Choices[0].FinishReason)
	}
	if resp.Choices[1].FinishReason == nil || *resp.Choices[1].FinishReason != "stop" {
		t.Errorf("choice[1] finish_reason = %v, want stop", resp.Choices[1].FinishReason)
	}

	if resp.Usage == nil || resp.Usage.PromptTokens != 7 || resp.Usage.CompletionTokens != 4 || resp.Usage.TotalTokens != 11 {
		t.Errorf("usage = %+v, want prompt=7 completion=4 total=11", resp.Usage)
	}
}

func TestAggregateStreamToResponse_InvalidToolArgs(t *testing.T) {
	stream := func() io.ReadCloser {
		return buildSSEStream(
			`{"id":"c1","created":1000,"model":"gpt-4","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"shell","arguments":""}}]}}]}`,
			`{"id":"c1","model":"gpt-4","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"cmd\":\"ls\"}"}}]}}]}`,
			`{"id":"c1","model":"gpt-4","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"cmd\":\"pwd\"}"}}]}}]}`,
			`{"id":"c1","model":"gpt-4","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
			"[DONE]",
		)
	}

	generic, err := aggregateStreamToResponse(stream())
	if err != nil {
		t.Fatalf("aggregateStreamToResponse: %v", err)
	}
	if got := generic.Choices[0].Message.ToolCalls[0].Function.Arguments; got != "{}" {
		t.Fatalf("generic tool arguments = %q, want compatibility fallback {}", got)
	}

	policy, _, err := aggregatePolicyStreamToResponseWithProgress(stream())
	if err != nil {
		t.Fatalf("aggregatePolicyStreamToResponseWithProgress: %v", err)
	}
	if got := policy.Choices[0].Message.ToolCalls[0].Function.Arguments; got != `{"cmd":"ls"}{"cmd":"pwd"}` {
		t.Fatalf("policy tool arguments = %q, want original malformed fragments", got)
	}
}

func TestAggregateStreamToResponse_ErrorsWithoutDone(t *testing.T) {
	body := buildSSEStream(
		`{"id":"c1","created":1000,"model":"gpt-4","choices":[{"index":0,"delta":{"content":"Hello"}}]}`,
		`{"id":"c1","model":"gpt-4","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
	)

	if _, err := aggregateStreamToResponse(body); err == nil {
		t.Fatal("expected error when stream ends before [DONE]")
	}
}

func TestAggregateStreamToResponse_RejectsLargeMalformedEvent(t *testing.T) {
	body := buildSSEStream(
		`{"id":"c1","created":1000,"model":"gpt-4","choices":[{"index":0,"delta":{"content":"Hello"}}]}`,
		oversizedSSEPayload(),
		"[DONE]",
	)

	if resp, progress, err := aggregateStreamToResponseWithProgress(body); err == nil || resp != nil || progress != upstreamProgressUnknown {
		t.Fatalf("malformed event returned resp=%v progress=%s err=%v", resp, progress, err)
	}
}

func TestStreamOpenAIToAnthropic_ContinuesAfterLargeVendorEvent(t *testing.T) {
	body := buildSSEStream(
		`{"id":"c1","created":1000,"model":"gpt-4","choices":[{"index":0,"delta":{"content":"Hello"}}]}`,
		`{"vendor_data":"`+oversizedSSEPayload()+`"}`,
		"[DONE]",
	)

	w := httptest.NewRecorder()
	StreamOpenAIToAnthropic(w, body, "claude-sonnet-4", "req-vendor")

	events := parseSSEEvents(w.Body.String())
	foundStop := false
	for _, evt := range events {
		if evt.Event == "message_stop" {
			foundStop = true
		}
	}
	if !foundStop {
		t.Fatalf("expected stream to continue to message_stop after large vendor event\nraw:\n%s", w.Body.String())
	}
}

func TestStreamOpenAIToAnthropic_TruncatedStreamEmitsErrorWithoutMessageStop(t *testing.T) {
	body := buildSSEStream(`{"id":"c1","created":1000,"model":"gpt-4","choices":[{"index":0,"delta":{"content":"partial"}}]}`)
	w := httptest.NewRecorder()

	StreamOpenAIToAnthropic(w, body, "claude-sonnet-4", "req-truncated")

	events := parseSSEEvents(w.Body.String())
	foundError := false
	for _, evt := range events {
		if evt.Event == "message_stop" {
			t.Fatalf("unexpected message_stop for truncated stream\nraw:\n%s", w.Body.String())
		}
		if evt.Event == "error" {
			foundError = true
			if !strings.Contains(evt.Data, "upstream stream ended before [DONE]") {
				t.Fatalf("error event data = %s, want truncation message", evt.Data)
			}
		}
	}
	if !foundError {
		t.Fatalf("missing error event for truncated stream\nraw:\n%s", w.Body.String())
	}
}

func TestConsumeOpenAIStreamChunks_ErrorsOnOverLimitSSELine(t *testing.T) {
	largeMalformed := strings.Repeat("x", openAIStreamScannerMaxBuffer+32)
	body := buildSSEStream(
		`{"id":"c1","created":1000,"model":"gpt-4","choices":[{"index":0,"delta":{"content":"ok"}}]}`,
		largeMalformed,
		"[DONE]",
	)
	_, err := aggregateStreamToResponse(body)
	if err == nil {
		t.Fatal("expected error for over-limit SSE line")
	}
	if !strings.Contains(err.Error(), "SSE line exceeds") {
		t.Fatalf("error = %v, want SSE line limit", err)
	}
}

func TestClassifyOpenAIChatChunkProgressTreatsModerationAsIrreversible(t *testing.T) {
	var moderation map[string]json.RawMessage
	if err := json.Unmarshal([]byte(`{"id":"chat","object":"chat.completion.chunk","choices":[],"moderation":{"input":{"results":[]}}}`), &moderation); err != nil {
		t.Fatal(err)
	}
	if got := classifyOpenAIChatChunkProgress(moderation); got != upstreamProgressUnknown {
		t.Fatalf("moderation progress = %q, want %q", got, upstreamProgressUnknown)
	}

	var empty map[string]json.RawMessage
	if err := json.Unmarshal([]byte(`{"id":"chat","object":"chat.completion.chunk","choices":[],"moderation":{}}`), &empty); err != nil {
		t.Fatal(err)
	}
	if got := classifyOpenAIChatChunkProgress(empty); got != upstreamProgressUnknown {
		t.Fatalf("empty moderation progress = %q, want %q", got, upstreamProgressUnknown)
	}
}

func TestAggregatePolicyStreamRejectsMalformedTextDelta(t *testing.T) {
	stream := strings.Join([]string{
		`data: {"id":"chat","object":"chat.completion.chunk","model":"upstream","choices":[{"index":0,"delta":{"role":"assistant","content":"safe"}}]}`,
		`data: {"id":"chat","object":"chat.completion.chunk","model":"upstream","choices":[{"index":0,"delta":{"content":{"unexpected":true}}}]}`,
		`data: {"id":"chat","object":"chat.completion.chunk","model":"upstream","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
		`data: [DONE]`,
		"",
	}, "\n\n")

	for _, aggregate := range []func(io.ReadCloser) (*models.OpenAIResponse, upstreamSemanticProgress, error){
		aggregateStreamToResponseWithProgress, aggregatePolicyStreamToResponseWithProgress, aggregateGeminiStreamToResponseWithProgress,
	} {
		if response, _, err := aggregate(io.NopCloser(strings.NewReader(stream))); err == nil || response != nil || !strings.Contains(err.Error(), errOpenAIStreamMalformedChunk.Error()) {
			t.Fatalf("expected a malformed stream error without partial text, got response=%v err=%v", response, err)
		}
	}
}

func TestAggregatePolicyStreamEnforcesCumulativeResponseLimit(t *testing.T) {
	stream := strings.Join([]string{
		`data: {"id":"chat","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"` + strings.Repeat("x", 256) + `"}}]}`,
		`data: [DONE]`,
		"",
	}, "\n\n")
	_, _, err := aggregateStreamToResponseWithProgressOptions(
		io.NopCloser(strings.NewReader(stream)),
		openAIResponseBuildOptions{maxAccumulatedBytes: 128},
	)
	if err == nil || !strings.Contains(err.Error(), "128-byte response limit") {
		t.Fatalf("aggregation error = %v, want cumulative response limit", err)
	}
}

func TestMalformedChatEventAfterText(t *testing.T) {
	const first = `{"choices":[{"index":0,"delta":{"content":"Order "}}]}`
	const last = `{"choices":[{"index":0,"delta":{"content":"confirmed."},"finish_reason":"stop"}]}`
	for _, invalid := range []string{
		`{"choices":[{"index":0,"delta":{"content":"not "}}]`,
		`{"choices":"invalid"}`,
		`{"choices":[null]}`,
		`{"choices":[{"index":0,"delta":{}},null],"usage":{"total_tokens":1}}`,
		`{"choices":[{"index":null,"delta":{"content":"not "}}]}`,
		`{"choices":[{"index":-1,"delta":{"content":"not "}}]}`,
		`{"choices":[{"delta":{"content":"not "}},{"index":1,"delta":{}}]}`,
		`{"choices":[{"index":0,"delta":{"content":42}}]}`,
		`{"choices":[{"index":0,"delta":{"refusal":false}}]}`,
		`{"choices":[{"index":0,"delta":{"reasoning_content":{}}}]}`,
		`{"choices":[{"index":0,"delta":{"reasoning_text":[]}}]}`,
		"null",
	} {
		stream := func() io.ReadCloser { return buildSSEStream(first, invalid, last, "[DONE]") }
		for _, translate := range []func(http.ResponseWriter, io.ReadCloser){
			func(w http.ResponseWriter, body io.ReadCloser) { StreamOpenAIToAnthropic(w, body, "test", "id") },
			StreamOpenAIToGemini,
		} {
			w := httptest.NewRecorder()
			translate(w, stream())
			data := w.Body.String()
			if !strings.Contains(data, "Order ") || !strings.Contains(data, "malformed Chat stream chunk") || strings.Contains(data, "confirmed.") || strings.Contains(data, "message_stop") || strings.Contains(data, "STOP") {
				t.Fatalf("translated malformed event %q: %s", invalid, data)
			}
		}
		resp, progress, err := aggregateStreamToResponseWithProgress(stream())
		if err == nil || resp != nil || progress != upstreamProgressUnknown {
			t.Fatalf("aggregated malformed event %q: %v %v %v", invalid, resp, progress, err)
		}
	}
}

func TestConsumeOpenAIStreamChunksAcceptsUsageWithoutChoices(t *testing.T) {
	const usage = `{"choices":[],"usage":{"prompt_tokens":2,"completion_tokens":1,"total_tokens":3}}`
	stream := func() io.ReadCloser { return buildSSEStream(usage, "[DONE]") }
	var tokens int
	done, err := consumeOpenAIStreamChunks(stream(), func(chunk models.OpenAIStreamChunk) bool {
		if len(chunk.Choices) != 0 || chunk.Usage == nil {
			t.Fatalf("unexpected usage chunk: %+v", chunk)
		}
		tokens = chunk.Usage.TotalTokens
		return true
	})
	if err != nil || !done || tokens != 3 {
		t.Fatalf("done=%v tokens=%d err=%v", done, tokens, err)
	}
	resp, _, err := aggregateStreamToResponseWithProgress(stream())
	if err != nil || resp == nil || resp.Usage == nil || resp.Usage.TotalTokens != 3 {
		t.Fatalf("aggregate=%+v err=%v", resp, err)
	}
}

func TestConsumeOpenAIStreamChunksAcceptsImplicitSingleChoiceIndex(t *testing.T) {
	const chunk = `{"choices":[{"delta":{"content":"hi","refusal":null},"finish_reason":null}]}`
	response, _, err := aggregateStreamToResponseWithProgress(buildSSEStream(chunk, "[DONE]"))
	if err != nil || response == nil || len(response.Choices) != 1 || response.Choices[0].Index != 0 || string(response.Choices[0].Message.Content) != `"hi"` {
		t.Fatalf("implicit choice index: response=%+v err=%v", response, err)
	}
}

func TestAccumulateOpenAIUsageAddsReasoningAcrossFieldShapes(t *testing.T) {
	topLevel := &models.OpenAIUsage{ReasoningTokens: 8}
	nested := &models.OpenAIUsage{CompletionTokensDetails: &models.OpenAICompletionTokensDetails{ReasoningTokens: 3}}
	for _, total := range []*models.OpenAIUsage{accumulateOpenAIUsage(topLevel, nested), accumulateOpenAIUsage(nested, topLevel)} {
		if got := openAIReasoningTokens(total); got != 11 {
			t.Fatalf("usage = %+v reasoning = %d, want 11", total, got)
		}
	}
}

func TestStreamedChatUsageInheritsOnlyAbsentCounts(t *testing.T) {
	for _, tc := range []struct{ first, last, want string }{
		{`{"prompt_tokens":100}`, `{"completion_tokens":7}`, "100/7/107"},
		{`{"prompt_tokens":100,"completion_tokens":3,"total_tokens":103}`, `{"prompt_tokens":100,"completion_tokens":7,"total_tokens":107}`, "100/7/107"},
		{`{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}`, `{"prompt_tokens":10,"completion_tokens":0,"total_tokens":10}`, "10/0/10"},
		{`{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}`, `{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0}`, "0/0/0"},
	} {
		const chunk = `data: {"id":"c","choices":[{"index":0,"delta":{"content":"x"}}],"usage":`
		body := func() io.ReadCloser {
			return io.NopCloser(strings.NewReader(chunk + tc.first + "}\n\n" + chunk + tc.last + "}\n\ndata: [DONE]\n\n"))
		}
		var got []*models.OpenAIUsage
		record := func(usage *models.OpenAIUsage) { got = append(got, usage) }
		keep := func(response *models.OpenAIResponse) { record(response.Usage) }
		response, err := aggregateStreamToResponse(body())
		if err != nil {
			t.Fatal(err)
		}
		keep(response)
		streamOpenAIToAnthropicWithLifecycle(httptest.NewRecorder(), body(), "m", "msg", nil, keep, streamLifecycleHooks{}, record)
		streamOpenAIChatPassthroughWithLifecycle(httptest.NewRecorder(), body(), "m", false, nil, keep, streamLifecycleHooks{}, record)
		final := 0
		for _, usage := range got {
			if fmt.Sprintf("%d/%d/%d", usage.PromptTokens, usage.CompletionTokens, usage.TotalTokens) == tc.want {
				final++
			}
		}
		if final < 5 {
			t.Errorf("%s then %s reported %d final usages, want %s from the aggregate, both streams, and both final responses", tc.first, tc.last, final, tc.want)
		}
	}
}

func TestUpstreamFailureCodesHaveOneStatus(t *testing.T) {
	for code, want := range map[string]int{
		"server_overloaded": http.StatusServiceUnavailable, "model_overloaded": http.StatusServiceUnavailable,
		"quota_exceeded": http.StatusTooManyRequests, "rate_limit_exceeded": http.StatusTooManyRequests,
		"gateway_timeout": http.StatusGatewayTimeout, "bad_gateway": http.StatusBadGateway,
	} {
		event := responsesWebSocketStreamEvent{Type: "response.failed"}
		event.Response.Error.Code = code
		responses, _, _ := classifyResponsesFailure(event, nil)
		chat := (&openAIStreamError{Code: code}).httpStatus()
		if overResponses := responsesChatFailureStatus(responsesChatErrorTypeForCode(code), code); responses != want || chat != want || overResponses != want {
			t.Errorf("%s: Responses = %d, Chat = %d, Chat over Responses = %d, want %d", code, responses, chat, overResponses, want)
		}
		recorder := httptest.NewRecorder()
		streamOpenAIToAnthropicWithLifecycle(recorder, io.NopCloser(strings.NewReader(`data: {"error":{"type":"server_error","code":"`+code+`","message":"failed"}}`+"\n\n")), "model", "msg", nil, nil, streamLifecycleHooks{})
		if wantType := mapAnthropicUpstreamStatus(want); !strings.Contains(recorder.Body.String(), `"type":"`+wantType+`"`) {
			t.Errorf("%s: Anthropic stream = %s, want %s", code, recorder.Body.String(), wantType)
		}
	}
}

func TestTruncatedToolCallIsNotReportedAsCallable(t *testing.T) {
	for _, tc := range []struct{ arguments, finish, wantArguments, wantInput string }{
		{`{"path":"/tm`, "length", `{"path":"/tm`, ""},
		{`{"path":`, "content_filter", `{"path":`, ""},
		{`{"path":"/tmp"}`, "length", `{"path":"/tmp"}`, `{"path":"/tmp"}`},
		{"", "tool_calls", "{}", "{}"},
	} {
		encoded, _ := json.Marshal(tc.arguments)
		response, err := aggregateStreamToResponse(io.NopCloser(strings.NewReader(
			`data: {"id":"c","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"remove","arguments":` + string(encoded) + `}}]},"finish_reason":"` + tc.finish + `"}]}` + "\n\ndata: [DONE]\n\n")))
		if err != nil {
			t.Fatal(err)
		}
		if got := response.Choices[0].Message.ToolCalls[0].Function.Arguments; got != tc.wantArguments {
			t.Errorf("OpenAI arguments = %q, want %q", got, tc.wantArguments)
		}
		input := ""
		for _, block := range TranslateOpenAIToAnthropic(response, "m").Content {
			if block.Type == "tool_use" {
				input = string(block.Input)
			}
		}
		if input != tc.wantInput {
			t.Errorf("%q stopped by %s: Anthropic input = %q, want %q", tc.arguments, tc.finish, input, tc.wantInput)
		}
	}
}

func TestCarriedTurnCountCountsTurnsNotCalls(t *testing.T) {
	if got := carriedTurnCount(map[string]carriedReplay{"a": {turn: 1}, "b": {turn: 1}, "c": {turn: 3}}); got != 2 {
		t.Fatalf("carried turns = %d, want 2", got)
	}
}
