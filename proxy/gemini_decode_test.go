package proxy

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"
)

func TestGeminiRequestNormalization(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		fast bool
	}{
		{"null and empty", ` {"contents":[{"parts":[]},{"parts":null}],"tools":[],"system_instruction":null,"tool_config":null} `, true},
		{"aliases", `{"generation_config":{"thinking_config":{"include_thoughts":true}},"contents":[{"parts":[{"function_response":{"parts":[{"inline_data":{"mime_type":"image/png","data":"AQ=="}}]}}]}]}`, true},
		{"opaque arguments", `{"contents":[{"parts":[{"function_call":{"args":{"top_p":1E-003,"top_p":9007199254740993,"x":["<>&","\ud800","🌐"]}}}]}]}`, true},
		{"opaque schema", `{"tools":[{"function_declarations":[{"parameters_json_schema":{"properties":{"file_data":{"unknown":true},"fileData":{},"\u0061":0,"a":1}}}]}]}`, true},
		{"escaped key", `{"\u0063ontents":[{"parts":[{"te\u0078t":"ok"}]}]}`, false},
		{"repeated key", `{"contents":[null],"contents":[{"parts":[{"text":"a","text":"b"}]}]}`, false},
		{"invalid UTF-8", "{\"contents\":[{\"parts\":[{\"text\":\"\xff\"}]}]}", false},
		{"deep leaf", `{"labels":` + strings.Repeat("[", 80) + `0` + strings.Repeat("]", 80) + `}`, false},
		{"object budget", `{"contents":[` + strings.Repeat(`{},`, maxFastGeminiObjects-1) + `{}]}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(tc.body)
			s := geminiRequestScanner{body: body, remainingObjects: maxFastGeminiObjects}
			_, end, ok := s.object(0, geminiRequestNode)
			if fast := ok && skipRawJSONSpace(body, end) == len(body); fast != tc.fast {
				t.Fatalf("fast scan = %t, want %t", fast, tc.fast)
			}
			want, err := normalizeGeminiJSON(body, geminiRequestNode, "request", false)
			if err != nil {
				t.Fatal(err)
			}
			got, err := normalizeGeminiRequest(body)
			if err != nil || !bytes.Equal(got, want) || string(body) != tc.body {
				t.Fatalf("normalized = %.300s, %v; want %.300s; input changed = %t", got, err, want, string(body) != tc.body)
			}
		})
	}
}

func TestGeminiRequestNormalizationErrors(t *testing.T) {
	for _, tc := range []struct{ body, message string }{
		{`{"contents":[{"parts":[null]}]}`, `request.contents[0].parts[0] must be a JSON object`},
		{`{"contents":[{"parts":{}}]}`, `request.contents[0].parts must be a JSON array`},
		{`{"contents":[{"parts":[{"inline_data":{"mime_type":"x","mimeType":"y"}}]}]}`, `request.contents[0].parts[0].inlineData contains duplicate field "mimeType"`},
		{`{"contents":[{"parts":[{"function_call":{"Args":{}}}]}]}`, `request.contents[0].parts[0].functionCall.Args is not supported or unknown`},
		{`{"contents":[]} []`, `request must be a JSON object`},
		{`{"contents":[{},]}`, `request must be a JSON object`},
		{`{"generation_config":nul}`, `request must be a JSON object`},
		{`{"labels":` + strings.Repeat("[", 10000) + `0` + strings.Repeat("]", 10000) + `}`, `request must be a JSON object`},
		{`{"contents":[{"parts":[{"text":123}]}]}`, `invalid JSON in request body`},
	} {
		_, err := decodeGeminiGenerateContentRequest([]byte(tc.body))
		if e, ok := err.(*geminiProtocolError); !ok || e.statusCode != 400 || e.status != "INVALID_ARGUMENT" || e.message != tc.message {
			t.Errorf("decode %.100s: got %#v, want INVALID_ARGUMENT: %s", tc.body, err, tc.message)
		}
	}
}

func FuzzGeminiRequestNormalization(f *testing.F) {
	for _, body := range []string{
		`{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}`,
		`{"contents":[{"parts":[{"function_response":{"response":{"a":[true,null,1.20e-3],"a":{}}}}]}]}`,
		`{"generation_config":{"response_schema":{"properties":{"top_p":{}}}},"tools":[]}`,
		`{"generation_config":null,"generationConfig":{}}`, `{"contents":null,"contents":[]}`,
		`{"labels":{"x":01}}`, `{"contents":[`, `null`, `{}`,
	} {
		f.Add([]byte(body))
	}
	f.Fuzz(func(t *testing.T, body []byte) {
		original := bytes.Clone(body)
		want, wantErr := normalizeGeminiJSON(body, geminiRequestNode, "request", false)
		got, err := normalizeGeminiRequest(body)
		if !bytes.Equal(body, original) || (err == nil) != (wantErr == nil) || !bytes.Equal(got, want) {
			t.Fatalf("normalized = %.300s, %v; want %.300s, %v; input changed = %t", got, err, want, wantErr, !bytes.Equal(body, original))
		}
	})
}

func TestGeminiCountTokensCanonicalChatHash(t *testing.T) {
	body := []byte(`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}],"seed":9007199254740993}`)
	canonical := `{"messages":[{"content":"hi","role":"user"}],"model":"gpt-4o","seed":9007199254740993}`
	want := fmt.Sprintf("%x", sha256.Sum256([]byte(canonical)))
	if got, err := hashOpenAIRequest(body); err != nil || got != want {
		t.Fatalf("hash = %q, %v; want %q", got, err, want)
	}
}
