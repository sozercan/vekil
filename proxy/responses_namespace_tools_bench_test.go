package proxy

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func BenchmarkHandleResponsesCopilotNamespace(b *testing.B) {
	body := []byte(`{"model":"grok-4.7","stream":true,"input":"hello","tools":` + namespaceTestCatalog + `}`)
	run := func(b *testing.B, stream, want []byte) {
		h := newTestProxyHandler(b, func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write(stream)
		})
		b.ReportAllocs()
		for b.Loop() {
			rec := httptest.NewRecorder()
			h.HandleResponses(rec, httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body)))
			if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), want) {
				b.Fatalf("status=%d, got %d bytes, want %d", rec.Code, rec.Body.Len(), len(want))
			}
		}
	}
	for _, deltas := range []int{32, 2048} {
		b.Run(fmt.Sprintf("Text%d", deltas), func(b *testing.B) {
			stream := benchmarkResponsesChatTextFixture(deltas)
			run(b, stream, stream)
		})
	}
	b.Run("ParallelTools", func(b *testing.B) {
		alias := policyResponsesStableToolAlias(policyResponsesToolDescriptor{Kind: "function", Name: "run", Namespace: "shell"})
		stream := benchmarkResponsesChatToolFixture(32, 1)
		for i := range 32 {
			stream = bytes.ReplaceAll(stream, fmt.Appendf(nil, `"tool_%d"`, i), []byte(`"`+alias+`"`))
		}
		want := bytes.ReplaceAll(stream, []byte(`"name":"`+alias+`"`), []byte(`"name":"run","namespace":"shell"`))
		run(b, stream, want)
	})
}
