package proxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
)

type copilotProbeStreamBody struct {
	io.ReadCloser
	closes atomic.Int32
}

func (b *copilotProbeStreamBody) Close() error {
	b.closes.Add(1)
	return b.ReadCloser.Close()
}

func TestCopilotResponsesDisconnectReleasesProbe(t *testing.T) {
	delta := responsesRouteSSE("response.output_text.delta", `{"type":"response.output_text.delta","output_index":0,"content_index":0,"delta":"hello"}`)
	completed := responsesRouteSSE("response.completed", `{"type":"response.completed","response":{"id":"resp_test","status":"completed","output":[],"usage":{"input_tokens":2,"output_tokens":1,"total_tokens":3}}}`)
	for _, tc := range []struct {
		name, prefix    string
		failure, tokens int
	}{
		{"idle", delta, 499, 0},
		{"terminal before EOF", delta + completed, 0, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var sends atomic.Int32
				var probe *copilotProbeStreamBody
				h := newRoundTripTestProxyHandler(t, func(r *http.Request) (*http.Response, error) {
					_ = r.Body.Close()
					resp := routeExecutorTestResponse(r, http.StatusOK, http.Header{"Content-Type": {"text/event-stream"}}, completed)
					if sends.Add(1)%2 == 1 {
						probe = &copilotProbeStreamBody{ReadCloser: newLifecyclePeekBlockBody(r.Context(), tc.prefix)}
						resp.Body, resp.ContentLength = probe, -1
					}
					return resp, nil
				})
				defer h.BeginShutdown()
				h.stats = newStatsCollector()
				start := func(ctx context.Context) *httptest.ResponseRecorder {
					r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-5.4","input":"hello","stream":true}`))
					w := httptest.NewRecorder()
					go h.HandleResponses(w, r)
					synctest.Wait()
					return w
				}
				for i := range 20 {
					expireCopilotLegacyTestCooldown(t, h)
					ctx, cancel := context.WithCancel(t.Context())
					ctx, summary := WithRequestSummary(ctx)
					first := start(ctx)
					next := start(t.Context())
					if !first.Flushed || first.Body.String() != tc.prefix || h.copilotTraffic.waiters != 1 || next.Flushed {
						cancel()
						t.Fatalf("cycle %d: probe=%q waiters=%d next flushed=%t", i, first.Body.String(), h.copilotTraffic.waiters, next.Flushed)
					}
					cancel()
					synctest.Wait()
					if next.Code != http.StatusOK || next.Body.String() != completed || h.copilotTraffic.waiters != 0 {
						t.Fatalf("cycle %d: queued request did not resume: status=%d body=%q waiters=%d", i, next.Code, next.Body.String(), h.copilotTraffic.waiters)
					}
					if got := readSummaryForStats(summary); got.total != tc.tokens || summary.FailureStatus() != tc.failure || summary.StatsSuppressed() {
						t.Fatalf("cycle %d: tokens=%d failure=%d suppressed=%t", i, got.total, summary.FailureStatus(), summary.StatsSuppressed())
					}
					if usage := h.stats.taskUsage.snapshot(); usage.Inflight != 0 || sends.Load() != int32(2*(i+1)) || probe.closes.Load() != 1 {
						t.Fatalf("cycle %d: inflight=%d sends=%d probe closes=%d", i, usage.Inflight, sends.Load(), probe.closes.Load())
					}
				}
			})
		})
	}
}
