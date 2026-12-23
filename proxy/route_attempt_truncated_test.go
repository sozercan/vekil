package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestTruncatedResponsesAttemptIsAcceptedUsage(t *testing.T) {
	const response = `{"id":"r1","status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hello"}]}],"usage":{"input_tokens":10,"output_tokens":20,"total_tokens":30}}`
	for _, stream := range []string{"true", "false"} {
		t.Run("stream="+stream, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if stream == "false" {
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, response)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, responsesRouteSSE("response.output_text.delta", `{"type":"response.output_text.delta","delta":"hello"}`)+
					responsesRouteSSE("response.incomplete", `{"type":"response.incomplete","response":`+response+`}`))
			}))
			defer upstream.Close()
			store, err := newStateBindingStore(stateBindingStoreConfig{})
			if err != nil {
				t.Fatal(err)
			}
			h, _ := durableWireHandler(t, store, explicitRouteTestProvider("issuer", upstream.URL, "fixture-key"))
			h.stats = newStatsCollector()
			recorder := httptest.NewRecorder()
			h.HandleResponses(recorder, httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"public-model","stream":`+stream+`,"input":"hi"}`)))
			if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), "hello") {
				t.Fatalf("status=%d body=%s", recorder.Code, recorder.Body.String())
			}
			stats := h.stats.snapshot()
			if len(stats.RecentAttempts) != 1 || stats.RecentAttempts[0].Outcome != routeAttemptOutcomeSucceeded {
				t.Fatalf("attempts = %+v, want one succeeded attempt", stats.RecentAttempts)
			}
			if stats.WastedUsage.TotalTokens != 0 {
				t.Fatalf("wasted usage = %+v, want none", stats.WastedUsage)
			}
		})
	}
}
