package proxy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/sozercan/vekil/models"
)

func TestChatBodyFieldInjectionMatchesJSONRewrite(t *testing.T) {
	bodies := []string{
		`{}`,
		` { } `,
		`{"model":"m"}`,
		`{"model":"m","tools":[]}`,
		`{"model":"m","tools":[{"type":"function"}]}`,
		`{"model":"m","tools":[{"type":"function"}],"stream":false}` + "\n",
		`{"tools":[{}],"tool_choice":"none"}`,
		`{"tools":[{}],"tool_choice":{"type":"none"}}`,
		`{"tools":[{}],"tool_choice":"auto","parallel_tool_calls":false}`,
		`{"tools":[{}],"parallel_tool_calls":true,"stream":false,"model":"m"}`,
		`{"stream_options":{"include_usage":false},"stream":true}`,
		`{"stream_options":null,"tools":[{}]}`,
		`{"stream":false,"messages":[{"content":"<a> \u003cb\u003e é"}],"stream_options":{"x":1}}`,
		`{"tools":[],"tools":[{}]}`,
		`{"\u0074ools":[{}]}`,
		`{"a":` + strings.Repeat("[", 80) + strings.Repeat("]", 80) + `,"tools":[{}]}`,
		`{"tools":[{}],}`,
		`{"tools":[{}]} trailing`,
		`[]`,
		`{"tools":[{}]`,
	}
	rewrite := func(body []byte, edit func(map[string]json.RawMessage) bool) []byte {
		var fields map[string]json.RawMessage
		if json.Unmarshal(body, &fields) != nil || !edit(fields) {
			return body
		}
		out, err := json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	cases := []struct {
		name string
		fast func([]byte) []byte
		edit func(map[string]json.RawMessage) bool
	}{
		{"inject parallel", injectParallelToolCalls, func(m map[string]json.RawMessage) bool {
			choice, hasChoice := m["tool_choice"]
			_, exists := m["parallel_tool_calls"]
			if exists || !nonEmptyJSONArray(m["tools"]) || hasChoice && openAIToolChoiceIsNone(choice) {
				return false
			}
			m["parallel_tool_calls"] = json.RawMessage("true")
			return true
		}},
		{"disable parallel", enforceParallelToolCallsFalse, func(m map[string]json.RawMessage) bool {
			_, exists := m["parallel_tool_calls"]
			if !exists && !nonEmptyJSONArray(m["tools"]) {
				return false
			}
			m["parallel_tool_calls"] = json.RawMessage("false")
			return true
		}},
		{"force stream", injectForceStream, func(m map[string]json.RawMessage) bool {
			m["stream"] = json.RawMessage("true")
			m["stream_options"] = json.RawMessage(`{"include_usage":true}`)
			return true
		}},
		{"stream usage", func(body []byte) []byte {
			before := string(body)
			out, injected := ensureStreamUsage(body)
			if injected == bytes.Equal(out, []byte(before)) {
				t.Errorf("ensureStreamUsage(%s) reported injected=%t for %s", before, injected, out)
			}
			return out
		}, func(m map[string]json.RawMessage) bool {
			if _, exists := m["stream_options"]; exists {
				return false
			}
			m["stream_options"] = json.RawMessage(`{"include_usage":true}`)
			return true
		}},
	}
	for _, tc := range cases {
		for _, body := range bodies {
			input := []byte(body)
			got := tc.fast(input)
			if string(input) != body {
				t.Fatalf("%s mutated its input %s", tc.name, body)
			}
			want := rewrite([]byte(body), tc.edit)
			var gotValue, wantValue any
			gotErr, wantErr := json.Unmarshal(got, &gotValue), json.Unmarshal(want, &wantValue)
			if (gotErr == nil) != (wantErr == nil) || !reflect.DeepEqual(gotValue, wantValue) {
				t.Errorf("%s(%s) = %s, want equivalent of %s", tc.name, body, got, want)
			}
		}
	}
}

func TestChatBodyFieldInjectionWinsOverCaseVariants(t *testing.T) {
	type decoded struct {
		Stream            bool `json:"stream"`
		ParallelToolCalls bool `json:"parallel_tool_calls"`
		StreamOptions     struct {
			IncludeUsage bool `json:"include_usage"`
		} `json:"stream_options"`
	}
	decode := func(body []byte) decoded {
		t.Helper()
		var got decoded
		if err := json.Unmarshal(body, &got); err != nil {
			t.Fatalf("decode %s: %v", body, err)
		}
		return got
	}
	forced := injectForceStream([]byte(`{"stream":false,"STREAM":false,"stream_options":{},"Stream_Options":{"include_usage":false},"tools":[{}]}`))
	if got := decode(forced); !got.Stream || !got.StreamOptions.IncludeUsage {
		t.Errorf("forced stream decodes as %+v from %s", got, forced)
	}
	disabled := enforceParallelToolCallsFalse([]byte(`{"parallel_tool_calls":true,"PARALLEL_TOOL_CALLS":true,"tools":[{}]}`))
	if got := decode(disabled); got.ParallelToolCalls {
		t.Errorf("disabled parallel calls decode as enabled from %s", disabled)
	}
	enabled := injectParallelToolCalls([]byte(`{"PARALLEL_TOOL_CALLS":false,"tools":[{}]}`))
	if got := decode(enabled); !got.ParallelToolCalls {
		t.Errorf("injected parallel calls decode as disabled from %s", enabled)
	}
	usage, injected := ensureStreamUsage([]byte(`{"STREAM_OPTIONS":{"include_usage":false},"stream":true}`))
	if got := decode(usage); !injected || !got.StreamOptions.IncludeUsage {
		t.Errorf("injected stream usage decodes as disabled from %s", usage)
	}
}

func FuzzAnthropicToolResultTextPreservesDecodedValue(f *testing.F) {
	for _, seed := range []string{
		`"plain"`, `""`, `"a\n\t\"b\\"`, `"<b>&amp;</b>"`, `"\u003cb\u003e"`, `"\/slash"`, `"\ud83d\ude00"`, `"\ud800"`,
		"\"\u2028\"", `"é"`, "\"\xff\"", `null`, ` "padded" `, `[{"type":"text","text":"block"}]`,
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, content string) {
		if !json.Valid([]byte(content)) {
			t.Skip()
		}
		want, _, wantErr := extractToolResultContent(json.RawMessage(content), 1)
		body, _ := json.Marshal([]map[string]any{{"type": "tool_result", "tool_use_id": "toolu_1", "content": json.RawMessage(content)}})
		translated, err := TranslateAnthropicToOpenAI(&models.AnthropicRequest{
			Model:    "m",
			Messages: []models.AnthropicMessage{{Role: "user", Content: body}},
		})
		if (err == nil) != (wantErr == nil) {
			t.Fatalf("translate error = %v, extract error = %v", err, wantErr)
		}
		if err != nil {
			return
		}
		got, err := json.Marshal(translated.Messages[0].Content)
		if err != nil {
			t.Fatal(err)
		}
		canonical, _ := json.Marshal(want)
		if !bytes.Equal(got, canonical) {
			t.Fatalf("content %q translated to %q, want %q", content, got, canonical)
		}
	})
}

func TestRawJSONPrefiltersDetectEscapedNames(t *testing.T) {
	for raw, want := range map[string]bool{
		`[{"type":"text","cache_control":{"type":"ephemeral"}}]`:         true,
		`[{"type":"text","Cache_Control":{"type":"ephemeral"}}]`:         true,
		`[{"type":"text","\u0063ache_control":{"type":"ephemeral"}}]`:    true,
		`[{"type":"text","cache\u005Fcontrol":{"type":"ephemeral"}}]`:    true,
		`[{"type":"text","text":"cache_controls \u003c_ snake_case _"}]`: false,
	} {
		if got := hasAnthropicChatCacheControl(json.RawMessage(raw)); got != want {
			t.Errorf("hasAnthropicChatCacheControl(%s) = %t, want %t", raw, got, want)
		}
	}
	id := "call_vekil_" + strings.Repeat("a", responsesChatReplayIDLength-len("call_vekil_"))
	for replayID, want := range map[string]bool{
		id: true, `\u0063` + id[1:]: true, `call\u005fvekil_` + id[11:]: true, `call_\u003c`: false,
	} {
		body := fmt.Sprintf(`{"messages":[{"role":"tool","tool_call_id":"%s","content":"\u003c"}]}`, replayID)
		if got := chatRequestContainsResponsesReplayID([]byte(body)); got != want {
			t.Errorf("chatRequestContainsResponsesReplayID(%s) = %t, want %t", body, got, want)
		}
	}
}

func TestReadBodyDoesNotTrustDeclaredLength(t *testing.T) {
	payload := strings.Repeat("x", 3*smallRequestBodyBufferSize)
	for _, declared := range []int64{int64(len(payload)), int64(len(payload)) - 1, int64(len(payload)) + 1, maxLargeRequestBodySize, -1} {
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(payload))
		req.ContentLength = declared
		body, err := readBodyWithLimit(req, maxLargeRequestBodySize)
		if err != nil || string(body) != payload {
			t.Fatalf("declared %d: read %d bytes, error %v", declared, len(body), err)
		}
		if cap(body) > maxRequestBodyPreallocation+smallRequestBodyBufferSize {
			t.Fatalf("declared %d: preallocated %d bytes", declared, cap(body))
		}
	}
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(payload))
	if _, err := readBodyWithLimit(req, int64(len(payload)-1)); readBodyStatusCode(err) != http.StatusRequestEntityTooLarge {
		t.Fatalf("over-limit error = %v", err)
	}
}

func BenchmarkLargeToolHistoryRequest(b *testing.B) {
	source := strings.Repeat("func handle(w http.ResponseWriter) {\n\tfmt.Fprintf(w, \"value %d\", 42)\n}\n", 56)
	for _, surface := range []string{"anthropic", "chat"} {
		for _, size := range []int{64 << 10, 4 << 20} {
			b.Run(fmt.Sprintf("%s/%dKiB", surface, size>>10), func(b *testing.B) {
				h := newTestProxyHandler(b, func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.Copy(io.Discard, r.Body)
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, "data: {\"id\":\"c\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"x\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
				})
				messages := []any{map[string]any{"role": "user", "content": "go"}}
				for i := range max(1, size/len(source)) {
					id := fmt.Sprintf("call_%d", i)
					if surface == "anthropic" {
						messages = append(messages,
							map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "tool_use", "id": id, "name": "Read", "input": map[string]any{}}}},
							map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": id, "content": source}}})
						continue
					}
					messages = append(messages,
						map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{"id": id, "type": "function", "function": map[string]any{"name": "Read", "arguments": "{}"}}}},
						map[string]any{"role": "tool", "tool_call_id": id, "content": source})
				}
				request := map[string]any{"model": "gpt-4o", "stream": true, "messages": messages}
				path, handle := "/v1/chat/completions", h.HandleOpenAIChatCompletions
				if surface == "anthropic" {
					path, handle = "/v1/messages", h.HandleAnthropicMessages
					request["max_tokens"] = 1024
					request["tools"] = []any{map[string]any{"name": "Read", "input_schema": map[string]any{"type": "object"}}}
				} else {
					request["tools"] = []any{map[string]any{"type": "function", "function": map[string]any{"name": "Read"}}}
				}
				body, err := json.Marshal(request)
				if err != nil {
					b.Fatal(err)
				}
				b.SetBytes(int64(len(body)))
				b.ReportAllocs()
				for b.Loop() {
					recorder := httptest.NewRecorder()
					handle(recorder, httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body)))
					if recorder.Code != http.StatusOK {
						b.Fatalf("status %d: %s", recorder.Code, recorder.Body.String())
					}
				}
			})
		}
	}
}
