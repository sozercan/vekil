package proxy

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func BenchmarkResponsesCompactionHistory(b *testing.B) {
	for _, tc := range []struct {
		name string
		item json.RawMessage
	}{
		{"plain", nil},
		{"mention", marshalBenchmarkResponsesHistoryMessage(b, "user", "tell me about compaction", 1, false)},
		{"source", marshalBenchmarkResponsesItem(b, map[string]any{
			"type": "function_call_output", "call_id": "call-bench-239",
			"output": strings.Repeat(`if n < limit && item.Type == "context_compaction" { return compaction(item) }`+"\n", 50),
		})},
		{"escaped", json.RawMessage(`{"type":"co\u006Dpaction","encrypted_content":"saved summary"}`)},
		{"synthetic", marshalBenchmarkResponsesItem(b, map[string]any{"type": "compaction", "encrypted_content": encodeSyntheticCompaction("saved summary")})},
		{"context", json.RawMessage(`{"type":"context_compaction","summary":"saved summary"}`)},
	} {
		b.Run(tc.name, func(b *testing.B) {
			history := benchmarkResponsesToolHistory(b, 240, 4096, false)
			if tc.name == "source" {
				history[len(history)-2] = tc.item
			} else if tc.item != nil {
				history = append(history, tc.item)
			}
			body := marshalBenchmarkResponsesPOSTRequest(b, history)
			h := newTestProxyHandler(b, func(w http.ResponseWriter, r *http.Request) {
				discardBenchmarkRequestBody(b, r)
				writeBenchmarkResponsesStream(b, w, "")
			})
			b.ReportAllocs()
			b.SetBytes(int64(len(body)))
			for b.Loop() {
				w := httptest.NewRecorder()
				h.HandleResponses(w, httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body)))
				if w.Code != http.StatusOK || !bytes.Contains(w.Body.Bytes(), []byte("response.completed")) {
					b.Fatalf("status %d: %s", w.Code, w.Body.String())
				}
			}
		})
	}
}
