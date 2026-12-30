package proxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"testing/synctest"

	"github.com/sozercan/vekil/auth"
	"github.com/sozercan/vekil/logger"
)

func TestNativeStreamDisconnectDuringIdleRead(t *testing.T) {
	const chat = `data: {"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"gpt-5","choices":[{"index":0,"delta":{"content":"hello"}}]}` + "\n\n"
	const message = "event: content_block_delta\ndata: " + `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hello"}}` + "\n\n"
	const stop = "event: message_stop\ndata: " + `{"type":"message_stop"}` + "\n\n"
	for _, tc := range []struct {
		name, deployment, prefix string
		failure                  int
	}{
		{"chat", "", chat, 499},
		{"explicit chat", "deployment-a", strings.Replace(chat, "gpt-5", "public-model", 1), 499},
		{"messages", "claude-public", message, 499},
		{"messages alias", "claude-upstream", message, 499},
		{"messages complete", "claude-public", message + stop, 0},
		{"messages alias complete", "claude-upstream", message + stop, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var sends atomic.Int32
				var upstream context.Context
				transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
					_ = r.Body.Close()
					sends.Add(1)
					upstream = r.Context()
					return &http.Response{
						Request: r, StatusCode: http.StatusOK, ContentLength: -1,
						Header: http.Header{"Content-Type": {"text/event-stream"}},
						Body:   newLifecyclePeekBlockBody(upstream, tc.prefix),
					}, nil
				})
				h := newRoundTripTestProxyHandler(t, transport)
				handle := (*ProxyHandler).HandleOpenAIChatCompletions
				r := lifecycleStreamRequest("/v1/chat/completions", `{"model":"gpt-5","stream":true,"messages":[{"role":"user","content":"hello"}]}`)
				if tc.deployment == "deployment-a" {
					h, _ = explicitRouteTestHandler(t, h.client, routeModePrimaryOnly, 1, 1, explicitRouteTestProvider("primary", "https://upstream.invalid", "fixture"))
					h.log = logger.NewWithWriter(logger.LevelError, io.Discard)
					r = lifecycleStreamRequest("/v1/chat/completions", `{"model":"public-model","stream":true,"messages":[{"role":"user","content":"hello"}]}`)
				} else if tc.deployment != "" {
					provider := ProviderConfig{
						ID: "native", Type: "anthropic-compatible", Default: true, BaseURL: "https://upstream.invalid", AuthType: "none",
						Models: []ProviderModelConfig{{PublicID: "claude-public", Deployment: tc.deployment}},
					}
					var err error
					h, err = NewProxyHandler(auth.NewTestAuthenticator("test"), logger.NewWithWriter(logger.LevelError, io.Discard), WithProvidersConfig(ProvidersConfig{Providers: []ProviderConfig{provider}}))
					if err != nil {
						t.Fatal(err)
					}
					h.client = &http.Client{Transport: transport}
					handle = (*ProxyHandler).HandleAnthropicMessages
					r = lifecycleStreamRequest("/v1/messages", `{"model":"claude-public","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hello"}]}`)
				}
				defer h.BeginShutdown()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				ctx, summary := WithRequestSummary(ctx)
				w := httptest.NewRecorder()
				done := make(chan struct{})
				go func() {
					defer close(done)
					handle(h, w, r.WithContext(ctx))
				}()
				synctest.Wait()
				if !w.Flushed || w.Body.String() != tc.prefix || upstream.Err() != nil {
					t.Fatalf("unexpected initial stream: %d %q", w.Code, w.Body.String())
				}
				cancel()
				synctest.Wait()
				select {
				case <-done:
				default:
					t.Fatal("client disconnect left the handler waiting for another event")
				}
				if upstream.Err() != context.Canceled || sends.Load() != 1 || w.Code != http.StatusOK || w.Body.String() != tc.prefix {
					t.Fatalf("upstream=%v sends=%d response=%d %q", upstream.Err(), sends.Load(), w.Code, w.Body.String())
				}
				if summary.FailureStatus() != tc.failure || summary.StatsSuppressed() {
					t.Fatalf("failure=%d suppressed=%v", summary.FailureStatus(), summary.StatsSuppressed())
				}
			})
		})
	}
}

func TestNativeStreamReadFailureAccounting(t *testing.T) {
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	expired, stop := context.WithTimeout(t.Context(), 0)
	defer stop()
	for _, tc := range []struct {
		name    string
		ctx     context.Context
		readErr error
		want    int
	}{
		{"disconnect with transport reset", canceled, io.ErrUnexpectedEOF, 499},
		{"disconnect with EOF", canceled, io.EOF, 499},
		{"deadline with EOF", expired, io.EOF, 0},
		{"independent EOF", t.Context(), io.EOF, http.StatusBadGateway},
		{"deadline with canceled read", expired, context.Canceled, 0},
		{"independent reset", t.Context(), io.ErrUnexpectedEOF, http.StatusBadGateway},
	} {
		for _, mode := range []string{"chat", "messages", "messages alias"} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				ctx, summary := WithRequestSummary(tc.ctx)
				w := httptest.NewRecorder()
				body := iotest.ErrReader(tc.readErr)
				switch mode {
				case "chat":
					onError := func(status int) { observeResponseFailureStatus(ctx, status) }
					streamOpenAIChatPassthroughWithLifecycle(w, io.NopCloser(body), "gpt-5", false, onError, nil, streamLifecycleHooks{clientCtx: ctx})
				case "messages":
					streamAnthropicPassthroughBody(ctx, w, body, "claude", "claude")
				case "messages alias":
					streamAnthropicPassthroughBody(ctx, w, body, "claude", "alias")
				}
				if got := summary.FailureStatus(); got != tc.want {
					t.Fatalf("failure = %d, want %d", got, tc.want)
				}
			})
		}
	}
}

func TestNativeStreamTerminalBeforeCanceledEOF(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, mode := range []string{"chat", "messages", "messages alias"} {
		t.Run(mode, func(t *testing.T) {
			ctx, summary := WithRequestSummary(ctx)
			w := httptest.NewRecorder()
			if mode == "chat" {
				onError := func(status int) { observeResponseFailureStatus(ctx, status) }
				body := io.NopCloser(strings.NewReader("data: [DONE]"))
				streamOpenAIChatPassthroughWithLifecycle(w, body, "gpt-5", false, onError, nil, streamLifecycleHooks{clientCtx: ctx})
			} else {
				body := strings.NewReader("event: message_stop\ndata: " + `{"type":"message_stop"}` + "\n\n")
				streamAnthropicPassthroughBody(ctx, w, body, "messages", mode)
			}
			if got := summary.FailureStatus(); got != 0 || !w.Flushed {
				t.Fatalf("terminal stream failure=%d flushed=%t", got, w.Flushed)
			}
		})
	}
}
