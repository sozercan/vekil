package proxy

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/sozercan/vekil/models"
)

func TestInspectOpenAIChatRequestFastStrictJSON(t *testing.T) {
	validFast := []string{
		`{"model":"model","messages":[{"role":"user","content":"hello"}]}`,
		` { "model" : "model", "messages" : [ { "role" : "user", "content" : [ { "type" : "text", "text" : "hello\\nworld" } ] } ], "stream": false, "temperature": -1.25e+2 } `,
		`{"model":"model","messages":[{"role":"user","content":"\u263a"}],"tools":[],"stream_options":null}`,
	}
	for _, body := range validFast {
		t.Run(body, func(t *testing.T) {
			if !json.Valid([]byte(body)) {
				t.Fatal("test fixture is not valid JSON")
			}
			strict, ok := inspectOpenAIChatRequestFast([]byte(body))
			if !ok {
				t.Fatal("strict inspection unexpectedly fell back")
			}
			validated := inspectOpenAIChatRequestWithJSON([]byte(body))
			validated.mode = parseOpenAIChatCompletionsModeWithJSON([]byte(body))
			if !reflect.DeepEqual(strict.validationErr, validated.validationErr) ||
				strict.mode != validated.mode || !bytes.Equal(strict.modelRaw, validated.modelRaw) {
				t.Fatalf("strict inspection = %+v, validated = %+v", strict, validated)
			}
		})
	}

	fallbacks := []string{
		`[]`,
		`{"\u006dodel":"model","messages":[{"role":"user","content":"hello"}]}`,
		`{"model":"model","messages":[{"role":"user","content":"hello"}],"stream":false,"stream":true}`,
		`{"model":"model","messages":[{"role":"user","content":"hello"}],"Stream":true}`,
		`{"model":"model","messages":` + strings.Repeat(`[`, maxFastRawJSONNestingDepth) + `0` + strings.Repeat(`]`, maxFastRawJSONNestingDepth) + `}`,
	}
	for _, body := range fallbacks {
		t.Run("fallback/"+body[:min(len(body), 48)], func(t *testing.T) {
			if !json.Valid([]byte(body)) {
				t.Fatal("fallback fixture is not valid JSON")
			}
			if _, ok := inspectOpenAIChatRequestFast([]byte(body)); ok {
				t.Fatal("strict inspection accepted a required fallback")
			}
		})
	}

	malformed := []string{
		``,
		`{"model":"model","messages":[}`,
		`{"model":"model" "messages":[]}`,
		`{"model":"model","messages":[],}`,
		`{"model":"model","messages":[1,]}`,
		`{"model":"model","messages":[],"bad":"\x"}`,
		`{"model":"model","messages":[],"bad":"\u12xz"}`,
		"{\"model\":\"model\",\"messages\":[],\"bad\":\"\n\"}",
		`{"model":"model","messages":[],"bad":01}`,
		`{"model":"model","messages":[],"bad":1.}`,
		`{"model":"model","messages":[],"bad":1e+}`,
		`{"model":"model","messages":[],"bad":truth}`,
		`{"model":"model","messages":[]} trailing`,
	}
	for _, body := range malformed {
		t.Run("malformed/"+body, func(t *testing.T) {
			if json.Valid([]byte(body)) {
				t.Fatal("malformed fixture is valid JSON")
			}
			if _, ok := inspectOpenAIChatRequestFast([]byte(body)); ok {
				t.Fatal("strict inspection accepted invalid JSON")
			}
		})
	}
}

func TestRawJSONStringScannersRejectInvalidUTF8(t *testing.T) {
	rawString := []byte{'"', 0xff, '"'}
	if _, _, _, _, ok := scanRawJSONString(rawString, 0); ok {
		t.Fatal("strict string scanner accepted invalid UTF-8")
	}

	body := append([]byte(`{"model":"`), 0xff)
	body = append(body, []byte(`","messages":[]}`)...)
	if !json.Valid(body) {
		t.Fatal("encoding/json compatibility fixture is not valid JSON")
	}
	if _, ok := inspectOpenAIChatRequestFast(body); ok {
		t.Fatal("fast request inspection accepted invalid UTF-8 instead of falling back")
	}
	if got, want := extractOpenAIChatCompletionsRequestModel(body), "\ufffd"; got != want {
		t.Fatalf("decoded model = %q, want replacement-rune model %q", got, want)
	}
}

func FuzzInspectOpenAIChatRequestFastStrictJSON(f *testing.F) {
	for _, seed := range [][]byte{
		[]byte(`{"model":"model","messages":[{"role":"user","content":"hello"}],"stream":false}`),
		[]byte(`{"model":"model","messages":[{"role":"user","content":[{"type":"text","text":"hello\\nworld"}]}],"tools":[]}`),
		[]byte(`{"model":"model","messages":[],"temperature":-1.25e+2,"metadata":{"nested":[true,false,null]}}`),
		[]byte(`{"model":"model","messages":[}`),
	} {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, body []byte) {
		strict, ok := inspectOpenAIChatRequestFast(body)
		if !ok {
			return
		}
		if !json.Valid(body) {
			t.Fatalf("strict inspection accepted invalid JSON: %q", body)
		}
		validated := inspectOpenAIChatRequestWithJSON(body)
		validated.mode = parseOpenAIChatCompletionsModeWithJSON(body)
		if !reflect.DeepEqual(strict.validationErr, validated.validationErr) ||
			strict.mode != validated.mode || !bytes.Equal(strict.modelRaw, validated.modelRaw) {
			t.Fatalf("strict inspection = %+v, validated = %+v for %q", strict, validated, body)
		}
	})
}

func TestResponseStringRunMatchesScalar(t *testing.T) {
	check := func(p []byte) {
		t.Helper()
		scalar := routeAttemptEnvelopeExtractor{token: envelopeString, state: envelopeValue}
		want := 0
		for i, c := range p {
			if !scalar.consume(c) || scalar.token == envelopeBetweenTokens {
				break
			}
			if scalar.token == envelopeString {
				want = i + 1
			}
		}
		if got := responseStringRun(p); got != want {
			t.Fatalf("run in %q = %d, scalar = %d", p, got, want)
		}
	}
	for offset := range 24 {
		p := []byte(strings.Repeat("x", 24))
		for c := range 256 {
			p[offset] = byte(c)
			check(p)
		}
	}
	for _, text := range []string{`01234567\"\\\/\b\f\n\r\t\uAb09\ud800世界"`, `0123456\u012g`, `0123456789\q`} {
		for end := 0; end <= len(text); end++ {
			check([]byte(text[:end]))
		}
	}
}

func TestCanonicalChatMessageStringMatchesStrictScanner(t *testing.T) {
	for _, content := range []string{`""`, `"0123456789\"\\\n\uAf09世界"`, `"\ud800"`, `"truncated`, `"\u012"`, `"\x"`, "\"raw\ncontrol\"", "\"invalid\xff\""} {
		message := []byte(`{"role":"assistant","content":` + content + `}`)
		end, ok := inspectCanonicalChatMessage(message, 0)
		_, _, _, _, valid := scanRawJSONString([]byte(content), 0)
		if ok != valid || ok && end != len(message) {
			t.Fatalf("message %q: end=%d ok=%t, strict string valid=%t", message, end, ok, valid)
		}
	}
}

func TestInspectCanonicalOpenAIChatCompletionResponseFast(t *testing.T) {
	tests := []struct {
		name           string
		body           string
		requestedModel string
		wantOK         bool
		wantPrompt     int
		wantCompletion int
		wantTotal      int
	}{
		{
			name:           "canonical",
			requestedModel: "public-model",
			body:           `{"id":"chat-1","object":"chat.completion","created":1,"model":"upstream-model","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":2,"completion_tokens":3,"total_tokens":5}}`,
			wantOK:         true,
			wantPrompt:     2,
			wantCompletion: 3,
			wantTotal:      5,
		},
		{
			name:           "canonical whitespace and unknown fields",
			requestedModel: "public-model",
			body: ` {
				"id": "chat-1", "object": "chat.completion", "created": 1,
				"model": "upstream-model", "vendor": {"nested": [1, 2, 3]},
				"choices": [{"index": 0, "message": {"role": "assistant", "content": ["ok"]}, "finish_reason": "stop", "logprobs": null}],
				"usage": {"prompt_tokens": 2, "completion_tokens": 3, "total_tokens": 5, "vendor": true}
			} `,
			wantOK:         true,
			wantPrompt:     2,
			wantCompletion: 3,
			wantTotal:      5,
		},
		{
			name:           "empty choices are canonical",
			requestedModel: "public-model",
			body:           `{"id":"chat-1","object":"chat.completion","created":1,"model":"upstream-model","choices":[],"usage":{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0}}`,
			wantOK:         true,
		},
		{
			name:   "missing model allowed without requested model",
			body:   `{"id":"chat-1","object":"chat.completion","created":1,"choices":[],"usage":{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0}}`,
			wantOK: true,
		},
		{
			name:           "missing id falls back",
			requestedModel: "public-model",
			body:           `{"object":"chat.completion","created":1,"model":"upstream-model","choices":[],"usage":{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0}}`,
		},
		{
			name:           "null created falls back",
			requestedModel: "public-model",
			body:           `{"id":"chat-1","object":"chat.completion","created":null,"model":"upstream-model","choices":[],"usage":{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0}}`,
		},
		{
			name:           "zero created falls back",
			requestedModel: "public-model",
			body:           `{"id":"chat-1","object":"chat.completion","created":0,"model":"upstream-model","choices":[],"usage":{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0}}`,
		},
		{
			name:           "zero total with nonzero components falls back",
			requestedModel: "public-model",
			body:           `{"id":"chat-1","object":"chat.completion","created":1,"model":"upstream-model","choices":[],"usage":{"prompt_tokens":2,"completion_tokens":3,"total_tokens":0}}`,
		},
		{
			name:           "missing message role falls back",
			requestedModel: "public-model",
			body:           `{"id":"chat-1","object":"chat.completion","created":1,"model":"upstream-model","choices":[{"index":0,"message":{"content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0}}`,
		},
		{
			name:           "null message content falls back",
			requestedModel: "public-model",
			body:           `{"id":"chat-1","object":"chat.completion","created":1,"model":"upstream-model","choices":[{"index":0,"message":{"role":"assistant","content":null},"finish_reason":"stop"}],"usage":{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0}}`,
		},
		{
			name:           "provider tool shape falls back",
			requestedModel: "public-model",
			body:           `{"id":"chat-1","object":"chat.completion","created":1,"model":"upstream-model","choices":[{"index":0,"message":{"role":"assistant","content":""},"finish_reason":"tool_calls","tool_calls":[]}],"usage":{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0}}`,
		},
		{
			name:           "typed usage details",
			wantOK:         true,
			wantPrompt:     1,
			wantCompletion: 2,
			wantTotal:      3,
			requestedModel: "public-model",
			body:           `{"id":"chat-1","object":"chat.completion","created":1,"model":"upstream-model","choices":[],"usage":{"prompt_tokens":1,"completion_tokens":2,"total_tokens":3,"prompt_tokens_details":{"cached_tokens":1}}}`,
		},
		{
			name:           "last usage replaces earlier reasoning tokens",
			body:           `{"id":"c","object":"chat.completion","created":1,"model":"m","choices":[],"usage":{"prompt_tokens":1,"completion_tokens":8,"total_tokens":9,"reasoning_tokens":7},"usage":{"prompt_tokens":2,"completion_tokens":3,"total_tokens":5}}`,
			wantOK:         true,
			wantPrompt:     2,
			wantCompletion: 3,
			wantTotal:      5,
		},
		{
			name:           "empty final details replace cached and reasoning tokens",
			body:           `{"id":"c","object":"chat.completion","created":1,"model":"m","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15,"prompt_tokens_details":{"cached_tokens":8},"prompt_tokens_details":{},"completion_tokens_details":{"reasoning_tokens":4},"completion_tokens_details":{}}}`,
			wantOK:         true,
			wantPrompt:     10,
			wantCompletion: 5,
			wantTotal:      15,
		},
		{
			name:           "case-folded usage details fall back",
			requestedModel: "public-model",
			body:           `{"id":"chat-1","object":"chat.completion","created":1,"model":"upstream-model","choices":[],"usage":{"prompt_tokens":1,"completion_tokens":2,"total_tokens":3,"Prompt_Tokens_Details":{"cached_tokens":1},"Completion_Tokens_Details":{"reasoning_tokens":2}}}`,
		},
		{
			name:           "case-folded top-level usage alias falls back",
			requestedModel: "public-model",
			body:           `{"id":"chat-1","object":"chat.completion","created":1,"model":"upstream-model","choices":[],"usage":{"prompt_tokens":1,"completion_tokens":2,"total_tokens":3},"Usage":{"prompt_tokens":4,"completion_tokens":5,"total_tokens":9}}`,
		},
		{
			name:           "case-folded token aliases fall back",
			requestedModel: "public-model",
			body:           `{"id":"chat-1","object":"chat.completion","created":1,"model":"upstream-model","choices":[],"usage":{"prompt_tokens":1,"Prompt_Tokens":4,"completion_tokens":2,"Completion_Tokens":5,"total_tokens":3,"Total_Tokens":9}}`,
		},
		{
			name:           "case-folded reasoning token alias falls back",
			requestedModel: "public-model",
			body:           `{"id":"chat-1","object":"chat.completion","created":1,"model":"upstream-model","choices":[],"usage":{"prompt_tokens":1,"completion_tokens":2,"total_tokens":3,"Reasoning_Tokens":2}}`,
		},
		{
			name:           "escaped key falls back",
			requestedModel: "public-model",
			body:           `{"\u0069d":"chat-1","object":"chat.completion","created":1,"model":"upstream-model","choices":[],"usage":{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0}}`,
		},
		{
			name:           "escaped nested key falls back",
			requestedModel: "public-model",
			body:           `{"id":"chat-1","object":"chat.completion","created":1,"model":"upstream-model","choices":[{"index":0,"message":{"\u0072ole":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0}}`,
		},
		{
			name:           "earlier invalid duplicate falls back",
			requestedModel: "public-model",
			body:           `{"id":null,"id":"chat-1","object":"chat.completion","created":1,"model":"upstream-model","choices":[],"usage":{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0}}`,
		},
		{
			name:           "malformed unknown value falls back",
			requestedModel: "public-model",
			body:           `{"id":"chat-1","object":"chat.completion","created":1,"model":"upstream-model","choices":[],"usage":{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0},"vendor":[1,]}`,
		},
		{
			name:           "invalid JSON falls back",
			requestedModel: "public-model",
			body:           `{"id":"chat-1"`,
		},
	}
	tests = append(tests, struct {
		name           string
		body           string
		requestedModel string
		wantOK         bool
		wantPrompt     int
		wantCompletion int
		wantTotal      int
	}{
		name:           "deep unknown value falls back",
		requestedModel: "public-model",
		body: `{"id":"chat-1","object":"chat.completion","created":1,"model":"upstream-model","choices":[],"usage":{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0},"vendor":` +
			strings.Repeat(`[`, maxFastRawJSONNestingDepth) + `0` + strings.Repeat(`]`, maxFastRawJSONNestingDepth) + `}`,
	})

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			usage, _, ok := inspectCanonicalOpenAIChatCompletionResponse([]byte(tt.body), tt.requestedModel)
			if ok != tt.wantOK {
				t.Fatalf("ok = %t, want %t", ok, tt.wantOK)
			}
			if !ok {
				return
			}
			assertLastChatUsage(t, []byte(tt.body), usage)
			if usage.PromptTokens != tt.wantPrompt || usage.CompletionTokens != tt.wantCompletion || usage.TotalTokens != tt.wantTotal {
				t.Fatalf("usage = %+v, want prompt=%d completion=%d total=%d", usage, tt.wantPrompt, tt.wantCompletion, tt.wantTotal)
			}
		})
	}
}

func TestCaseFoldedOpenAIUsageDetailsUseTypedFallback(t *testing.T) {
	body := []byte(`{"id":"chat-1","object":"chat.completion","created":1,"model":"upstream-model","choices":[],"usage":{"prompt_tokens":11,"completion_tokens":7,"total_tokens":18,"Prompt_Tokens_Details":{"cached_tokens":3},"Completion_Tokens_Details":{"reasoning_tokens":2}}}`)
	if _, _, canonical := inspectCanonicalOpenAIChatCompletionResponse(body, "public-model"); canonical {
		t.Fatal("case-folded usage details unexpectedly used the canonical fast path")
	}

	normalized, _, err := normalizeOpenAIChatCompletionResponse(body, "public-model", time.Unix(1, 0))
	if err != nil {
		t.Fatalf("normalizeOpenAIChatCompletionResponse() error = %v", err)
	}
	usage := sniffOpenAIUsage(normalized)
	if usage == nil || usage.PromptTokensDetails == nil || usage.CompletionTokensDetails == nil {
		t.Fatalf("typed usage fallback = %+v, want both detail blocks", usage)
	}
	if usage.PromptTokensDetails.CachedTokens != 3 || usage.CompletionTokensDetails.ReasoningTokens != 2 {
		t.Fatalf("typed usage details = %+v/%+v, want cached=3 reasoning=2", usage.PromptTokensDetails, usage.CompletionTokensDetails)
	}
}

func TestCaseFoldedOpenAIUsageAliasesUseTypedFallback(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{
			name: "top-level usage alias",
			body: `{"id":"chat-1","object":"chat.completion","created":1,"model":"upstream-model","choices":[],"usage":{"prompt_tokens":1,"completion_tokens":2,"total_tokens":3},"Usage":{"prompt_tokens":11,"completion_tokens":7,"total_tokens":18}}`,
		},
		{
			name: "nested token aliases",
			body: `{"id":"chat-1","object":"chat.completion","created":1,"model":"upstream-model","choices":[],"usage":{"prompt_tokens":1,"Prompt_Tokens":11,"completion_tokens":2,"Completion_Tokens":7,"total_tokens":3,"Total_Tokens":18}}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := []byte(tt.body)
			if _, _, canonical := inspectCanonicalOpenAIChatCompletionResponse(body, "public-model"); canonical {
				t.Fatal("case-folded usage alias unexpectedly used the canonical fast path")
			}

			normalized, changed, err := normalizeOpenAIChatCompletionResponse(body, "public-model", time.Unix(1, 0))
			if err != nil {
				t.Fatalf("normalizeOpenAIChatCompletionResponse() error = %v", err)
			}
			if changed || !bytes.Equal(normalized, body) {
				t.Fatal("canonical response changed before typed usage fallback")
			}
			usage := sniffOpenAIUsage(normalized)
			if usage == nil || usage.PromptTokens != 11 || usage.CompletionTokens != 7 || usage.TotalTokens != 18 {
				t.Fatalf("typed usage fallback = %+v, want 11/7/18", usage)
			}
		})
	}
}

func FuzzInspectCanonicalOpenAIChatCompletionResponseFastStrictJSON(f *testing.F) {
	for _, seed := range [][]byte{
		[]byte(`{"id":"chat-1","object":"chat.completion","created":1,"model":"upstream-model","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":2,"completion_tokens":3,"total_tokens":5}}`),
		[]byte(` {"id":"chat-1","object":"chat.completion","created":1,"model":"upstream-model","choices":[],"usage":{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0},"vendor":{"nested":[true,false,null]}} `),
		[]byte(`{"id":"chat-1","object":"chat.completion","created":1,"model":"upstream-model","choices":[],"usage":{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0},"vendor":[1,]}`),
	} {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, body []byte) {
		usage, _, ok := inspectCanonicalOpenAIChatCompletionResponse(body, "public-model")
		if !ok {
			return
		}
		assertLastChatUsage(t, body, usage)
	})
}

func assertLastChatUsage(t *testing.T, body []byte, got models.OpenAIUsage) {
	t.Helper()
	response, err := decodeRawJSONObject(body)
	if err != nil {
		t.Fatalf("strict inspection accepted invalid JSON %q: %v", body, err)
	}
	fields, err := decodeRawJSONObject(response["usage"])
	if err != nil {
		t.Fatal(err)
	}
	var want models.OpenAIUsage
	if err := json.Unmarshal(mustJSON(t, fields), &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("usage = %s, want %s for %q", mustJSON(t, got), mustJSON(t, want), body)
	}
}
