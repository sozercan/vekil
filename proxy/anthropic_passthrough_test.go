package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
)

func TestDirectAnthropicSSESparseAccounting(t *testing.T) {
	const prefix = `data:{"type":"message_start","me\u0073sage":{"usage":{"input_tokens":3}}}

: keepalive
data: {"type":"content_block_delta","delta":{"text":"message_stop","error":{},"copilot_usage":{}}}

data: {"type":"content_block_delta","copilot_\u0075sage":{"compute_units":2}}

data: {"type":"message_delta","USAGE":{"output_tokens":5}}

`
	for _, tc := range []struct {
		name   string
		data   string
		status int
	}{
		{"escaped type", `{"t\u0079pe":"message_stop"}`, 0},
		{"escaped value", `{"type":"message_\u0073top"}`, 0},
		{"duplicate type", `{"type":"content_block_delta","type":"message_stop"}`, 0},
		{"unexpected error", `{"type":"content_block_delta","ERROR":{"type":"rate_limit_error"}}`, http.StatusTooManyRequests},
		{"nested stop only", `{"type":"content_block_delta","delta":{"type":"message_stop"}}`, http.StatusBadGateway},
		{"malformed stop", `{"type":"message_stop"}x`, http.StatusBadGateway},
	} {
		for _, model := range []string{"native", "alias"} {
			t.Run(model+"/"+tc.name, func(t *testing.T) {
				stream := prefix + "data: " + tc.data + "\n\n"
				ctx, summary := WithRequestSummary(t.Context())
				w := httptest.NewRecorder()
				var billing []string
				streamAnthropicPassthroughBody(ctx, w, iotest.OneByteReader(strings.NewReader(stream)), model, "native", streamLifecycleHooks{
					onCopilotUsage: func(raw json.RawMessage) { billing = append(billing, string(raw)) },
				})
				if w.Body.String() != stream || !w.Flushed {
					t.Fatalf("unexpected stream: %q", w.Body.String())
				}
				if got := summary.FailureStatus(); got != tc.status {
					t.Fatalf("failure = %d, want %d", got, tc.status)
				}
				if summary.totalTokens == nil || *summary.totalTokens != 8 || !slices.Equal(billing, []string{`{"compute_units":2}`}) {
					t.Fatalf("unexpected usage: tokens=%v billing=%v", summary.totalTokens, billing)
				}
			})
		}
	}
}

func TestDirectAnthropicSSEShutdownSplitTail(t *testing.T) {
	for _, newline := range []string{"\n", "\r\n"} {
		stop := `data: {"type":"message_stop"}` + newline
		for _, extra := range []string{"", "x", newline} {
			stream := stop + extra
			want := stream
			if extra == "" {
				want += newline
			}
			for n := 0; n <= 5; n++ {
				cut := len(stream) - n
				body := io.MultiReader(strings.NewReader(stream[:cut]), strings.NewReader(stream[cut:]))
				ctx, summary := WithRequestSummary(t.Context())
				w := httptest.NewRecorder()
				streamAnthropicPassthroughBody(ctx, w, body, "native", "native", streamLifecycleHooks{
					transportCanceled: func() bool { return true },
					suppressStats:     func() { suppressRequestStats(ctx) },
				})
				if w.Body.String() != want || summary.StatsSuppressed() != (extra == "x") || summary.FailureStatus() != 0 {
					t.Fatalf("%q split at %d: got %q, suppressed=%v, status=%d", stream, cut, w.Body.String(), summary.StatsSuppressed(), summary.FailureStatus())
				}
			}
		}
	}
}

func TestAnthropicUsageSniffWriterWithoutObserver(t *testing.T) {
	for _, terminal := range []string{`{"type":"message_stop"}`, `{"type":"error","error":{"type":"rate_limit_error"}}`} {
		sniffer := newAnthropicUsageSniffWriter(nil)
		_, _ = io.WriteString(sniffer, "data: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":1}}\n\n")
		if sniffer.sawTerminalEvent {
			t.Fatal("usage event marked terminal")
		}
		_, _ = io.WriteString(sniffer, "data: "+terminal+"\r\n")
		if !sniffer.pendingTerminalNeedsDelimiter() {
			t.Fatalf("terminal not pending: %s", terminal)
		}
		_, _ = io.WriteString(sniffer, "\r\n")
		if !sniffer.sawTerminalEvent {
			t.Fatalf("terminal not detected: %s", terminal)
		}
	}
}
