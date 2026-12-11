package proxy

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/sozercan/vekil/logger"
	"github.com/sozercan/vekil/models"
)

func TestNormalizeToolInputSchemaAddsMissingArrayItems(t *testing.T) {
	in := json.RawMessage(`{"type":"object","properties":{"where":{"type":"array","items":{"type":"array","prefixItems":[{"type":"string"},{}]}},"tags":{"type":["array","null"]},"mode":{"type":"string","enum":["array"]}}}`)
	out, _ := normalizeToolInputSchema(in)
	var s map[string]any
	if err := json.Unmarshal(out, &s); err != nil {
		t.Fatal(err)
	}
	props := s["properties"].(map[string]any)
	inner := props["where"].(map[string]any)["items"].(map[string]any)
	if _, ok := inner["items"]; !ok {
		t.Fatalf("tuple array missing items: %s", out)
	}
	if _, ok := inner["prefixItems"]; !ok {
		t.Fatalf("prefixItems dropped: %s", out)
	}
	if _, ok := props["tags"].(map[string]any)["items"]; !ok {
		t.Fatalf("nullable array missing items: %s", out)
	}
	if _, ok := props["mode"].(map[string]any)["items"]; ok {
		t.Fatalf("enum value treated as schema: %s", out)
	}
}

func TestNormalizeToolInputSchemaUnchangedReturnsOriginal(t *testing.T) {
	in := json.RawMessage(`{"type":"object","properties":{"a":{"type":"array","items":{"type":"string"}}}}`)
	if got, _ := normalizeToolInputSchema(in); string(got) != string(in) {
		t.Fatalf("expected untouched schema, got %s", got)
	}
}

func TestGeminiArraySchemaPreservesConstraints(t *testing.T) {
	for _, tc := range []struct{ name, input, want string }{
		{"schema and literal locations",
			`{"properties":{"enum":{"type":"array"},"const":{"const":9007199254740993}},"dependentRequired":{"type":["array"]},"x-ui":{"type":"array"}}`,
			`{"properties":{"enum":{"type":"array","items":{}},"const":{"const":9007199254740993}},"dependentRequired":{"type":["array"]},"x-ui":{"type":"array"}}`},
		{"closed tuple", `{"type":"array","prefixItems":[{}],"unevaluatedItems":false}`,
			`{"type":"array","prefixItems":[{}],"unevaluatedItems":false,"items":{},"maxItems":1}`},
		{"stricter existing maximum", `{"type":"array","maxItems":0,"prefixItems":[{},{}],"unevaluatedItems":false}`,
			`{"type":"array","maxItems":0,"prefixItems":[{},{}],"unevaluatedItems":false,"items":{}}`},
		{"composed tuple", `{"type":"array","allOf":[{"type":"array","prefixItems":[{}]}],"unevaluatedItems":false}`, ""},
		{"referenced tuple", `{"$defs":{"rows":{"type":"array"}},"$ref":"#/$defs/rows","unevaluatedItems":false}`, ""},
		{"contains", `{"type":"array","contains":{"type":"string"},"unevaluatedItems":false}`, ""},
		{"schema-valued tail", `{"type":"array","prefixItems":[{}],"unevaluatedItems":{"type":"integer"}}`, ""},
		{"older dialect", `{"$schema":"http://json-schema.org/draft-07/schema#","type":"array","unevaluatedItems":false}`, ""},
		{"explicit items", `{"type":"array", "items":false}`, ""},
		{"non-object parameters", `[{"type":"array"}]`, ""},
		{"ambiguous properties", `{"properties":{"a":{"type":"array"},"a":{"type":"string"}}}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := tc.want
			if want == "" {
				want = tc.input
			}
			if got, _ := normalizeToolInputSchema(json.RawMessage(tc.input)); string(got) != want {
				t.Fatalf("got %s, want %s", got, want)
			}
		})
	}
}

func TestGeminiToolSchemaEditsPreserveWireBytes(t *testing.T) {
	const input = `{
	  "description" : "x < y & z > 0; keep \u003c and \/ spelled as supplied",
	  "properties" : {
	    "z" : {"maxItems" : 8e+02 , "t\u0079pe":"array", "prefixItems" : [{}], "unevaluatedItems":false},
	    "a" : {"type":"arr\u0061y", "description":"<>&"}
	  }, "examples": [{"maxItems":8e+02, "type":"array"}], "const":9007199254740993
	}`
	want := strings.Replace(input, `"maxItems" : 8e+02`, `"maxItems" : 1`, 1)
	want = strings.Replace(want, `"unevaluatedItems":false}`, `"unevaluatedItems":false,"items":{}}`, 1)
	want = strings.Replace(want, `"description":"<>&"}`, `"description":"<>&","items":{}}`, 1)
	got, skipped := normalizeToolInputSchema(json.RawMessage(input))
	if skipped || string(got) != want {
		t.Fatalf("skipped = %v, got %s, want %s", skipped, got, want)
	}
	again, skipped := normalizeToolInputSchema(got)
	if skipped || !bytes.Equal(again, got) {
		t.Fatalf("second pass changed the schema: %s", again)
	}
}

func TestCopilotGeminiWarnsOnRejectedPreservedSchema(t *testing.T) {
	const guarded = `{"$defs":{"row":{"type":"array"}},"$ref":"#/$defs/row","unevaluatedItems":false}`
	const complete = `{"$defs":{"row":{"type":"array","items":{}}},"$ref":"#/$defs/row","unevaluatedItems":false}`
	const partial = `{"properties":{"open":{"type":"array"},"limited":{"type":"array","contains":{},"unevaluatedItems":false}}}`
	for _, tc := range []struct {
		name, schema string
		status       int
		wantWarning  bool
	}{
		{"rejected", guarded, 400, true},
		{"accepted", guarded, 200, false},
		{"already complete", complete, 400, false},
		{"partially rewritten", partial, 400, true},
		{"unrelated failure", guarded, 403, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			h := newTestProxyHandler(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("X-Request-Id", "copilot-request-42")
				if tc.status != http.StatusOK {
					w.WriteHeader(tc.status)
					_, _ = io.WriteString(w, `{"error":{"code":"invalid_request_body","message":"request rejected"}}`)
					return
				}
				var req models.OpenAIRequest
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
					return
				}
				writeToolImageContractChatReply(w, req)
			})
			h.log = logger.NewWithWriter(logger.LevelWarn, &logs)
			body := `{"model":"gemini-4-neon","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"hello"}],"tools":[{"type":"function","function":{"name":"private_tool_A","parameters":` + tc.schema + `}},{"type":"function","function":{"name":"private_tool_B","parameters":` + tc.schema + `}}]}`
			rec := httptest.NewRecorder()
			h.HandleOpenAIChatCompletions(rec, httptest.NewRequest(http.MethodPost, providerEndpointChatCompletions, strings.NewReader(body)))
			if rec.Code != tc.status {
				t.Fatalf("HTTP %d, want %d: %s", rec.Code, tc.status, rec.Body.String())
			}
			var warnings int
			for _, line := range bytes.Split(bytes.TrimSpace(logs.Bytes()), []byte("\n")) {
				if len(line) == 0 {
					continue
				}
				var entry map[string]any
				if err := json.Unmarshal(line, &entry); err != nil {
					t.Fatal(err)
				}
				if _, exists := entry["skipped_tool_schemas"]; !exists {
					continue
				}
				warnings++
				if entry["level"] != "warn" || entry["skipped_tool_schemas"] != float64(2) || entry["upstream_request_id"] != "copilot-request-42" || entry["model"] != "gemini-4-neon" || bytes.Contains(line, []byte("private_tool")) || bytes.Contains(line, []byte("$defs")) {
					t.Errorf("unexpected diagnostic: %s", line)
				}
			}
			if warnings > 1 || (warnings == 1) != tc.wantWarning {
				t.Fatalf("got %d schema warnings: %s", warnings, logs.String())
			}
		})
	}
}

func TestGeminiToolSchemasUsePhysicalCopilotChatTarget(t *testing.T) {
	const bare = `{"type":"array"}`
	const complete = `{"type":"array","items":{}}`
	const original = `{"model":"gemini-4-neon","tools":[{"type":"function","function":{"name":"A","parameters":{"properties":{"rows":` + bare + `}}}}, {"type":"custom","function":{"parameters":` + bare + `}}, {"type":"function","function":{"parameters":{ "type": "array", "items": {} }}}], "messages":[{"role":"user","content":"same"}]}`
	for _, tc := range []struct {
		name, path, upstream string
		provider             providerType
		change               bool
	}{
		{"Copilot model from body", providerEndpointChatCompletions, "", providerTypeCopilot, true},
		{"alias resolves to Gemini", providerEndpointChatCompletions, "gemini-4-neon", providerTypeCopilot, true},
		{"alias resolves elsewhere", providerEndpointChatCompletions, "gpt-5", providerTypeCopilot, false},
		{"other provider", providerEndpointChatCompletions, "gemini-4-neon", providerTypeOpenAICompatible, false},
		{"native Messages", providerEndpointMessages, "gemini-4-neon", providerTypeCopilot, false},
		{"native Responses", providerEndpointResponses, "gemini-4-neon", providerTypeCopilot, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := original
			if tc.name == "alias resolves to Gemini" {
				body = strings.Replace(body, "gemini-4-neon", "public-alias", 1)
			}
			owners := []providerModel{{upstreamModel: tc.upstream}}
			want := body
			if tc.change {
				want = strings.Replace(body, bare, complete, 1)
			}
			got, _ := normalizeCopilotGeminiToolSchemas(&providerRuntime{kind: tc.provider}, tc.path, []byte(body), owners)
			if string(got) != want {
				t.Fatalf("got %s, want %s", got, want)
			}
		})
	}
}

func TestExtractToolResultContentToolReference(t *testing.T) {
	raw := json.RawMessage(`[{"type":"text","text":"Found tools"},{"type":"tool_reference"},{"type":"tool_reference","tool_name":"WebFetch"},{"type":"tool_reference","tool_name":"mcp__vekil__web_search"},{"type":"text","text":""},{"type":"text","text":"Available now"}]`)
	text, images, err := extractToolResultContent(raw, 1)
	if err != nil || len(images) != 0 || text != "Found tools\nTool loaded: WebFetch\nTool loaded: mcp__vekil__web_search\nAvailable now" {
		t.Fatalf("got %q, %v, %v", text, images, err)
	}
	for _, raw := range []string{`[{"type":"tool_reference"}]`, `[{"type":"tool_reference","tool_name":"  "}]`} {
		if text, images, err := extractToolResultContent(json.RawMessage(raw), 1); err != nil || len(images) != 0 || text != "" {
			t.Fatalf("unnamed reference %s: %q, %v, %v", raw, text, images, err)
		}
	}
}

func TestCopilotGeminiToolSearchTurn(t *testing.T) {
	const schema = `{"type":"object","properties":{"where":{"type":"array","items":{"type":"array","prefixItems":[{"type":"string"},{"enum":["eq","in"]},{}]}}}}`
	const normalized = `{"type":"object","properties":{"where":{"type":"array","items":{"type":"array","prefixItems":[{"type":"string"},{"enum":["eq","in"]},{}],"items":{}}}}}`
	for _, mode := range []string{"tool references", "unnamed reference only", "Claude fallback", "OpenAI Chat"} {
		t.Run(mode, func(t *testing.T) {
			var calls atomic.Int32
			h := newTestProxyHandler(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				var request models.OpenAIRequest
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Error(err)
					return
				}
				if mode == "Claude fallback" || mode == "OpenAI Chat" {
					if len(request.Tools) != 1 || string(request.Tools[0].Function.Parameters) != normalized {
						t.Errorf("upstream tools = %+v", request.Tools)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
				}
				if mode != "OpenAI Chat" {
					if len(request.Messages) != 4 {
						t.Errorf("upstream messages = %+v", request.Messages)
						return
					}
					search, bash := request.Messages[2], request.Messages[3]
					want := "Tool loaded: WebFetch\nTool loaded: mcp__vekil__web_search"
					if mode == "unnamed reference only" {
						want = ""
					}
					if mode == "Claude fallback" {
						want = "[Tool references removed - tool search not enabled]"
					}
					if search.Role != "tool" || search.ToolCallID != "s" || jsonRawString(search.Content) != want ||
						bash.Role != "tool" || bash.ToolCallID != "b" || jsonRawString(bash.Content) != "README.md" {
						t.Errorf("upstream tool results = %+v, %+v", search, bash)
					}
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: "+`{"choices":[{"index":0,"delta":{"role":"assistant","content":"README.md"},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
			})
			recorder := httptest.NewRecorder()
			if mode == "OpenAI Chat" {
				body := `{"model":"gemini-4-neon","stream":true,"tools":[{"type":"function","function":{"name":"ArtifactData","parameters":` + schema + `}}],"messages":[{"role":"user","content":"List the directory"}]}`
				h.HandleOpenAIChatCompletions(recorder, httptest.NewRequest(http.MethodPost, providerEndpointChatCompletions, strings.NewReader(body)))
			} else {
				tools := `[{"name":"ToolSearch","input_schema":{"type":"object"}},{"name":"Bash","input_schema":{"type":"object"}},{"name":"WebFetch","input_schema":{"type":"object"}},{"name":"mcp__vekil__web_search","input_schema":{"type":"object"}}]`
				result := `[{"type":"tool_reference","tool_name":"WebFetch"},{"type":"tool_reference"},{"type":"tool_reference","tool_name":"mcp__vekil__web_search"}]`
				if mode == "unnamed reference only" {
					result = `[{"type":"tool_reference"}]`
				}
				if mode == "Claude fallback" {
					tools = `[{"name":"ArtifactData","input_schema":` + schema + `}]`
					result = `[{"type":"text","text":"[Tool references removed - tool search not enabled]"}]`
				}
				body := `{"model":"gemini-4-neon","stream":true,"max_tokens":64,"tools":` + tools + `,"messages":[
					{"role":"user","content":"List the directory and find tools"},
					{"role":"assistant","content":[{"type":"tool_use","id":"b","name":"Bash","input":{}},{"type":"tool_use","id":"s","name":"ToolSearch","input":{}}]},
					{"role":"user","content":[{"type":"tool_result","tool_use_id":"s","content":` + result + `},{"type":"tool_result","tool_use_id":"b","content":"README.md","cache_control":{"type":"ephemeral"}}]}]}`
				h.HandleAnthropicMessages(recorder, httptest.NewRequest(http.MethodPost, providerEndpointMessages, strings.NewReader(body)))
			}
			if recorder.Code != http.StatusOK || calls.Load() != 1 || !strings.Contains(recorder.Body.String(), "README.md") {
				t.Fatalf("status/calls = %d/%d, body = %s", recorder.Code, calls.Load(), recorder.Body.String())
			}
		})
	}
}
