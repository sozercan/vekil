package proxy

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sozercan/vekil/auth"
	"github.com/sozercan/vekil/logger"
)

func BenchmarkResponsesFailureTap(b *testing.B) {
	const delta = "event: response.output_text.delta\ndata: " + `{"type":"response.output_text.delta","delta":"a","output_index":0,"content_index":0}` + "\n\n"
	for _, frames := range []int{1, 128} {
		b.Run(fmt.Sprintf("frames=%d", frames), func(b *testing.B) {
			burst := bytes.Repeat([]byte(delta), frames)
			b.SetBytes(int64(len(burst)))
			b.ReportAllocs()
			for b.Loop() {
				tap := newResponsesFailureTap(b.Context(), nil, nil, nil, "")
				_, _ = tap.Write(burst)
			}
		})
	}
}

func BenchmarkStreamResponsesPipeWithFailureLog(b *testing.B) {
	wire := benchmarkResponsesChatTextFixture(2048)
	b.SetBytes(int64(len(wire)))
	b.ReportAllocs()
	for b.Loop() {
		w := &httptest.ResponseRecorder{}
		streamResponsesPipeWithFailureLog(b.Context(), nil, w, bytes.NewReader(wire), nil, nil, "")
	}
}

func BenchmarkHandleResponsesStructuredStream(b *testing.B) {
	const request = `{"model":"local","stream":true,"input":"Return JSON","text":{"format":{"type":"json_object"}}}`
	var stream strings.Builder
	for i := range 2048 {
		delta := "example"
		switch i {
		case 0:
			delta = `{"text":"`
		case 2047:
			delta = `"}`
		}
		writeBenchmarkResponsesEvent(&stream, "response.output_text.delta", map[string]any{
			"type": "response.output_text.delta", "delta": delta, "output_index": 0,
			"content_index": 0, "item_id": "msg_1", "sequence_number": i,
		})
	}
	stream.WriteString("event: response.completed\ndata: " + `{"type":"response.completed","response":{"status":"completed","usage":{"total_tokens":2058}}}` + "\n\n")
	wire := stream.String()
	h, err := NewProxyHandler(auth.NewTestAuthenticator("test-token"), logger.NewWithWriter(logger.LevelError, io.Discard),
		WithProvidersConfig(ProvidersConfig{Providers: []ProviderConfig{{
			ID: "local", Type: "openai-compatible", Default: true, BaseURL: "http://upstream.test", AuthType: "none",
			Models: []ProviderModelConfig{{PublicID: "local", Endpoints: []string{"/responses"}}},
		}}}))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(h.BeginShutdown)
	h.client = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return routeExecutorTestResponse(r, http.StatusOK, http.Header{"Content-Type": {"text/event-stream"}}, wire), nil
	})}
	b.SetBytes(int64(len(wire)))
	b.ReportAllocs()
	for b.Loop() {
		ctx, summary := WithRequestSummary(b.Context())
		r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/responses", strings.NewReader(request))
		w := &httptest.ResponseRecorder{}
		h.HandleResponses(w, r)
		if w.Code != http.StatusOK || summary.FailureStatus() != 0 || readSummaryForStats(summary).total != 2058 {
			b.Fatal("missing streamed completion", w.Code, summary.FailureStatus())
		}
	}
}
