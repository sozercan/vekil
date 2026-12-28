package proxy

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/sozercan/vekil/logger"
)

func TestOpenAIChatToolOptimizerRawHistoryAcrossRequests(t *testing.T) {
	for _, tc := range []struct{ calls, id string }{
		{"tool_calls", "tool_call_id"},
		{"TooL_CaLLS", "TOOL_CALL_ID"},
		{`\u0074ool_calls`, `tool\u005Fcall_id`},
		{`tool_c\u0061lls`, `tool_cal\u006c_id`},
		{"tool_callſ", "tool_call_id"},
	} {
		t.Run(tc.calls, func(t *testing.T) {
			h := &ProxyHandler{log: logger.New(logger.LevelInfo)}
			fake := &recordingToolOptimizer{}
			configureRecordingToolOptimizer(h, fake)
			rewrite := func(body []byte) []byte {
				return h.rewriteOpenAIChatRequestBodyWithToolOptimizers(t.Context(), body, h.toolContexts, "session:chat")
			}
			call := []byte(fmt.Sprintf(`{"messages":[{"role":"assistant","%s":[{"id":"call_1","type":"function","function":{"name":"shell_command","arguments":"{\"command\":\"go test ./...\"}"}}]}]}`, tc.calls))
			if got := rewrite(call); !bytes.Equal(got, call) {
				t.Fatalf("assistant call changed: %s", got)
			}
			output := []byte(fmt.Sprintf(`{"messages":[{"role":"tool","%s":"call_1","content":"long output"}]}`, tc.id))
			if got := rewrite(output); !bytes.Contains(got, []byte(`"content":"reduced output"`)) {
				t.Fatalf("tool output not reduced: %s", got)
			}
			assertSingleReduceRequestCommand(t, fake, "go test ./...")
		})
	}
}

const chatToolInspectionRequest = `{"model":"gpt-4o","parallel_tool_calls":true,"tools":[{"type":"function","function":{"name":"shell_command"}}],"messages":[{"role":"user","content":"Review this file."}`

func TestOpenAIChatToolOptimizerSkipsRequestsWithoutHistory(t *testing.T) {
	h := &ProxyHandler{}
	configureRecordingToolOptimizer(h, &recordingToolOptimizer{})
	body := []byte(chatToolInspectionRequest + `]}`)
	ctx := t.Context()
	allocs := testing.AllocsPerRun(10, func() {
		if got := h.rewriteOpenAIChatRequestBodyWithToolOptimizers(ctx, body, h.toolContexts, "session:chat"); !bytes.Equal(got, body) {
			t.Fatalf("request changed: %s", got)
		}
	})
	if allocs != 0 {
		t.Fatalf("tool inspection allocated %g times without tool history", allocs)
	}
}

func BenchmarkOpenAIChatToolOptimizerInspection(b *testing.B) {
	image := `,{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,` + strings.Repeat("A", 1<<20) + `"}}]}`
	const call = `,{"role":"assistant","tool_calls":[{"id":"call_1","type":"function","function":{"name":"shell_command","arguments":"{\"command\":\"go test ./...\"}"}}]}`
	for _, tc := range []struct{ name, history string }{
		{"Short", ""},
		{"Image", image},
		{"ImageThenCall", image + call},
	} {
		b.Run(tc.name, func(b *testing.B) {
			h := &ProxyHandler{}
			configureRecordingToolOptimizer(h, &recordingToolOptimizer{})
			body := []byte(chatToolInspectionRequest + tc.history + `]}`)
			ctx := b.Context()
			b.ReportAllocs()
			b.SetBytes(int64(len(body)))
			for b.Loop() {
				h.rewriteOpenAIChatRequestBodyWithToolOptimizers(ctx, body, h.toolContexts, "session:chat")
			}
		})
	}
}
