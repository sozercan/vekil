package proxy

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestMapOpenAIFinishReasonToGemini(t *testing.T) {
	for reason, want := range map[string]string{
		"": "", "stop": "STOP", "tool_calls": "STOP", "length": "MAX_TOKENS",
		"content_filter": "SAFETY", "recitation": "RECITATION",
	} {
		if got := mapOpenAIFinishReasonToGemini(&reason); got != want {
			t.Errorf("finish reason %q = %q, want %q", reason, got, want)
		}
	}
	if got := mapOpenAIFinishReasonToGemini(nil); got != "" {
		t.Errorf("nil finish reason = %q", got)
	}
}

func TestFormatGeminiExecutableCode(t *testing.T) {
	for raw, want := range map[string]string{
		`{"language":"PYTHON","code":"print(1)"}`:               "\n```python\nprint(1)\n```\n",
		`{"language":"LANGUAGE_UNSPECIFIED","code":"print(1)"}`: "\n```\nprint(1)\n```\n",
	} {
		if got, err := formatGeminiExecutableCode(json.RawMessage(raw)); err != nil || got != want {
			t.Errorf("%s = %q, %v; want %q", raw, got, err, want)
		}
	}
	for _, raw := range []string{"", "null", `"text"`} {
		if _, err := formatGeminiExecutableCode(json.RawMessage(raw)); err == nil {
			t.Errorf("executableCode %q was accepted", raw)
		}
	}
}

func TestFormatGeminiCodeExecutionResult(t *testing.T) {
	for raw, want := range map[string]string{
		`{"outcome":"OUTCOME_OK","output":"1\n"}`: "\n[code execution result (OUTCOME_OK)]\n1\n",
		`{"outcome":"OUTCOME_FAILED"}`:            "\n[code execution result (OUTCOME_FAILED)]\n",
		`{"output":"1\n"}`:                        "\n[code execution result]\n1\n",
		`{}`:                                      "\n[code execution result]\n",
	} {
		if got, err := formatGeminiCodeExecutionResult(json.RawMessage(raw)); err != nil || got != want {
			t.Errorf("%s = %q, %v; want %q", raw, got, err, want)
		}
	}
	for _, raw := range []string{"", "null", `[]`} {
		if _, err := formatGeminiCodeExecutionResult(json.RawMessage(raw)); err == nil {
			t.Errorf("codeExecutionResult %q was accepted", raw)
		}
	}
}

func TestTranslateGeminiMediaResolution(t *testing.T) {
	for raw, want := range map[string]string{
		"": "", `""`: "", `"MEDIA_RESOLUTION_UNSPECIFIED"`: "", `"MEDIA_RESOLUTION_LOW"`: "low",
		`"media_resolution_medium"`: "auto", `"MEDIA_RESOLUTION_HIGH"`: "high",
	} {
		if got, err := translateGeminiMediaResolution(json.RawMessage(raw)); err != nil || got != want {
			t.Errorf("mediaResolution %s = %q, %v; want %q", raw, got, err, want)
		}
	}
	for _, raw := range []string{`1`, `"MEDIA_RESOLUTION_ULTRA"`} {
		if _, err := translateGeminiMediaResolution(json.RawMessage(raw)); err == nil {
			t.Errorf("mediaResolution %s was accepted", raw)
		}
	}
}

func TestParseGeminiModelGetPath(t *testing.T) {
	for path, want := range map[string]string{
		"/v1beta/models/gemini-2.5-pro": "gemini-2.5-pro",
		"/v1/models/gpt-5.4/":           "gpt-5.4",
		"/models/vendor/model":          "vendor/model",
		"/v1beta/models/":               "",
		"/unrelated/gemini":             "",
	} {
		got, ok := parseGeminiModelGetPath(path)
		if got != want || ok != (want != "") {
			t.Errorf("parseGeminiModelGetPath(%q) = %q, %v; want %q", path, got, ok, want)
		}
	}
}

func TestRewriteGeminiPathModelKeepsAction(t *testing.T) {
	for path, want := range map[string]string{
		"/v1beta/models/fusion:generateContent":    "/v1beta/models/gpt-5.4:generateContent",
		"/v1/models/fusion:countTokens":            "/v1/models/gpt-5.4:countTokens",
		"/models/a:b:streamGenerateContent":        "/models/gpt-5.4:streamGenerateContent",
		"/v1beta/models/no-action":                 "/v1beta/models/no-action",
		"/v1/chat/completions:not-a-gemini-action": "/v1/chat/completions:not-a-gemini-action",
	} {
		if got := rewriteGeminiPathModel(path, "gpt-5.4"); got != want {
			t.Errorf("rewriteGeminiPathModel(%q) = %q, want %q", path, got, want)
		}
	}
}

func TestMapAnthropicUpstreamStatus(t *testing.T) {
	for status, want := range map[int]string{
		400: "invalid_request_error", 401: "authentication_error", 403: "permission_error",
		404: "not_found_error", 413: "request_too_large", 429: "rate_limit_error",
		500: "api_error", 502: "api_error", 503: "overloaded_error", 529: "overloaded_error",
	} {
		if got := mapAnthropicUpstreamStatus(status); got != want {
			t.Errorf("status %d = %q, want %q", status, got, want)
		}
	}
}

func TestAnthropicExtraHeadersDropBlankValuesWithoutMutatingRequest(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	req.Header["Anthropic-Beta"] = []string{"first", " ", " second "}
	req.Header["Anthropic-Version"] = []string{"2023-06-01"}
	req.Header["Anthropic-Dangerous-Direct-Browser-Access"] = []string{" "}
	req.Header["X-Api-Key"] = []string{"secret"}
	headers := anthropicExtraHeadersFromRequest(req)
	if got := strings.Join(headers["Anthropic-Beta"], "|"); got != "first|second" {
		t.Errorf("Anthropic-Beta = %q", got)
	}
	if len(headers) != 2 || headers.Get("Anthropic-Version") != "2023-06-01" {
		t.Errorf("forwarded headers = %v", headers)
	}
	if got := strings.Join(req.Header["Anthropic-Beta"], "|"); got != "first| | second " {
		t.Errorf("inbound header was mutated: %q", got)
	}
}

func TestResponsesChatFailureStatus(t *testing.T) {
	for _, tc := range []struct {
		errorType, code string
		want            int
	}{
		{"", "rate_limit_exceeded", http.StatusTooManyRequests},
		{"", "vector_store_timeout", http.StatusGatewayTimeout},
		{"authentication_error", "", http.StatusUnauthorized},
		{"permission_error", "", http.StatusForbidden},
		{"not_found_error", "", http.StatusNotFound},
		{"conflict_error", "", http.StatusConflict},
		{" Rate_Limit_Error ", "", http.StatusTooManyRequests},
		{"overloaded_error", "", http.StatusServiceUnavailable},
		{"invalid_request_error", "", http.StatusBadRequest},
		{"", "", http.StatusBadGateway},
	} {
		if got := responsesChatFailureStatus(tc.errorType, tc.code); got != tc.want {
			t.Errorf("type %q code %q = %d, want %d", tc.errorType, tc.code, got, tc.want)
		}
	}
}

func TestResponsesChatReplayPublishErrorsKeepClientCodes(t *testing.T) {
	for _, tc := range []struct {
		err    error
		status int
		code   string
	}{
		{&responsesChatReplayTooLargeError{}, http.StatusBadGateway, "responses_replay_state_too_large"},
		{&responsesChatReplayClosedError{}, http.StatusServiceUnavailable, responsesChatReplayClosedCode},
		{errors.New("private detail"), http.StatusBadGateway, "responses_replay_state_invalid"},
	} {
		var mapped *chatExecutionError
		if !errors.As(mapResponsesChatReplayPublishError(tc.err), &mapped) || mapped.StatusCode != tc.status || mapped.Code != tc.code {
			t.Errorf("%T mapped to %+v", tc.err, mapped)
		} else if strings.Contains(mapped.Message, "private detail") {
			t.Errorf("client message exposes the internal cause: %q", mapped.Message)
		}
	}
}

func TestPolicyClassifierErrorsNeverExposeTheirCause(t *testing.T) {
	cause := errors.New("private prompt text")
	seen := map[string]bool{}
	for _, category := range []policyClassifierFailureCategory{
		policyClassifierFailureTransport, policyClassifierFailureTimeout, policyClassifierFailureCanceled,
		policyClassifierFailureRateLimited, policyClassifierFailureUpstream5xx, policyClassifierFailureUpstreamRejected,
		policyClassifierFailureMissingToolCall, policyClassifierFailureInvalidOutput, policyClassifierFailureInternal,
	} {
		err := newPolicyClassifierError(policyClassifierFailure{Category: category}, cause)
		if !errors.Is(err, cause) {
			t.Errorf("%s lost its cause", category)
		}
		if strings.Contains(err.Error(), cause.Error()) || seen[err.Error()] {
			t.Errorf("%s message = %q", category, err)
		}
		seen[err.Error()] = true
	}
}

func TestJSONDecodeErrorDetailsNamesTheInvalidField(t *testing.T) {
	var request struct {
		MaxTokens int `json:"max_tokens"`
	}
	message, field := jsonDecodeErrorDetails(json.Unmarshal([]byte(`{"max_tokens":"many"}`), &request), "fallback")
	if field != "max_tokens" || !strings.Contains(message, `"max_tokens"`) || !strings.Contains(message, "int") {
		t.Errorf("type error = %q, %q", message, field)
	}
	message, field = jsonDecodeErrorDetails(json.Unmarshal([]byte(`{`), &request), "fallback")
	if message != "fallback" || field != "" {
		t.Errorf("syntax error = %q, %q", message, field)
	}
}

func TestUpstreamErrorMessageIncludesAzureContentFilterDetail(t *testing.T) {
	body := []byte(`{"error":{"code":"content_filter","message":"filtered","innererror":{"code":"ResponsibleAIPolicyViolation","content_filter_result":{"violence":{"filtered":true,"severity":"high"},"jailbreak":{"filtered":true},"hate":{"filtered":false,"severity":"safe"}}}}}`)
	want := "upstream error (400): filtered (code=content_filter, innererror.code=ResponsibleAIPolicyViolation, content_filter=jailbreak;violence=high)"
	if got := formatUpstreamErrorMessage(http.StatusBadRequest, body); got != want {
		t.Fatalf("message = %q, want %q", got, want)
	}
}

func TestOpenAIChatSSEErrorDefaultsTypeFromStatus(t *testing.T) {
	for _, tc := range []struct {
		err  chatStreamError
		want string
	}{
		{chatStreamError{StatusCode: http.StatusTooManyRequests, Code: "rate_limited"}, `"type":"rate_limit_error"`},
		{chatStreamError{StatusCode: http.StatusServiceUnavailable}, `"type":"overloaded_error"`},
		{chatStreamError{StatusCode: http.StatusBadGateway}, `"type":"api_error"`},
		{chatStreamError{Type: "server_error", Message: "failed"}, `"type":"server_error"`},
	} {
		recorder := httptest.NewRecorder()
		if err := writeOpenAIChatSSEError(recorder, &tc.err); err != nil {
			t.Fatal(err)
		}
		if body := recorder.Body.String(); !strings.HasPrefix(body, "event: error\ndata: {") || !strings.Contains(body, tc.want) {
			t.Errorf("%+v wrote %q", tc.err, body)
		}
	}
}

func TestInsightRequestTrend(t *testing.T) {
	for _, tc := range []struct {
		requests []int64
		want     string
	}{
		{[]int64{1, 2, 3}, ""},
		{[]int64{0, 0, 0, 0}, ""},
		{[]int64{0, 0, 1, 1}, "rising"},
		{[]int64{10, 10, 20, 20}, "rising (+100% over window)"},
		{[]int64{20, 20, 10, 10}, "falling (-50% over window)"},
		{[]int64{10, 10, 11, 11}, "steady"},
	} {
		series := make([]statsSeriesPoint, len(tc.requests))
		for i, count := range tc.requests {
			series[i].Req = count
		}
		if got := requestTrend(series); got != tc.want {
			t.Errorf("requestTrend(%v) = %q, want %q", tc.requests, got, tc.want)
		}
	}
}

func TestToolExecutionContextStoreDeleteIsScoped(t *testing.T) {
	store := NewToolExecutionContextStoreWithLimits(0, 2)
	store.Put("a", ToolExecutionContext{CallID: "call", ToolName: "first"})
	store.Put("b", ToolExecutionContext{CallID: "call", ToolName: "second"})
	store.Delete("a", "call")
	store.Delete("a", "missing")
	if _, ok := store.Get("a", "call"); ok {
		t.Fatal("deleted context is still readable")
	}
	if got, ok := store.Get("b", "call"); !ok || got.ToolName != "second" {
		t.Fatalf("other scope = %+v, %v", got, ok)
	}
	store.Put("c", ToolExecutionContext{CallID: "call"})
	if _, ok := store.Get("b", "call"); !ok {
		t.Fatal("deleting an entry did not free its capacity")
	}
}

func TestResponseFormatMissingJSONSchema(t *testing.T) {
	for raw, want := range map[string]bool{
		`{"type":"text"}`:                                                         false,
		`{"type":"json_schema"}`:                                                  true,
		`{"type":"json_schema","json_schema":{"name":"x"}}`:                       true,
		`{"type":"json_schema","json_schema":{"name":"x","schema":null}}`:         true,
		`{"type":"json_schema","json_schema":{"name":"x","schema":{"type":"o"}}}`: false,
	} {
		if got := responseFormatMissingJSONSchema(json.RawMessage(raw)); got != want {
			t.Errorf("%s = %v, want %v", raw, got, want)
		}
	}
}
