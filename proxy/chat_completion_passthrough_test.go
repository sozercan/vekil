package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/sozercan/vekil/models"
)

const chatChunkPrefix = `{"id":"chatcmpl-upstream","object":"chat.completion.chunk","created":1773112321,"model":"gpt-4o","system_fingerprint":"fp_test","choices":`
const chatChunkText = chatChunkPrefix + `[{"index":0,"delta":{"content":" café\n"},"logprobs":null,"finish_reason":null}],"usage":null}`

func TestNativeChatCanonicalChunk(t *testing.T) {
	for _, tc := range []struct {
		data              string
		accepted, noUsage bool
	}{
		{chatChunkText, true, true},
		{chatChunkPrefix + `[],"service_tier":"default","copilot_usage":null}`, true, true},
		{chatChunkPrefix + `[],"usage":{"total_tokens":6}}`, true, false},
		{chatChunkPrefix + `[],"copilot_usage":{"compute_units":2},"usage":null}`, true, false},
		{chatChunkPrefix + `[],"id":"new"}`, false, false},
		{chatChunkPrefix + `[],"choices":[]}`, false, false},
		{chatChunkPrefix + `[],"usage":{"total_tokens":6},"usage":null}`, false, false},
		{chatChunkPrefix + `[],"uſage":null}`, false, false},
		{chatChunkPrefix + `[],"u\u0073age":null}`, false, false},
		{chatChunkPrefix + `[],"error":{}}`, false, false},
		{chatChunkPrefix + `[{"index":0,"index":1,"delta":{}}]}`, false, false},
		{chatChunkPrefix + `[{"index":0,"delta":{},"delta":null}]}`, false, false},
		{chatChunkPrefix + `[{"index":0,"delta":{"content":"\q"}}]}`, false, false},
		{chatChunkPrefix + `[{"index":0,"delta":[]}]}`, false, false},
		{chatChunkPrefix + `[{"index":0,"delta":{}},{}]}`, false, false},
		{chatChunkText + `{}`, false, false},
		{strings.Replace(chatChunkText, `gpt-4o`, `gpt-\u0034o`, 1), false, false},
		{strings.Replace(chatChunkText, `1773112321`, `9223372036854775808`, 1), false, false},
	} {
		n := newOpenAIChatCompletionChunkNormalizer("requested")
		before := *n
		noUsage, accepted := n.acceptCanonicalChunk([]byte(tc.data))
		if accepted != tc.accepted || noUsage != tc.noUsage || (!accepted && *n != before) {
			t.Errorf("%s: accepted=%t noUsage=%t state=%+v", tc.data, accepted, noUsage, n)
		}
	}
}

type chatPassthroughTranscript struct {
	*httptest.ResponseRecorder
	flushes  []int
	usage    []models.OpenAIUsage
	credits  []string
	statuses []int
	final    *models.OpenAIResponse
}

func (w *chatPassthroughTranscript) Flush() {
	w.flushes = append(w.flushes, w.Body.Len())
}

func recordChatPassthrough(input string, drop, aggregate, fast bool) *chatPassthroughTranscript {
	w := &chatPassthroughTranscript{ResponseRecorder: httptest.NewRecorder()}
	n := newOpenAIChatCompletionChunkNormalizer("requested")
	transform := n.normalizeStream
	if !fast {
		transform = func(event, data string) (string, bool, bool) {
			out, changed := n.normalize(event, data)
			return out, changed, false
		}
	}
	var final func(*models.OpenAIResponse)
	if aggregate {
		final = func(r *models.OpenAIResponse) { w.final = r }
	}
	body := io.NopCloser(iotest.OneByteReader(strings.NewReader(input)))
	hooks := streamLifecycleHooks{onCopilotUsage: func(raw json.RawMessage) { w.credits = append(w.credits, string(raw)) }}
	streamOpenAIPassthrough(w, body, drop, func(status int) { w.statuses = append(w.statuses, status) }, final, transform, false, hooks,
		func(u *models.OpenAIUsage) { w.usage = append(w.usage, *u) })
	return w
}

func TestNativeChatPassthroughParity(t *testing.T) {
	const first = "data: " + chatChunkText + "\r\n\r\n"
	const sparse = "data: {\"choices\":[{\"content\":\"tail\"}]}\n\ndata: [DONE]"
	for _, event := range []string{
		"event: message\r\ndata: " + `{"model":" next ","id":" changed ","created":42,"object":"chat.completion.chunk",` + "\r\ndata: " + `"choices":[{"index":0,"delta":{}},{"index":1,"delta":{"content":"b"}}]}`,
		"data: " + chatChunkPrefix + `[{"index":0,"delta":{"tool_calls":[{"index":0,"type":"function","id":"call_1","function":{"name":"lookup","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`,
		"data: " + chatChunkPrefix + `[],"usage":{"prompt_tokens":5}}` + "\n\ndata: " + chatChunkPrefix + `[],"usage":{"completion_tokens":3},"copilot_usage":{"compute_units":2}}`,
		"data: " + chatChunkPrefix + `[],"USAGE":{"total_tokens":7},"COPILOT_USAGE":{"compute_units":3}}`,
		"data: " + chatChunkPrefix + `[],"usage":{"total_tokens":7},"usage":null}`,
		"data: " + chatChunkPrefix + `[],"id":"other","model":"changed","created":5,}`,
		"event: vendor\ndata: " + strings.Replace(chatChunkText, "gpt-4o", "other", 1),
		"event: error\ndata: " + `{"error":{"type":"rate_limit_error","message":"slow down"}}`,
	} {
		input := first + event + "\r\n\r\n" + sparse
		for _, drop := range []bool{false, true} {
			for _, aggregate := range []bool{false, true} {
				want := recordChatPassthrough(input, drop, aggregate, false)
				got := recordChatPassthrough(input, drop, aggregate, true)
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("event %q drop=%t aggregate=%t: got %+v %q, want %+v %q", event, drop, aggregate, got, got.Body, want, want.Body)
				}
			}
		}
	}
}

func TestNativeChatPassthroughFlushBeforeDisconnect(t *testing.T) {
	r, upstream := io.Pipe()
	defer func() { _ = upstream.Close() }()
	w := newLifecycleStreamResponseWriter()
	done := make(chan int, 1)
	go func() {
		var status int
		StreamOpenAIChatPassthrough(w, r, "requested", true, func(s int) { status = s }, nil)
		done <- status
	}()
	const first = "data: " + chatChunkText + "\n\n"
	if _, err := io.WriteString(upstream, first); err != nil {
		t.Fatal(err)
	}
	select {
	case <-w.flushed:
		if w.BodyString() != first || w.FlushCount() != 1 {
			t.Fatalf("first event %q, flushes %d", w.BodyString(), w.FlushCount())
		}
	case <-time.After(3 * time.Second):
		t.Fatal("waiting for more input instead of flushing the first chunk")
	}
	upstream.CloseWithError(io.ErrUnexpectedEOF)
	select {
	case status := <-done:
		if status != http.StatusBadGateway {
			t.Fatalf("disconnect status %d", status)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("blocked after disconnect")
	}
}

func TestNativeChatCanonicalChunkPreservesSyntheticID(t *testing.T) {
	n := newOpenAIChatCompletionChunkNormalizer("requested")
	n.normalizeStream("", `{"choices":[]}`)
	id := n.streamID
	out, changed, _ := n.normalizeStream("", chatChunkText)
	if !changed || id == "" || n.streamID != id || !strings.Contains(out, `"id":"`+id+`"`) {
		t.Fatalf("synthetic ID %q not preserved in %s", id, out)
	}
}

func TestNativeChatPassthroughClientWriteFailure(t *testing.T) {
	w := &chatStreamFailingResponseWriter{writeErr: io.ErrClosedPipe}
	body := newTrackingReadCloser("data: " + chatChunkText + "\n\ndata: " + chatChunkPrefix + `[],"usage":{"total_tokens":6}}` + "\n\ndata: [DONE]\n\n")
	StreamOpenAIChatPassthrough(w, body, "requested", true, nil, nil, func(*models.OpenAIUsage) {
		t.Error("observed usage after client write failed")
	})
	if !body.closed {
		t.Fatal("upstream left open after client write failed")
	}
}
