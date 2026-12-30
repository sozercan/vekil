package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/sozercan/vekil/auth"
	"github.com/sozercan/vekil/logger"
)

func BenchmarkDirectAnthropicSSE(b *testing.B) {
	const request = `{"model":"claude-public","max_tokens":1024,"stream":true,"messages":[{"role":"user","content":"Hello"}]}`
	const delta = "event: content_block_delta\ndata: " + `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":" hello"}}` + "\n\n"
	const usage = "event: message_delta\ndata: " + `{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":256}}` + "\n\n"
	for _, tc := range []struct {
		name    string
		model   string
		events  string
		oneByte bool
	}{
		{"Text256", "claude-public", strings.Repeat(delta, 256), false},
		{"Text4", "claude-public", strings.Repeat(delta, 4), false},
		{"Alias256", "claude-origin", strings.Repeat(delta, 256), false},
		{"OneByte256", "claude-public", strings.Repeat(delta, 256), true},
		{"UsageOnly256", "claude-public", strings.Repeat(usage, 256), false},
	} {
		b.Run(tc.name, func(b *testing.B) {
			cfg := ProvidersConfig{Providers: []ProviderConfig{{
				ID: "native", Type: "anthropic-compatible", Default: true, BaseURL: "https://upstream.invalid", AuthType: "none",
				Models: []ProviderModelConfig{{PublicID: "claude-public", Deployment: tc.model}},
			}}}
			h, err := NewProxyHandler(auth.NewTestAuthenticator("test"), logger.NewWithWriter(logger.LevelError, io.Discard), WithProvidersConfig(cfg))
			if err != nil {
				b.Fatal(err)
			}
			stream := "event: message_start\ndata: " + `{"message":{"content":[],"id":"msg_1","model":"` + tc.model + `","role":"assistant","type":"message","usage":{"input_tokens":42,"output_tokens":0}},"type":"message_start"}` + "\n\n" +
				"event: content_block_start\ndata: " + `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}` + "\n\n" + tc.events +
				"event: content_block_stop\ndata: " + `{"type":"content_block_stop","index":0}` + "\n\n" + usage + "event: message_stop\ndata: " + `{"type":"message_stop"}` + "\n\n"
			h.client = &http.Client{Transport: handlerTestRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				defer func() {
					if err := r.Body.Close(); err != nil {
						b.Error(err)
					}
				}()
				if r.URL.Path != "/v1/messages" {
					b.Fatal(r.URL.Path)
				}
				_, _ = io.Copy(io.Discard, r.Body)
				var src io.Reader = strings.NewReader(stream)
				if tc.oneByte {
					src = iotest.OneByteReader(src)
				}
				return &http.Response{
					Request: r, StatusCode: http.StatusOK,
					Header: http.Header{"Content-Type": {"text/event-stream"}},
					Body:   io.NopCloser(src), ContentLength: int64(len(stream)),
				}, nil
			})}
			want := strings.Replace(stream, tc.model, "claude-public", 1)
			b.ReportAllocs()
			var w *httptest.ResponseRecorder
			for b.Loop() {
				w = httptest.NewRecorder()
				h.HandleAnthropicMessages(w, lifecycleStreamRequest("/v1/messages", request))
			}
			if w.Code != http.StatusOK || w.Body.String() != want {
				b.Fatalf("unexpected response: status %d, %d bytes", w.Code, w.Body.Len())
			}
		})
	}
}
