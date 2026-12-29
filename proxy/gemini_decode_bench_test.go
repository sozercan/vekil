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

func benchmarkGeminiHistory(b *testing.B, calls int) []byte {
	b.Helper()
	type object = map[string]any
	turn := func(role string, part object) object {
		return object{"role": role, "parts": []object{part}}
	}
	contents := []object{turn("user", object{"text": "Review the code and suggest next steps."})}
	request := object{"generation_config": object{"temperature": 0.2}}
	if calls > 0 {
		schema := object{"type": "object", "properties": object{"path": object{"type": "string"}}}
		request["tools"] = []object{{"functionDeclarations": []object{{"name": "Read", "parameters": schema}}}}
	}
	line := "func handle(w http.ResponseWriter) {\n\tfmt.Fprintf(w, \"value %d\", 42)\n}\n"
	output := strings.Repeat(line, 4096/len(line)+1)[:4096]
	for i := range calls {
		id := fmt.Sprintf("call_%d", i)
		contents = append(contents,
			turn("model", object{"functionCall": object{"name": "Read", "id": id, "args": object{"path": "main.go"}}}),
			turn("user", object{"functionResponse": object{"name": "Read", "id": id, "response": object{"output": output}}}),
		)
	}
	request["contents"] = contents
	body, err := json.Marshal(request)
	if err != nil {
		b.Fatal(err)
	}
	return body
}

func BenchmarkGeminiRequest(b *testing.B) {
	for _, calls := range []int{0, 16, 1024} {
		body := benchmarkGeminiHistory(b, calls)
		b.Run(fmt.Sprintf("calls=%d", calls), func(b *testing.B) {
			b.Run("Decode", func(b *testing.B) {
				b.ReportAllocs()
				b.SetBytes(int64(len(body)))
				for b.Loop() {
					if _, err := decodeGeminiGenerateContentRequest(body); err != nil {
						b.Fatal(err)
					}
				}
			})
			for _, action := range []string{"countTokens", "generateContent"} {
				b.Run(action, func(b *testing.B) {
					benchmarkGeminiHandler(b, body, action, calls > 0)
				})
			}
		})
	}
}

func benchmarkGeminiHandler(b *testing.B, body []byte, action string, tools bool) {
	typ := "application/json"
	response := `{"id":"c","model":"gpt-4o","choices":[{"index":0,"message":{"role":"assistant","content":"x"},"finish_reason":"stop"}],"usage":{"prompt_tokens":123,"completion_tokens":1,"total_tokens":124}}`
	if action == "generateContent" && tools {
		typ = "text/event-stream"
		response = "data: " + strings.Replace(response, `"message"`, `"delta"`, 1) + "\n\ndata: [DONE]\n\n"
	}
	sends := 0
	h := newRoundTripTestProxyHandler(b, func(r *http.Request) (*http.Response, error) {
		sends++
		_ = r.Body.Close()
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {typ}}, Body: io.NopCloser(strings.NewReader(response))}, nil
	})
	run := func() {
		w := httptest.NewRecorder()
		h.HandleGeminiModels(w, httptest.NewRequest(http.MethodPost, "/v1beta/models/gpt-4o:"+action, bytes.NewReader(body)))
		if w.Code != 200 || !bytes.Contains(w.Body.Bytes(), []byte("123")) {
			b.Fatalf("%d: %s", w.Code, w.Body.String())
		}
	}
	run()
	b.ReportAllocs()
	b.SetBytes(int64(len(body)))
	for b.Loop() {
		run()
	}
	want := 1
	if action == "generateContent" {
		want += b.N
	}
	if sends != want {
		b.Fatalf("upstream sends = %d, want %d", sends, want)
	}
}
