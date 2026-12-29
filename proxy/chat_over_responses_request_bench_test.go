package proxy

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func BenchmarkChatOverResponsesRequest(b *testing.B) {
	bench := func(b *testing.B, body []byte) {
		b.ReportAllocs()
		b.SetBytes(int64(len(body)))
		for b.Loop() {
			if _, err := translateChatRequestToResponses(body, responsesChatRequestOptions{}); err != nil {
				b.Fatal(err)
			}
		}
	}
	b.Run("Small", func(b *testing.B) {
		bench(b, []byte(`{"model":"gpt-4o","messages":[{"role":"user","content":"hello"}]}`))
	})
	for _, size := range []int{64 << 10, 4 << 20} {
		for _, kind := range []string{"Text", "Image", "Tools"} {
			b.Run(fmt.Sprintf("%s/%dKiB", kind, size>>10), func(b *testing.B) {
				bench(b, chatOverResponsesBenchmarkBody(b, kind, size))
			})
		}
	}
}

func chatOverResponsesBenchmarkBody(b *testing.B, kind string, size int) []byte {
	type object = map[string]any
	request := object{"model": "gpt-4o"}
	messages := []object{{"role": "user", "content": "Review the code and suggest next steps."}}
	switch kind {
	case "Text":
		messages = append(messages, object{"role": "user", "content": strings.Repeat("abcd", size/4)})
	case "Image":
		url := "data:image/png;base64," + strings.Repeat("Pafx", size/8)
		image := object{"type": "image_url", "image_url": object{"url": url}}
		messages = append(messages, object{"role": "user", "content": []object{image, image}})
	case "Tools":
		line := "func handle(w http.ResponseWriter) {\n\tfmt.Fprintf(w, \"value %d\", 42)\n}\n"
		result := strings.Repeat(line, 4096/len(line)+1)[:4096]
		schema := object{"type": "object", "properties": object{"path": object{"type": "string"}}}
		request["tools"] = []object{{"type": "function", "function": object{"name": "Read", "parameters": schema}}}
		for i := range size / len(result) {
			id := fmt.Sprintf("call_%d", i)
			call := object{"id": id, "type": "function", "function": object{"name": "Read", "arguments": `{"path":"main.go"}`}}
			messages = append(messages,
				object{"role": "assistant", "tool_calls": []object{call}},
				object{"role": "tool", "tool_call_id": id, "content": result})
		}
	}
	request["messages"] = messages
	body, err := json.Marshal(request)
	if err != nil {
		b.Fatal(err)
	}
	return body
}
