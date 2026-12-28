package proxy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func BenchmarkResponsesToolHistoryRequest(b *testing.B) {
	for _, tc := range []struct {
		name, marker, line string
	}{
		{"plain", "ABCDEF", "return fmt.Sprintf(\"value: %d\", n)\n"},
		{"oneHTML", `\u003c`, "return fmt.Sprintf(\"value: %d\", n)\n"},
		{"oneUnicode", `\u2603`, "return fmt.Sprintf(\"value: %d\", n)\n"},
		{"denseHTML", "ABCDEF", "if n < limit && n > 0 { return n }\n"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			source := strings.Repeat(tc.line, 4096/len(tc.line))
			var input []map[string]string
			for i := range 256 {
				id := fmt.Sprintf("call_%d", i)
				input = append(input,
					map[string]string{"type": "function_call", "name": "read", "call_id": id, "arguments": `{"path":"main.go"}`},
					map[string]string{"type": "function_call_output", "call_id": id, "output": source})
			}
			body, err := json.Marshal(map[string]any{
				"model": "gpt-5.4", "instructions": "check ABCDEF", "input": input,
				"tools": json.RawMessage(`[{"type":"function","name":"read","description":"Read a source file","parameters":{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}}]`),
			})
			if err != nil {
				b.Fatal(err)
			}
			body = bytes.Replace(body, []byte("ABCDEF"), []byte(tc.marker), 1)
			h := newTestProxyHandler(b, func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"id":"resp_123","status":"completed","output":[]}`)
			})
			b.Run("handler", func(b *testing.B) {
				b.ReportAllocs()
				b.SetBytes(int64(len(body)))
				for b.Loop() {
					w := httptest.NewRecorder()
					h.HandleResponses(w, httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body)))
					if w.Code != http.StatusOK {
						b.Fatalf("status %d: %s", w.Code, w.Body.String())
					}
				}
			})
			b.Run("rewrite", func(b *testing.B) {
				b.ReportAllocs()
				b.SetBytes(int64(len(body)))
				for b.Loop() {
					out := h.rewriteResponsesRequestBodyForModel(body, "gpt-5.4", "responses", true)
					if _, trigger, err := compactTriggerRequestFields(out); err != nil || trigger || !bytes.Equal(out, body) {
						b.Fatalf("unexpected rewrite: trigger=%v err=%v", trigger, err)
					}
				}
			})
		})
	}
}
