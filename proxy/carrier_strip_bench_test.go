package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sozercan/vekil/auth"
	"github.com/sozercan/vekil/logger"
)

func BenchmarkAnthropicDirectCarrierStrip(b *testing.B) {
	plain := strings.Repeat("ask me a question. ", 24)
	code := strings.Repeat(`if x < 3 && ok {\n\tfmt.Println(\"hello\")\n}\n`, 10)
	for _, endpoint := range []struct {
		name, path, options, response string
		handle                        func(*ProxyHandler, http.ResponseWriter, *http.Request)
	}{
		{
			name: "Messages", path: providerEndpointMessages, options: `"max_tokens":64,`,
			response: `{"id":"msg_1","type":"message","role":"assistant","model":"claude-public","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":42,"output_tokens":1}}`,
			handle:   (*ProxyHandler).HandleAnthropicMessages,
		},
		{
			name: "CountTokens", path: providerEndpointMessagesCount,
			response: `{"input_tokens":42}`,
			handle:   (*ProxyHandler).HandleAnthropicMessagesCountTokens,
		},
	} {
		history := func(n int, text string) string {
			pair := `{"role":"user","content":[{"type":"text","text":"` + text + `"}]},{"role":"assistant","content":[{"type":"text","text":"` + strings.Repeat(`answer\n`, 64) + `"}]},`
			return `{"model":"claude-public",` + endpoint.options + `"messages":[` + strings.Repeat(pair, n) + `{"role":"user","content":"Hello"}]}`
		}
		large := history(128, plain)
		for _, tc := range []struct{ name, body string }{
			{"SmallPlain", history(0, plain)},
			{"SmallCode", history(1, code)},
			{"LargePlain", large},
			{"LargeCode", history(128, code)},
			{"EscapedCode", history(128, strings.ReplaceAll(code, "<", `\u003c`))},
			{"Carrier", strings.Replace(large, `"role":"assistant","content":[`, `"role":"assistant","content":[{"type":"thinking","thinking":"","signature":"vekil1.PAYLOAD"},`, 1)},
		} {
			b.Run(endpoint.name+"/"+tc.name, func(b *testing.B) {
				provider := ProviderConfig{
					ID: "native", Type: "anthropic-compatible", Default: true, BaseURL: "https://upstream.invalid", AuthType: "none",
					Models: []ProviderModelConfig{{PublicID: "claude-public", Deployment: "claude-public"}},
				}
				h, err := NewProxyHandler(auth.NewTestAuthenticator("test"), logger.NewWithWriter(logger.LevelError, io.Discard),
					WithProvidersConfig(ProvidersConfig{Providers: []ProviderConfig{provider}}))
				if err != nil {
					b.Fatal(err)
				}
				b.Cleanup(h.BeginShutdown)
				sends := 0
				h.client = &http.Client{Transport: handlerTestRoundTripFunc(func(r *http.Request) (*http.Response, error) {
					sends++
					if r.URL.Path != endpoint.path {
						b.Fatalf("unexpected upstream path: %s", r.URL.Path)
					}
					_, _ = io.Copy(io.Discard, r.Body)
					if err := r.Body.Close(); err != nil {
						return nil, err
					}
					return jsonHTTPResponse(endpoint.response), nil
				})}
				b.SetBytes(int64(len(tc.body)))
				b.ReportAllocs()
				for b.Loop() {
					w := httptest.NewRecorder()
					r := httptest.NewRequest(http.MethodPost, endpoint.path, strings.NewReader(tc.body))
					r.Header.Set("Content-Type", "application/json")
					endpoint.handle(h, w, r)
					if w.Code != http.StatusOK {
						b.Fatalf("status %d: %s", w.Code, w.Body.String())
					}
				}
				if sends != b.N {
					b.Fatalf("upstream sends = %d, want %d", sends, b.N)
				}
			})
		}
	}
}
