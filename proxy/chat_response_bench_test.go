package proxy

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sozercan/vekil/auth"
	"github.com/sozercan/vekil/logger"
)

func BenchmarkNonStreamingChatResponse(b *testing.B) {
	const request = `{"model":"test","messages":[{"role":"user","content":"hello"}]}`
	for _, tc := range []struct {
		name, unit string
		size       int
	}{
		{"tiny", "text", 32},
		{"2KiB", "text", 2 << 10},
		{"1MiB", "text", 1 << 20},
		{"code256KiB", "    fmt.Println(\"hello\")\n", 256 << 10},
		{"newlines32KiB", "\n", 32 << 10},
	} {
		b.Run(tc.name, func(b *testing.B) {
			content, err := json.Marshal(strings.Repeat(tc.unit, tc.size/len(tc.unit)))
			if err != nil {
				b.Fatal(err)
			}
			body := `{"id":"chatcmpl-ABC","created":1700000000,"object":"chat.completion","model":"test","choices":[{"index":0,"message":{"role":"assistant","content":` + string(content) + `},"finish_reason":"stop"}],"usage":{"prompt_tokens":100,"completion_tokens":200,"total_tokens":300}}`
			h, err := NewProxyHandler(auth.NewTestAuthenticator("test-token"), logger.NewWithWriter(logger.LevelError, io.Discard))
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(func() {
				h.BeginShutdown()
				if err := h.WaitLifecycleWorkers(context.Background()); err != nil {
					b.Fatal(err)
				}
			})
			disableColdChatRouteDiscoveryForLegacyTest(h)
			h.client = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				_ = r.Body.Close()
				return routeExecutorTestResponse(r, http.StatusOK, http.Header{"Content-Type": {"application/json"}}, body), nil
			})}
			w := httptest.NewRecorder()
			w.Body.Grow(len(body))
			b.SetBytes(int64(len(body)))
			b.ReportAllocs()
			for b.Loop() {
				w.Body.Reset()
				r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(request))
				ctx, summary, _ := AcquireRequestSummary(r.Context())
				h.HandleOpenAIChatCompletions(w, r.WithContext(ctx))
				h.RecordRequest(summary, w.Code, "Codex CLI", 0)
				ReleaseRequestSummary(summary)
			}
			totals := h.stats.taskUsage.snapshot().Totals
			if w.Code != http.StatusOK || w.Body.String() != body || totals.Errors != 0 || totals.Usage.TotalTokens != 300*int64(b.N) {
				b.Fatalf("status=%d bytes=%d totals=%+v", w.Code, w.Body.Len(), totals)
			}
		})
	}
}
