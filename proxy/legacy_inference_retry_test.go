package proxy

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"
)

func TestLegacyInferenceDoesNotReplayDeliveredPOST(t *testing.T) {
	for _, tc := range []struct {
		path, body string
		handle     func(*ProxyHandler, http.ResponseWriter, *http.Request)
	}{
		{"/v1/chat/completions", `{"model":"gpt-4o","messages":[{"role":"user","content":"marker"}]}`, (*ProxyHandler).HandleOpenAIChatCompletions},
		{"/v1/responses", `{"model":"gpt-5.4","stream":true,"input":"marker"}`, (*ProxyHandler).HandleResponses},
	} {
		t.Run(strings.TrimPrefix(tc.path, "/v1/"), func(t *testing.T) {
			var received atomic.Int32
			h := newTestProxyHandler(t, func(_ http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil || !strings.Contains(string(body), "marker") {
					t.Errorf("unexpected request %q: %v", body, err)
				}
				received.Add(1)
				panic(http.ErrAbortHandler)
			})
			defer h.BeginShutdown()
			h.stats = newStatsCollector()
			w := httptest.NewRecorder()
			tc.handle(h, w, lifecycleStreamRequest(tc.path, tc.body))
			if w.Code != http.StatusBadGateway || received.Load() != 1 {
				t.Fatalf("status=%d received=%d, want 502 and one POST", w.Code, received.Load())
			}
			if usage := h.stats.taskUsage.snapshot(); usage.Totals.Sends != 1 || usage.Inflight != 0 {
				t.Fatalf("unexpected send accounting: %+v", usage)
			}
		})
	}
}

func TestLegacyInferenceRetriesFailedDial(t *testing.T) {
	var dials, received atomic.Int32
	h := newTestProxyHandler(t, func(w http.ResponseWriter, r *http.Request) {
		received.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"resp_done","status":"completed","output":[]}`)
	})
	defer h.BeginShutdown()
	tr := h.client.Transport.(*http.Transport).Clone()
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if dials.Add(1) == 1 {
			return nil, &net.OpError{Op: "dial", Net: network, Err: errors.New("temporary failure")}
		}
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}
	h.client.Transport = tr
	w := httptest.NewRecorder()
	h.HandleResponses(w, lifecycleStreamRequest("/v1/responses", `{"model":"gpt-5.4","input":"hello"}`))
	if w.Code != http.StatusOK || dials.Load() != 2 || received.Load() != 1 {
		t.Fatalf("status=%d dials=%d received=%d", w.Code, dials.Load(), received.Load())
	}
}

func TestLegacyInferenceRetryRequiresRejection(t *testing.T) {
	for _, tc := range []struct {
		name      string
		status    int
		body      string
		wantSends int32
	}{
		{"rejection", 429, `{"error":{"code":"rate_limit_exceeded"}}`, 2},
		{"overloaded", 503, `{"error":{"code":"model_overloaded"}}`, 2},
		{"ambiguous gateway", 503, `{"error":{"message":"gateway unavailable"}}`, 1},
		{"timeout", 504, `{}`, 1},
		{"tool output", 429, `{"output":[{"type":"function_call"}]}`, 1},
		{"usage", 429, `{"usage":{"total_tokens":1}}`, 1},
		{"billing", 429, `{"copilot_usage":{"total_nano_aiu":10}}`, 1},
		{"duplicate keys", 429, `{"output":[{}],"output":[]}`, 1},
		{"at limit", 429, strings.Repeat(" ", upstreamErrorDetailMaxBodyBytes-2) + `{}`, 2},
		{"malformed", 429, `{"error":`, 1},
		{"oversize", 429, strings.Repeat(" ", upstreamErrorDetailMaxBodyBytes+1), 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			h := newTestProxyHandler(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if calls.Add(1) == 1 {
					w.Header().Set("X-Request-Id", "first")
					w.WriteHeader(tc.status)
					_, _ = io.WriteString(w, tc.body)
					return
				}
				_, _ = io.WriteString(w, `{"id":"resp_done","status":"completed","output":[]}`)
			})
			defer h.BeginShutdown()
			h.retryBaseDelay = time.Nanosecond
			w := httptest.NewRecorder()
			h.HandleResponses(w, lifecycleStreamRequest("/v1/responses", `{"model":"gpt-5.4","input":"hello"}`))
			want := http.StatusOK
			if tc.wantSends == 1 {
				want = tc.status
			}
			if calls.Load() != tc.wantSends || w.Code != want {
				t.Fatalf("got %d sends and HTTP %d, want %d sends and HTTP %d", calls.Load(), w.Code, tc.wantSends, want)
			}
			if tc.wantSends == 1 && w.Header().Get("X-Request-Id") != "first" {
				t.Fatalf("lost upstream request ID: %v", w.Header())
			}
		})
	}
}

func TestLegacyInferenceIncompleteRejection(t *testing.T) {
	const prefix = `{"error":{"code":"rate_limit_exceeded"}}`
	for _, mode := range []string{"stalled", "reset", "short"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var calls atomic.Int32
				h := newRoundTripTestProxyHandler(t, func(req *http.Request) (*http.Response, error) {
					_ = req.Body.Close()
					calls.Add(1)
					resp := routeExecutorTestResponse(req, http.StatusTooManyRequests, nil, prefix)
					switch mode {
					case "stalled":
						resp.Body = newBlockingRetryBodyReadCloserWithBody(prefix)
					case "reset":
						resp.Body = io.NopCloser(io.MultiReader(strings.NewReader(prefix), iotest.ErrReader(io.ErrUnexpectedEOF)))
					case "short":
						resp.ContentLength++
					}
					return resp, nil
				})
				defer h.BeginShutdown()
				w := httptest.NewRecorder()
				start := time.Now()
				h.HandleResponses(w, lifecycleStreamRequest("/v1/responses", `{"model":"gpt-5.4","input":"hello"}`))
				if calls.Load() != 1 || w.Code != 429 || time.Since(start) > upstreamErrorDetailDrainTimeout {
					t.Fatalf("sends=%d status=%d elapsed=%v", calls.Load(), w.Code, time.Since(start))
				}
			})
		})
	}
}

func TestLegacyInferenceUnknownTransportFailure(t *testing.T) {
	for _, tc := range []struct {
		name, endpoint string
		wantSends      int32
	}{
		{"inference", providerEndpointChatCompletions, 1},
		{"native sizing", providerEndpointMessagesCount, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			h := newRoundTripTestProxyHandler(t, func(req *http.Request) (*http.Response, error) {
				_ = req.Body.Close()
				if calls.Add(1) == 1 {
					return nil, io.ErrUnexpectedEOF
				}
				return routeExecutorTestResponse(req, http.StatusOK, nil, `{}`), nil
			})
			defer h.BeginShutdown()
			resp, err := h.doInferenceWithRetry(func() (*http.Request, error) {
				req, err := retryWaitTestInboundRequest(t.Context())
				if err != nil {
					return nil, err
				}
				return withTaskInferenceRequest(req, tc.endpoint), nil
			})
			if resp != nil {
				_ = resp.Body.Close()
			}
			if calls.Load() != tc.wantSends || (tc.wantSends == 1 && !errors.Is(err, io.ErrUnexpectedEOF)) || (tc.wantSends == 2 && err != nil) {
				t.Fatalf("sends=%d error=%v", calls.Load(), err)
			}
		})
	}
}
