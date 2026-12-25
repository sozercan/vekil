package proxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sozercan/vekil/auth"
	"github.com/sozercan/vekil/logger"
)

const retryWaitTestBody = `{"error":{"code":"rate_limit_exceeded","message":"upstream detail"}}`

func retryWaitTestResponse(req *http.Request, status int, retryAfter string) *http.Response {
	headers := http.Header{"Content-Type": {"application/json"}}
	if retryAfter != "" {
		headers.Set("Retry-After", retryAfter)
	}
	return routeExecutorTestResponse(req, status, headers, retryWaitTestBody)
}

func retryWaitTestReset(req *http.Request) error {
	return &url.Error{Op: "Post", URL: req.URL.String(), Err: &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}}
}

func retryWaitTestInboundRequest(ctx context.Context) (*http.Request, error) {
	return http.NewRequestWithContext(ctx, http.MethodPost, "http://upstream.test/chat/completions", strings.NewReader(`{}`))
}

func TestRetryWaitBoundWithStreamingDeadline(t *testing.T) {
	httpDate := func(delay time.Duration) func() string {
		return func() string { return time.Now().Add(delay).UTC().Format(http.TimeFormat) }
	}
	literal := func(value string) func() string { return func() string { return value } }
	for _, tt := range []struct {
		name       string
		status     int
		retryAfter func() string
		wantSends  int32
		minWait    time.Duration
		maxWait    time.Duration
	}{
		{"429 3 seconds", http.StatusTooManyRequests, literal("3"), 2, 3 * time.Second, 3 * time.Second},
		{"429 60 seconds", http.StatusTooManyRequests, literal("60"), 2, time.Minute, time.Minute},
		{"429 at the bound", http.StatusTooManyRequests, literal("300"), 2, 5 * time.Minute, 5 * time.Minute},
		{"429 past the bound", http.StatusTooManyRequests, literal("301"), 1, 0, 0},
		{"429 3000 seconds", http.StatusTooManyRequests, literal("3000"), 1, 0, 0},
		{"429 near HTTP date", http.StatusTooManyRequests, httpDate(time.Minute), 2, time.Minute, time.Minute},
		{"429 distant HTTP date", http.StatusTooManyRequests, httpDate(50 * time.Minute), 1, 0, 0},
		{"503 without reset", http.StatusServiceUnavailable, literal(""), 2, time.Second, 1250 * time.Millisecond},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var sends atomic.Int32
				var retryAfter string
				h := &ProxyHandler{client: &http.Client{Transport: retryRoundTripFunc(func(req *http.Request) (*http.Response, error) {
					if sends.Add(1) == 1 {
						retryAfter = tt.retryAfter()
						return retryWaitTestResponse(req, tt.status, retryAfter), nil
					}
					return retryWaitTestResponse(req, http.StatusOK, ""), nil
				})}}
				ctx, cancel := h.newInferenceUpstreamContext(true)
				defer cancel()
				started := time.Now()
				resp, err := h.doInferenceWithRetry(func() (*http.Request, error) { return retryWaitTestInboundRequest(ctx) })
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = resp.Body.Close() }()
				waited := time.Since(started)
				if sends.Load() != tt.wantSends || waited < tt.minWait || waited > tt.maxWait {
					t.Fatalf("sends = %d after %s, want %d after [%s, %s]", sends.Load(), waited, tt.wantSends, tt.minWait, tt.maxWait)
				}
				if tt.wantSends > 1 {
					if resp.StatusCode != http.StatusOK {
						t.Fatalf("status = %d, want 200", resp.StatusCode)
					}
					return
				}
				body, err := io.ReadAll(resp.Body)
				if err != nil || resp.StatusCode != tt.status || resp.Header.Get("Retry-After") != retryAfter || string(body) != retryWaitTestBody {
					t.Fatalf("response = %d %v %s (%v), want the original upstream rejection", resp.StatusCode, resp.Header, body, err)
				}
			})
		})
	}
}

func TestStreamingHandlersReturnLongResetWithoutWaiting(t *testing.T) {
	for _, tt := range []struct {
		name, path, body string
		handle           func(*ProxyHandler, http.ResponseWriter, *http.Request)
	}{
		{"chat", "/v1/chat/completions", `{"model":"gpt-5","stream":true,"messages":[{"role":"user","content":"hello"}]}`, (*ProxyHandler).HandleOpenAIChatCompletions},
		{"messages", "/v1/messages", `{"model":"claude-sonnet-4.5","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"hello"}]}`, (*ProxyHandler).HandleAnthropicMessages},
		{"responses", "/v1/responses", `{"model":"gpt-5.4","input":"hello","stream":true}`, (*ProxyHandler).HandleResponses},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var sends atomic.Int32
				h := &ProxyHandler{
					auth: auth.NewTestAuthenticator("test-token"), log: logger.New(logger.LevelError), copilotURL: "http://upstream.test",
					client: &http.Client{Transport: retryRoundTripFunc(func(req *http.Request) (*http.Response, error) {
						sends.Add(1)
						return retryWaitTestResponse(req, http.StatusTooManyRequests, "3000"), nil
					})},
				}
				disableColdChatRouteDiscoveryForLegacyTest(h)
				w := httptest.NewRecorder()
				started := time.Now()
				tt.handle(h, w, httptest.NewRequest(http.MethodPost, tt.path, strings.NewReader(tt.body)))
				if waited := time.Since(started); sends.Load() != 1 || waited >= time.Second {
					t.Fatalf("handler sent %d requests over %s, want one immediate send", sends.Load(), waited)
				}
				if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") != "3000" || !strings.Contains(w.Body.String(), "upstream detail") {
					t.Fatalf("response = %d %v %s", w.Code, w.Header(), w.Body)
				}
			})
		})
	}
}

func TestInferenceRetryStopsAfterClientLeaves(t *testing.T) {
	for _, tt := range []struct {
		name     string
		inFlight time.Duration
		result   func(*http.Request) (*http.Response, error)
		wantErr  func(error) bool
		wantWait time.Duration
	}{
		{"during a rate-limit sleep", 0, func(req *http.Request) (*http.Response, error) {
			return retryWaitTestResponse(req, http.StatusTooManyRequests, "60"), nil
		}, func(err error) bool { return upstreamStatusCode(err, 0) == http.StatusTooManyRequests }, 5 * time.Second},
		{"during an attempt that then fails", 10 * time.Second, func(req *http.Request) (*http.Response, error) {
			return retryWaitTestResponse(req, http.StatusServiceUnavailable, ""), nil
		}, func(err error) bool { return upstreamStatusCode(err, 0) == http.StatusServiceUnavailable }, 10 * time.Second},
		{"during an attempt that is then reset", 10 * time.Second, func(req *http.Request) (*http.Response, error) {
			return nil, retryWaitTestReset(req)
		}, func(err error) bool { return errors.Is(err, context.Canceled) }, 10 * time.Second},
		{"during an attempt that then succeeds", 10 * time.Second, func(req *http.Request) (*http.Response, error) {
			return retryWaitTestResponse(req, http.StatusOK, ""), nil
		}, func(err error) bool { return err == nil }, 10 * time.Second},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var sends atomic.Int32
				h := &ProxyHandler{stats: newStatsCollector(), client: &http.Client{Transport: retryRoundTripFunc(func(req *http.Request) (*http.Response, error) {
					sends.Add(1)
					if err := sleepWithContext(req.Context(), tt.inFlight); err != nil {
						return nil, fmt.Errorf("in-flight attempt was canceled: %w", err)
					}
					return tt.result(req)
				})}}
				inbound, leave := context.WithCancel(markRetryStatsTracked(context.Background()))
				time.AfterFunc(5*time.Second, leave)
				ctx, cancel := h.newInferenceUpstreamContextFrom(inbound, true)
				defer cancel()
				started := time.Now()
				resp, err := h.doInferenceWithRetry(func() (*http.Request, error) { return retryWaitTestInboundRequest(ctx) })
				if resp != nil {
					_ = resp.Body.Close()
				}
				if waited := time.Since(started); waited != tt.wantWait || sends.Load() != 1 || !tt.wantErr(err) {
					t.Fatalf("returned after %s with %d sends and error %v", waited, sends.Load(), err)
				}
				if ctx.Err() != nil {
					t.Fatalf("detached upstream context ended: %v", ctx.Err())
				}
				if snap := h.stats.snapshot(); snap.Retries != 0 {
					t.Fatalf("retries = %d, want none counted for a client that left", snap.Retries)
				}
			})
		})
	}
}

func TestSharedRetryIgnoresOneClientLeaving(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var sends atomic.Int32
		h := &ProxyHandler{client: &http.Client{Transport: retryRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			if sends.Add(1) == 1 {
				return retryWaitTestResponse(req, http.StatusTooManyRequests, "60"), nil
			}
			return retryWaitTestResponse(req, http.StatusOK, ""), nil
		})}}
		inbound, leave := context.WithCancel(context.Background())
		time.AfterFunc(5*time.Second, leave)
		ctx, cancel := h.newInferenceUpstreamContextFrom(inbound, true)
		defer cancel()
		resp, err := h.doWithRetry(func() (*http.Request, error) { return retryWaitTestInboundRequest(ctx) })
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || sends.Load() != 2 {
			t.Fatalf("status = %d after %d sends, want 200 after 2", resp.StatusCode, sends.Load())
		}
	})
}
