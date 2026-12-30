package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func BenchmarkNativeChatPassthrough(b *testing.B) {
	const tool = chatChunkPrefix + `[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"fragment"}}]},"finish_reason":null}],"usage":null}`
	const sparse = `{"choices":[{"index":0,"delta":{"content":" café\n"}}]}`
	const usage = chatChunkPrefix + `[],"usage":{"prompt_tokens":3072,"completion_tokens":512,"total_tokens":3584}}`
	const done = "data: [DONE]\n\n"
	for _, tc := range []struct{ name, chunk string }{
		{"Text", chatChunkText}, {"ToolArguments", tool}, {"Sparse", sparse},
	} {
		b.Run(tc.name, func(b *testing.B) {
			chunks := "data: " + chatChunkText + "\n\n" + strings.Repeat("data: "+tc.chunk+"\n\n", 511)
			stream := chunks + "data: " + usage + "\n\n" + done
			h := newRoundTripTestProxyHandler(b, func(r *http.Request) (*http.Response, error) {
				_, _ = io.Copy(io.Discard, r.Body)
				_ = r.Body.Close()
				return &http.Response{Request: r, StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(stream)), ContentLength: -1}, nil
			})
			const request = `{"model":"gpt-4o","stream":true,"messages":[{"role":"user","content":"Explain the index."}]}`
			run := func(w *httptest.ResponseRecorder) {
				r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(request))
				r.Header.Set("Content-Type", "application/json")
				ctx, summary, _ := AcquireRequestSummary(r.Context())
				h.HandleOpenAIChatCompletions(w, r.WithContext(ctx))
				if w.Code != http.StatusOK || !w.Flushed || summary.totalTokens == nil || *summary.totalTokens != 3584 {
					b.Fatalf("status %d, flushed %t, tokens %v", w.Code, w.Flushed, summary.totalTokens)
				}
				ReleaseRequestSummary(summary)
			}
			w := httptest.NewRecorder()
			run(w)
			if tc.chunk != sparse && w.Body.String() != chunks+done {
				b.Fatal("unexpected stream output")
			}
			b.ReportAllocs()
			b.SetBytes(int64(len(stream)))
			for b.Loop() {
				w := httptest.NewRecorder()
				w.Body = nil
				run(w)
			}
		})
	}
}
