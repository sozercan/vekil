package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/sozercan/vekil/auth"
	"github.com/sozercan/vekil/logger"
)

func newProviderRoutingTestHandler(t *testing.T, endpoints []string) *ProxyHandler {
	t.Helper()

	handler, err := NewProxyHandler(
		auth.NewTestAuthenticator("test-token"),
		logger.New(logger.LevelInfo),
		WithProvidersConfig(ProvidersConfig{
			Providers: []ProviderConfig{{
				ID:      "azure",
				Type:    "azure-openai",
				Default: true,
				BaseURL: "https://example.openai.azure.com/openai/v1",
				APIKey:  "azure-test-key",
				Models: []ProviderModelConfig{{
					PublicID:   "gpt-5-public",
					Deployment: "gpt-5-4-prod",
					Endpoints:  append([]string(nil), endpoints...),
					Name:       "GPT-5 Public",
				}},
			}},
		}),
	)
	if err != nil {
		t.Fatalf("NewProxyHandler() error = %v", err)
	}
	return handler
}

func TestExtractRequestModel(t *testing.T) {
	tests := []struct {
		name string
		body string
		want string
	}{
		{
			name: "top level model",
			body: `{"model":"gpt-4.1","input":"hello"}`,
			want: "gpt-4.1",
		},
		{
			name: "nested content before model",
			body: `{"input":{"messages":[{"role":"user","content":"hi"}],"metadata":{"nested":[1,2,3]}},"model":"  gpt-4o-mini  "}`,
			want: "gpt-4o-mini",
		},
		{
			name: "nested model key is ignored",
			body: `{"input":{"model":"wrong"},"metadata":{"flags":["a","b"]}}`,
			want: "",
		},
		{
			name: "non string model is ignored",
			body: `{"model":123,"input":"hello"}`,
			want: "",
		},
		{
			name: "non object payload is ignored",
			body: `["gpt-4.1"]`,
			want: "",
		},
		{
			name: "escaped model string",
			body: `{"model":"gpt-4\u002e1","input":"hello"}`,
			want: "gpt-4.1",
		},
		{
			name: "first duplicate model is preserved",
			body: `{"model":"first","model":"second"}`,
			want: "first",
		},
		{
			name: "escaped model key falls back to decoder",
			body: `{"mo\u0064el":"gpt-4.1"}`,
			want: "gpt-4.1",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := extractRequestModel([]byte(tt.body)); got != tt.want {
				t.Fatalf("extractRequestModel() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestReadDirectAnthropicJSONBodyRejectsOversizedExplicitResponse(t *testing.T) {
	data, err := readDirectAnthropicJSONBody(strings.NewReader("12345"), 4)
	if err == nil || !strings.Contains(err.Error(), "exceeds model-normalization limit") {
		t.Fatalf("readDirectAnthropicJSONBody() error = %v, want normalization limit error", err)
	}
	if data != nil {
		t.Fatalf("readDirectAnthropicJSONBody() data = %q, want nil on oversized response", data)
	}
}

func TestReadDirectAnthropicJSONBodyKnownLength(t *testing.T) {
	tests := []struct {
		name          string
		body          string
		contentLength int64
		maxBodySize   int64
		want          string
		wantErr       error
		wantLimitErr  bool
	}{
		{name: "exact", body: "payload", contentLength: 7, want: "payload"},
		{name: "longer than advertised", body: "longer payload", contentLength: 4, want: "longer payload"},
		{name: "truncated", body: "short", contentLength: 10, wantErr: io.ErrUnexpectedEOF},
		{name: "declared length exceeds explicit route limit", body: "12345", contentLength: 5, maxBodySize: 4, wantLimitErr: true},
		{name: "explicit route limit", body: "12345", contentLength: 4, maxBodySize: 4, wantLimitErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, pooled, err := readDirectAnthropicJSONBodyKnownLength(strings.NewReader(tt.body), tt.contentLength, tt.maxBodySize)
			defer releaseUsageSniffBuffer(pooled)
			switch {
			case tt.wantLimitErr:
				if err == nil || !strings.Contains(err.Error(), "exceeds model-normalization limit") {
					t.Fatalf("readDirectAnthropicJSONBodyKnownLength() error = %v, want limit error", err)
				}
			case tt.wantErr != nil:
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("readDirectAnthropicJSONBodyKnownLength() error = %v, want %v", err, tt.wantErr)
				}
			default:
				if err != nil {
					t.Fatalf("readDirectAnthropicJSONBodyKnownLength() error = %v", err)
				}
				if string(got) != tt.want {
					t.Fatalf("readDirectAnthropicJSONBodyKnownLength() = %q, want %q", got, tt.want)
				}
			}
		})
	}
}

func TestRewriteAnthropicResponseModelJSONFast(t *testing.T) {
	body := []byte(`{"id":"msg","model":"claude-upstream","content":[],"usage":{"input_tokens":1,"output_tokens":2}}`)
	rewritten, changed, ok := rewriteAnthropicResponseModelJSONFast(body, json.RawMessage(`"claude-public"`))
	if !ok || !changed {
		t.Fatalf("rewriteAnthropicResponseModelJSONFast() = changed %v, ok %v; want true, true", changed, ok)
	}
	want := `{"id":"msg","model":"claude-public","content":[],"usage":{"input_tokens":1,"output_tokens":2}}`
	if got := string(rewritten); got != want {
		t.Fatalf("rewriteAnthropicResponseModelJSONFast() = %s, want %s", got, want)
	}
}

func TestRewriteAnthropicResponseModelJSONInPlace(t *testing.T) {
	for _, tt := range []struct {
		name        string
		publicModel string
	}{
		{name: "shrink", publicModel: "public"},
		{name: "grow", publicModel: "claude-public-model-longer-than-upstream"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			original := []byte(`{"id":"msg","model":"upstream","content":[]}`)
			body := make([]byte, len(original), 256)
			copy(body, original)
			rewritten, changed, err := rewriteAnthropicResponseModelJSONInPlace(body, tt.publicModel, "upstream")
			if err != nil {
				t.Fatalf("rewriteAnthropicResponseModelJSONInPlace() error = %v", err)
			}
			if !changed {
				t.Fatal("rewriteAnthropicResponseModelJSONInPlace() changed = false, want true")
			}
			var payload struct {
				Model string `json:"model"`
			}
			if err := json.Unmarshal(rewritten, &payload); err != nil {
				t.Fatalf("json.Unmarshal(rewritten) error = %v", err)
			}
			if payload.Model != tt.publicModel {
				t.Fatalf("rewritten model = %q, want %q", payload.Model, tt.publicModel)
			}
		})
	}
}

func TestRewriteAnthropicResponseModelJSONInPlaceFallsBackWithoutCapacity(t *testing.T) {
	body := []byte(`{"model":"x"}`)
	rewritten, changed, err := rewriteAnthropicResponseModelJSONInPlace(body, strings.Repeat("long", 32), "x")
	if err != nil {
		t.Fatalf("rewriteAnthropicResponseModelJSONInPlace() error = %v", err)
	}
	if rewritten != nil || changed {
		t.Fatalf("rewriteAnthropicResponseModelJSONInPlace() = %q, %v; want nil, false fallback", rewritten, changed)
	}
}

func TestChatResponseCopilotUsageMatchesJSON(t *testing.T) {
	const prefix = `{"id":"c","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"0123456789\n世界"},"finish_reason":"stop"}],"usage":{"prompt_tokens":2,"completion_tokens":3,"total_tokens":5},"copilot_usage":{"compute_units":7}`
	for _, tc := range []struct {
		name, extra string
		canonical   bool
	}{
		{"exact", ``, true},
		{"duplicate", `,"copilot_usage":{"total_nano_aiu":8}`, true},
		{"folded", `,"COPILOT_UſAGE":{"compute_units":2}`, true},
		{"null", `,"Copilot_Usage":null`, true},
		{"oversized", `,"copilot_usage":{"compute_units":3,"padding":"` + strings.Repeat("p", 64<<10) + `"}`, true},
		{"escaped key", `,"copilot_u\u0073age":{"compute_units":4}`, false},
		{"invalid suffix", `,"broken":`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := prefix + tc.extra + `}`
			_, _, canonical := inspectCanonicalOpenAIChatCompletionResponse([]byte(body), "m")
			if canonical != tc.canonical {
				t.Fatalf("canonical = %t, want %t", canonical, tc.canonical)
			}
			refCtx, want := WithRequestSummary(t.Context())
			observeChatCopilotUsage(refCtx, []byte(body))
			ctx, got := WithRequestSummary(t.Context())
			w := httptest.NewRecorder()
			resp := routeExecutorTestResponse(nil, http.StatusOK, nil, body)
			if err := (&ProxyHandler{}).writeOpenAIChatCompletionResponse(ctx, w, resp, "m"); err != nil {
				t.Fatal(err)
			}
			if w.Code != http.StatusOK || w.Body.String() != body {
				t.Fatalf("response changed: status %d, %d bytes", w.Code, w.Body.Len())
			}
			if got.copilotUsage != want.copilotUsage || tc.canonical && got.totalTokensValue != 5 {
				t.Fatalf("usage = %+v, tokens = %d; JSON billing = %+v", got.copilotUsage, got.totalTokensValue, want.copilotUsage)
			}
		})
	}
}

func TestChatResponseFallbackReplacesDuplicateUsage(t *testing.T) {
	const common = `"object":"chat.completion","created":1,"model":"m","choices":[],`
	const first = `"usage":{"prompt_tokens":10,"completion_tokens":8,"total_tokens":18,"reasoning_tokens":7,"prompt_tokens_details":{"cached_tokens":8}},`
	const counts = `"prompt_tokens":2,"completion_tokens":3,"total_tokens":5`
	for _, tc := range []struct{ name, fields string }{
		{"later count alias", `"id":"chat-1","usage":{"prompt_tokens":2,"completion_tokens":3,"total_tokens":1,"Total_Tokens":5}`},
		{"null count alias", `"id":"chat-1","usage":{"prompt_tokens":1,"completion_tokens":2,"total_tokens":5,"Total_Tokens":null}`},
		{"null detail aliases", `"id":"chat-1","usage":{` + counts + `,"prompt_tokens_details":{"cached_tokens":2},"Prompt_Tokens_Details":null,"completion_tokens_details":{"reasoning_tokens":1},"Completion_Tokens_Details":null}`},
		{"escaped ID", `"id":"chat\u002d1",` + first + `"usage":{` + counts + `}`},
		{"escaped usage key", `"id":"chat-1",` + first + `"us\u0061ge":{` + counts + `}`},
		{"escaped detail keys", `"id":"chat-1","usage":{` + counts + `,"prompt_tokens_details":{"cached_tokens":2},"prompt_tokens_det\u0061ils":{},"completion_tokens_details":{"reasoning_tokens":3},"completion_tokens_det\u0061ils":{}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := `{` + common + tc.fields + `}`
			ctx, summary := WithRequestSummary(t.Context())
			resp := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), ContentLength: int64(len(body))}
			w := httptest.NewRecorder()
			h := &ProxyHandler{}
			if err := h.writeOpenAIChatCompletionResponse(ctx, w, resp, "m"); err != nil {
				t.Fatal(err)
			}
			if w.Code != http.StatusOK || w.Body.String() != body {
				t.Fatalf("response changed: status %d, body %s", w.Code, w.Body.String())
			}
			if summary.totalTokensValue != 5 || summary.reasoningTokensValue != 0 || summary.cachedTokensValue != 0 {
				t.Fatalf("total/reasoning/cached = %d/%d/%d, want 5/0/0", summary.totalTokensValue, summary.reasoningTokensValue, summary.cachedTokensValue)
			}
		})
	}
}

func TestWriteDirectAnthropicJSONResponseInPlaceRewriteRetainsUsage(t *testing.T) {
	ctx, summary := WithRequestSummary(context.Background())
	body := `{"id":"msg","type":"message","model":"claude-upstream-model","content":[],"usage":{"input_tokens":7,"output_tokens":3}}`
	resp := &http.Response{
		StatusCode:    http.StatusOK,
		Header:        http.Header{"Content-Type": []string{"application/json"}, "Content-Length": []string{strconv.Itoa(len(body))}},
		Body:          io.NopCloser(strings.NewReader(body)),
		ContentLength: int64(len(body)),
	}
	w := httptest.NewRecorder()
	if err := writeDirectAnthropicJSONResponse(ctx, context.Background(), w, resp, "public", "claude-upstream-model"); err != nil {
		t.Fatalf("writeDirectAnthropicJSONResponse() error = %v", err)
	}
	if summary.promptTokens == nil || *summary.promptTokens != 7 ||
		summary.completionTokens == nil || *summary.completionTokens != 3 ||
		summary.totalTokens == nil || *summary.totalTokens != 10 {
		t.Fatalf("usage = prompt:%v completion:%v total:%v, want 7/3/10", summary.promptTokens, summary.completionTokens, summary.totalTokens)
	}
	var payload struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
		t.Fatalf("json.Unmarshal(response) error = %v", err)
	}
	if payload.Model != "public" {
		t.Fatalf("response model = %q, want public", payload.Model)
	}
}

func TestRewriteAnthropicResponseModelJSONFastFallsBackForAmbiguousShapes(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{name: "duplicate model", body: `{"model":"first","model":"second"}`},
		{name: "case-folded model alias", body: `{"model":"claude-upstream","Model":"shadow"}`},
		{name: "escaped model key", body: `{"mo\u0064el":"claude-upstream"}`},
		{name: "escaped model value", body: `{"model":"claude-\u0075pstream"}`},
		{name: "nested message", body: `{"model":"claude-upstream","message":{"model":"claude-upstream"}}`},
		{name: "malformed", body: `{"model":"claude-upstream"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, ok := rewriteAnthropicResponseModelJSONFast([]byte(tt.body), json.RawMessage(`"claude-public"`))
			if ok {
				t.Fatal("rewriteAnthropicResponseModelJSONFast() ok = true, want fallback")
			}
		})
	}
}

func TestWriteDirectAnthropicJSONResponseFallsBackForCaseFoldedModelAlias(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{name: "exact then alias", body: `{"id":"msg","model":"claude-upstream","Model":"shadow","content":[]}`},
		{name: "alias only", body: `{"id":"msg","Model":"claude-upstream","content":[]}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := &http.Response{
				StatusCode:    http.StatusOK,
				Header:        http.Header{"Content-Type": []string{"application/json"}, "Content-Length": []string{strconv.Itoa(len(tt.body))}},
				Body:          io.NopCloser(strings.NewReader(tt.body)),
				ContentLength: int64(len(tt.body)),
			}
			w := httptest.NewRecorder()
			if err := writeDirectAnthropicJSONResponse(context.Background(), context.Background(), w, resp, "claude-public", "claude-upstream"); err != nil {
				t.Fatalf("writeDirectAnthropicJSONResponse() error = %v", err)
			}

			var payload struct {
				Model string `json:"model"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
				t.Fatalf("json.Unmarshal(response) error = %v", err)
			}
			if payload.Model != "claude-public" {
				t.Fatalf("response model = %q, want claude-public; body=%s", payload.Model, w.Body.String())
			}
		})
	}
}

func TestRewriteAnthropicResponseModelJSONFallbackRetainsNestedSemantics(t *testing.T) {
	body := []byte(`{"model":"claude-upstream","message":{"model":"claude-upstream","content":[]}}`)
	rewritten, changed := rewriteAnthropicResponseModelJSON(body, "claude-public", "claude-upstream")
	if !changed {
		t.Fatal("rewriteAnthropicResponseModelJSON() changed = false, want true")
	}
	var payload struct {
		Model   string `json:"model"`
		Message struct {
			Model string `json:"model"`
		} `json:"message"`
	}
	if err := json.Unmarshal(rewritten, &payload); err != nil {
		t.Fatalf("json.Unmarshal(rewritten) error = %v", err)
	}
	if payload.Model != "claude-public" || payload.Message.Model != "claude-public" {
		t.Fatalf("rewritten models = %q, %q; want claude-public", payload.Model, payload.Message.Model)
	}
}

func TestReadUsageSniffPrefixUsesKnownLengthWithoutTruncatingExtraBytes(t *testing.T) {
	tests := []struct {
		name          string
		body          string
		contentLength int64
	}{
		{name: "exact", body: "payload", contentLength: int64(len("payload"))},
		{name: "longer than advertised", body: "longer payload", contentLength: 4},
		{name: "unknown", body: "unknown", contentLength: -1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, pooledBuffer, err := readUsageSniffPrefix(strings.NewReader(tt.body), tt.contentLength)
			defer releaseUsageSniffBuffer(pooledBuffer)
			if err != nil {
				t.Fatalf("readUsageSniffPrefix() error = %v", err)
			}
			if string(got) != tt.body {
				t.Fatalf("readUsageSniffPrefix() = %q, want %q", got, tt.body)
			}
		})
	}
}

func TestReadUsageSniffPrefixRejectsTruncatedKnownLength(t *testing.T) {
	for _, contentLength := range []int64{20, usageSniffSmallBufferSize} {
		t.Run(fmt.Sprintf("content-length-%d", contentLength), func(t *testing.T) {
			got, pooledBuffer, err := readUsageSniffPrefix(strings.NewReader("short"), contentLength)
			defer releaseUsageSniffBuffer(pooledBuffer)
			if !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("readUsageSniffPrefix() error = %v, want io.ErrUnexpectedEOF", err)
			}
			if got != nil {
				t.Fatalf("readUsageSniffPrefix() = %q, want nil", got)
			}
		})
	}
}

func TestProviderRouteFromRequestUsesInferenceBodyWithContextFallback(t *testing.T) {
	bodyRoute := providerRouteInfo{id: "body-provider", kind: string(providerTypeOpenAICompatible)}
	contextRoute := providerRouteInfo{id: "context-provider", kind: string(providerTypeAzureOpenAI)}
	ctx := context.WithValue(context.Background(), providerRouteContextKey{}, contextRoute)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil).WithContext(ctx)
	req.Body = newProviderRequestBody([]byte(`{}`), bodyRoute, false)
	if got, ok := providerRouteFromRequest(req); !ok || got != bodyRoute {
		t.Fatalf("providerRouteFromRequest() = %+v, %t; want body route %+v", got, ok, bodyRoute)
	}

	req.Body = http.NoBody
	if got, ok := providerRouteFromRequest(req); !ok || got != contextRoute {
		t.Fatalf("providerRouteFromRequest() fallback = %+v, %t; want context route %+v", got, ok, contextRoute)
	}
}

func TestPostJSONEndpointWithHeadersForModel_ExplicitRouteRewritesNormalizedAliasToCanonicalTarget(t *testing.T) {
	const (
		requestedModel = "claude-sonnet-4-5"
		canonicalModel = "claude-sonnet-4.5"
	)

	var calls atomic.Int32
	forwardedModels := make(chan string, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != providerEndpointResponses {
			t.Errorf("upstream path = %q, want %q", r.URL.Path, providerEndpointResponses)
		}
		var payload struct {
			Model string `json:"model"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode upstream request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		forwardedModels <- payload.Model
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"resp-alias","object":"response","status":"completed","model":"claude-sonnet-4.5","output":[]}`)
	}))
	defer upstream.Close()

	handler, err := NewProxyHandler(
		auth.NewTestAuthenticator("test-token"),
		logger.NewWithWriter(logger.LevelError, io.Discard),
		WithProvidersConfig(ProvidersConfig{
			SchemaVersion: ProvidersConfigSchemaVersion2,
			StateBindings: &StateBindingsConfig{Mode: "memory"},
			Providers: []ProviderConfig{{
				ID:       "explicit",
				Type:     string(providerTypeOpenAICompatible),
				Default:  true,
				BaseURL:  upstream.URL,
				AuthType: "none",
			}},
			ModelRoutes: []ModelRouteConfig{{
				ID:        "claude-route",
				PublicID:  canonicalModel,
				Endpoints: []string{providerEndpointResponses},
				Targets: []ModelRouteTargetConfig{{
					ID:            "target",
					Provider:      "explicit",
					UpstreamModel: canonicalModel,
				}},
			}},
		}),
	)
	if err != nil {
		t.Fatalf("NewProxyHandler() error = %v", err)
	}
	defer handler.BeginShutdown()

	ctx, operation, route, err := handler.withExplicitRouteOperation(context.Background(), context.Background(), requestedModel, providerEndpointResponses)
	if err != nil {
		t.Fatalf("withExplicitRouteOperation() error = %v", err)
	}
	if operation == nil || route == nil {
		t.Fatal("withExplicitRouteOperation() did not create an explicit route operation")
	}

	body := []byte(`{"model":"claude-sonnet-4-5","input":"hello"}`)
	resp, err := handler.postJSONEndpointWithHeadersForModel(ctx, providerEndpointResponses, body, nil, requestedModel)
	if err != nil {
		t.Fatalf("postJSONEndpointWithHeadersForModel() error = %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("upstream status = %d, want 200", resp.StatusCode)
	}
	if calls.Load() != 1 {
		t.Fatalf("upstream calls = %d, want 1", calls.Load())
	}
	if forwardedModel := <-forwardedModels; forwardedModel != canonicalModel {
		t.Fatalf("upstream model = %q, want canonical %q", forwardedModel, canonicalModel)
	}
}

func TestPostJSONEndpointWithHeadersForModel_ExplicitFallbackKeepsBodyModelAsRewriteSource(t *testing.T) {
	const (
		routeModel    = "model-a"
		fallbackModel = "model-b"
		targetID      = "target"
	)

	forwardedModels := make(chan string, 2)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != providerEndpointResponses {
			t.Errorf("upstream path = %q, want %q", r.URL.Path, providerEndpointResponses)
		}
		var payload struct {
			Model string `json:"model"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode upstream request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		forwardedModels <- payload.Model
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"resp-fallback","object":"response","status":"completed","model":"model-a","output":[]}`)
	}))
	defer upstream.Close()

	handler, err := NewProxyHandler(
		auth.NewTestAuthenticator("test-token"),
		logger.NewWithWriter(logger.LevelError, io.Discard),
		WithProvidersConfig(ProvidersConfig{
			SchemaVersion: ProvidersConfigSchemaVersion2,
			StateBindings: &StateBindingsConfig{Mode: "memory"},
			Providers: []ProviderConfig{{
				ID:       "explicit",
				Type:     string(providerTypeOpenAICompatible),
				Default:  true,
				BaseURL:  upstream.URL,
				AuthType: "none",
				Models: []ProviderModelConfig{{
					PublicID:   fallbackModel,
					Deployment: routeModel,
					Endpoints:  []string{providerEndpointResponses},
				}},
			}},
			ModelRoutes: []ModelRouteConfig{{
				ID:        "model-a-route",
				PublicID:  routeModel,
				Endpoints: []string{providerEndpointResponses},
				Targets: []ModelRouteTargetConfig{{
					ID:            targetID,
					Provider:      "explicit",
					UpstreamModel: routeModel,
				}},
			}},
		}),
	)
	if err != nil {
		t.Fatalf("NewProxyHandler() error = %v", err)
	}
	defer handler.BeginShutdown()

	tests := []struct {
		name string
		kind routeAttemptKind
	}{
		{name: "compatibility fallback", kind: routeAttemptCompatibilityFallback},
		{name: "compaction fallback", kind: routeAttemptCompaction},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, operation, route, err := handler.withExplicitRouteOperation(context.Background(), context.Background(), routeModel, providerEndpointResponses)
			if err != nil {
				t.Fatalf("withExplicitRouteOperation() error = %v", err)
			}
			if operation == nil || route == nil {
				t.Fatal("withExplicitRouteOperation() did not create an explicit route operation")
			}
			if err := operation.forcePinnedTarget(targetID); err != nil {
				t.Fatalf("forcePinnedTarget() error = %v", err)
			}
			ctx = withRouteAttemptKind(ctx, tt.kind)

			body := []byte(`{"model":"model-b","input":"hello"}`)
			resp, err := handler.postJSONEndpointWithHeadersForModel(ctx, providerEndpointResponses, body, nil, fallbackModel)
			if err != nil {
				t.Fatalf("postJSONEndpointWithHeadersForModel() error = %v", err)
			}
			defer func() { _ = resp.Body.Close() }()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("upstream status = %d, want 200", resp.StatusCode)
			}
			if forwardedModel := <-forwardedModels; forwardedModel != routeModel {
				t.Fatalf("upstream model = %q, want configured upstream %q", forwardedModel, routeModel)
			}
			if bodyModel := extractRequestModel(body); bodyModel != fallbackModel {
				t.Fatalf("immutable body model = %q, want fallback model %q", bodyModel, fallbackModel)
			}
		})
	}
}

func TestPostAnthropicMessagesCountTokens_ExplicitOperationRewritesNormalizedAliasToCanonicalTarget(t *testing.T) {
	const (
		requestedModel = "claude-sonnet-4-5"
		canonicalModel = "claude-sonnet-4.5"
	)

	var calls atomic.Int32
	forwardedModels := make(chan string, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != providerEndpointMessagesCount {
			t.Errorf("upstream path = %q, want %q", r.URL.Path, providerEndpointMessagesCount)
		}
		var payload struct {
			Model string `json:"model"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode upstream request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		forwardedModels <- payload.Model
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"input_tokens":42}`)
	}))
	defer upstream.Close()

	handler, err := NewProxyHandler(
		auth.NewTestAuthenticator("test-token"),
		logger.NewWithWriter(logger.LevelError, io.Discard),
		WithProvidersConfig(ProvidersConfig{
			SchemaVersion: ProvidersConfigSchemaVersion2,
			StateBindings: &StateBindingsConfig{Mode: "memory"},
			Providers: []ProviderConfig{{
				ID:       "explicit",
				Type:     string(providerTypeAnthropicCompatible),
				Default:  true,
				BaseURL:  upstream.URL,
				AuthType: "none",
			}},
			ModelRoutes: []ModelRouteConfig{{
				ID:        "claude-route",
				PublicID:  canonicalModel,
				Endpoints: []string{providerEndpointMessages},
				Targets: []ModelRouteTargetConfig{{
					ID:            "target",
					Provider:      "explicit",
					UpstreamModel: canonicalModel,
				}},
			}},
		}),
	)
	if err != nil {
		t.Fatalf("NewProxyHandler() error = %v", err)
	}
	defer handler.BeginShutdown()

	ctx, operation, route, err := handler.withExplicitRouteOperation(context.Background(), context.Background(), requestedModel, providerEndpointMessages)
	if err != nil {
		t.Fatalf("withExplicitRouteOperation() error = %v", err)
	}
	if operation == nil || route == nil {
		t.Fatal("withExplicitRouteOperation() did not create an explicit route operation")
	}

	body := []byte(`{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"count"}]}`)
	resp, err := handler.postAnthropicMessagesCountTokens(ctx, body, nil)
	if err != nil {
		t.Fatalf("postAnthropicMessagesCountTokens() error = %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("upstream status = %d, want 200", resp.StatusCode)
	}
	if calls.Load() != 1 {
		t.Fatalf("upstream calls = %d, want 1", calls.Load())
	}
	if forwardedModel := <-forwardedModels; forwardedModel != canonicalModel {
		t.Fatalf("upstream model = %q, want canonical %q", forwardedModel, canonicalModel)
	}
}

func TestResolveProviderRequest_RewritesConfiguredResponsesModelToProviderDeployment(t *testing.T) {
	handler := newProviderRoutingTestHandler(t, []string{"/responses"})

	provider, _, rewrittenBody, err := handler.resolveProviderRequest([]byte(`{"model":"gpt-5-public","input":"hello"}`), "/responses")
	if err != nil {
		t.Fatalf("resolveProviderRequest() error = %v", err)
	}
	if provider == nil {
		t.Fatal("resolveProviderRequest() provider = nil, want azure provider")
	}
	if provider.id != "azure" {
		t.Fatalf("resolveProviderRequest() provider.id = %q, want azure", provider.id)
	}
	if got := extractResponsesRequestModel(rewrittenBody); got != "gpt-5-4-prod" {
		t.Fatalf("rewritten model = %q, want gpt-5-4-prod", got)
	}

	var payload struct {
		Input string `json:"input"`
	}
	if err := json.Unmarshal(rewrittenBody, &payload); err != nil {
		t.Fatalf("json.Unmarshal(rewrittenBody) error = %v", err)
	}
	if payload.Input != "hello" {
		t.Fatalf("rewritten input = %q, want hello", payload.Input)
	}
}

func TestApplyProviderModelRequestPolicy_UsesMaxCompletionTokensOnlyForChatCompletions(t *testing.T) {
	owner := providerModel{useMaxCompletionTokens: true}

	chatBody := applyProviderModelRequestPolicy(
		[]byte(`{"model":"gpt-5.6-sol","max_tokens":64,"messages":[{"role":"user","content":"hello"}]}`),
		providerEndpointChatCompletions,
		owner,
	)
	var chatPayload map[string]json.RawMessage
	if err := json.Unmarshal(chatBody, &chatPayload); err != nil {
		t.Fatalf("json.Unmarshal(chatBody) error = %v", err)
	}
	if _, ok := chatPayload["max_tokens"]; ok {
		t.Fatalf("chat payload retained max_tokens: %s", chatBody)
	}
	if got := string(chatPayload["max_completion_tokens"]); got != "64" {
		t.Fatalf("max_completion_tokens = %s, want 64", got)
	}

	responsesBody := []byte(`{"model":"gpt-5.6-sol","max_tokens":64,"input":"hello"}`)
	if got := applyProviderModelRequestPolicy(responsesBody, providerEndpointResponses, owner); string(got) != string(responsesBody) {
		t.Fatalf("responses payload changed = %s, want original %s", got, responsesBody)
	}
}

func TestApplyProviderModelRequestPolicy_DropsConfiguredStopSequences(t *testing.T) {
	body := applyProviderModelRequestPolicy(
		[]byte(`{"model":"gpt-5.6-sol","max_tokens":64,"stop":["</decision>"],"messages":[{"role":"user","content":"hello"}]}`),
		providerEndpointChatCompletions,
		providerModel{dropStopSequences: true},
	)
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("json.Unmarshal(body) error = %v", err)
	}
	if _, ok := payload["stop"]; ok {
		t.Fatalf("payload retained stop: %s", body)
	}

	responsesBody := []byte(`{"model":"gpt-5.6-sol","stop":["</decision>"],"input":"hello"}`)
	if got := applyProviderModelRequestPolicy(responsesBody, providerEndpointResponses, providerModel{dropStopSequences: true}); string(got) != string(responsesBody) {
		t.Fatalf("Responses payload changed = %s, want original %s", got, responsesBody)
	}
}

func TestApplyProviderModelRequestPolicy_TreatsNullMaxCompletionTokensAsAbsent(t *testing.T) {
	for _, legacyValue := range []string{"0", "64"} {
		t.Run(legacyValue, func(t *testing.T) {
			body := applyProviderModelRequestPolicy(
				[]byte(`{"max_tokens":`+legacyValue+`,"max_completion_tokens":null}`),
				providerEndpointChatCompletions,
				providerModel{useMaxCompletionTokens: true},
			)
			var payload map[string]json.RawMessage
			if err := json.Unmarshal(body, &payload); err != nil {
				t.Fatalf("json.Unmarshal(body) error = %v", err)
			}
			if _, ok := payload["max_tokens"]; ok {
				t.Fatalf("payload retained max_tokens: %s", body)
			}
			if got := string(payload["max_completion_tokens"]); got != legacyValue {
				t.Fatalf("max_completion_tokens = %s, want legacy value %s", got, legacyValue)
			}
		})
	}
}

func TestApplyProviderModelRequestPolicy_PreservesExplicitMaxCompletionTokens(t *testing.T) {
	body := applyProviderModelRequestPolicy(
		[]byte(`{"max_tokens":64,"max_completion_tokens":32}`),
		providerEndpointChatCompletions,
		providerModel{useMaxCompletionTokens: true},
	)
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("json.Unmarshal(body) error = %v", err)
	}
	if _, ok := payload["max_tokens"]; ok {
		t.Fatalf("payload retained max_tokens: %s", body)
	}
	if got := string(payload["max_completion_tokens"]); got != "32" {
		t.Fatalf("max_completion_tokens = %s, want explicit value 32", got)
	}
}

func TestApplyProviderModelRequestPolicy_FieldDetection(t *testing.T) {
	all := providerModel{dropSamplingParams: true, dropStopSequences: true, useMaxCompletionTokens: true, parallelToolCalls: boolPointer(false)}
	for _, tc := range []struct {
		key, escaped, want string
	}{
		{`temperature`, `\u0074emperature`, `{}`},
		{`top_p`, `top\u005fp`, `{}`},
		{`stop`, `sto\u0070`, `{}`},
		{`max_tokens`, `ma\u0078_tokens`, `{"max_completion_tokens":1}`},
		{`parallel_tool_calls`, `parallel_tool_call\u0073`, `{}`},
	} {
		for _, key := range []string{tc.key, tc.escaped} {
			body := []byte(`{"` + key + `" : 1}`)
			if got := applyProviderModelRequestPolicy(body, providerEndpointChatCompletions, all); string(got) != tc.want {
				t.Errorf("policy(%s) = %s, want %s", body, got, tc.want)
			}
		}
	}

	body := []byte(`{ "stop":1,"max_tokens":2,"temperature":3,"top_p":4,"parallel_tool_calls":false }`)
	for endpoint, want := range map[string]string{
		providerEndpointChatCompletions: `{"max_completion_tokens":2}`,
		providerEndpointResponses:       `{"max_tokens":2,"stop":1}`,
		copilotEndpointDecisions:        string(body),
	} {
		if got := applyProviderModelRequestPolicy(body, endpoint, all); string(got) != want {
			t.Errorf("policy(%s) = %s, want %s", endpoint, got, want)
		}
	}
}

func TestApplyProviderModelRequestPolicy_UnchangedBody(t *testing.T) {
	owner := providerModel{dropSamplingParams: true, parallelToolCalls: boolPointer(true)}
	for _, input := range []string{
		`{ "stop":1, "max_tokens":2, "parallel_tool_calls":true, "input":"\u003ctag\u003e" }`,
		`{ "nested":{"temperature":1}, "input":"top_p" }`,
		`{ "input":"\u0061" }`,
		`{ "temperature":1, }`,
	} {
		body := []byte(input)
		got := applyProviderModelRequestPolicy(body, providerEndpointChatCompletions, owner)
		if string(got) != input || &got[0] != &body[0] {
			t.Errorf("policy(%s) did not return original body: %s", input, got)
		}
	}
}

func TestResolveProviderRequest_RejectsKnownModelWithoutEndpointSupport(t *testing.T) {
	handler := newProviderRoutingTestHandler(t, []string{"/responses"})

	provider, _, rewrittenBody, err := handler.resolveProviderRequest([]byte(`{"model":"gpt-5-public","messages":[{"role":"user","content":"hello"}]}`), "/chat/completions")
	if err == nil {
		t.Fatal("resolveProviderRequest() error = nil, want unsupported endpoint error")
	}
	if provider != nil {
		t.Fatalf("resolveProviderRequest() provider = %#v, want nil on error", provider)
	}
	if rewrittenBody != nil {
		t.Fatalf("resolveProviderRequest() rewrittenBody = %q, want nil on error", rewrittenBody)
	}

	var providerErr *providerRequestError
	if !errors.As(err, &providerErr) {
		t.Fatalf("resolveProviderRequest() error = %T, want *providerRequestError", err)
	}
	if providerErr.statusCode != http.StatusBadRequest {
		t.Fatalf("providerRequestError.statusCode = %d, want %d", providerErr.statusCode, http.StatusBadRequest)
	}
	if !strings.Contains(providerErr.Error(), `does not support /chat/completions`) {
		t.Fatalf("providerRequestError.Error() = %q, want unsupported endpoint message", providerErr.Error())
	}
}

func TestPostChatCompletions_UnknownModelFallbackHonorsDynamicProviderFilters(t *testing.T) {
	testCases := []struct {
		name               string
		model              string
		includeModels      []string
		excludeModels      []string
		wantStatus         int
		wantModelsHits     int32
		wantChatHits       int32
		wantCanonicalModel bool
	}{
		{
			name:               "include_models routes a discovered included model",
			model:              "allowed",
			includeModels:      []string{"allowed"},
			wantStatus:         http.StatusOK,
			wantModelsHits:     1,
			wantChatHits:       1,
			wantCanonicalModel: true,
		},
		{
			name:           "include_models rejects a discovered model outside the allowlist",
			model:          "blocked",
			includeModels:  []string{"allowed"},
			wantStatus:     http.StatusBadRequest,
			wantModelsHits: 1,
		},
		{
			name:           "include_models rejects an included model absent from discovery",
			model:          "absent",
			includeModels:  []string{"absent"},
			wantStatus:     http.StatusBadRequest,
			wantModelsHits: 1,
		},
		{
			name:               "exclude_models routes a discovered non-excluded model",
			model:              "allowed",
			excludeModels:      []string{"blocked"},
			wantStatus:         http.StatusOK,
			wantModelsHits:     1,
			wantChatHits:       1,
			wantCanonicalModel: true,
		},
		{
			name:           "exclude_models rejects a discovered excluded model",
			model:          "blocked",
			excludeModels:  []string{"blocked"},
			wantStatus:     http.StatusBadRequest,
			wantModelsHits: 1,
		},
		{
			name:         "unfiltered dynamic provider preserves unknown model passthrough without discovery",
			model:        "unknown",
			wantStatus:   http.StatusOK,
			wantChatHits: 1,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			var modelsHits atomic.Int32
			var chatHits atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/models":
					modelsHits.Add(1)
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"allowed","object":"model","owned_by":"dynamic"},{"id":"blocked","object":"model","owned_by":"dynamic"}]}`))
				case "/chat/completions":
					chatHits.Add(1)
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"id":"chat-1","object":"chat.completion","choices":[]}`))
				default:
					t.Fatalf("unexpected upstream path %q", r.URL.Path)
				}
			}))
			defer upstream.Close()

			handler, err := NewProxyHandler(
				auth.NewTestAuthenticator("test-token"),
				logger.New(logger.LevelInfo),
				WithProvidersConfig(ProvidersConfig{Providers: []ProviderConfig{{
					ID:             "dynamic",
					Type:           "openai-compatible",
					Default:        true,
					BaseURL:        upstream.URL,
					AuthType:       "none",
					ModelDiscovery: "openai",
					IncludeModels:  tc.includeModels,
					ExcludeModels:  tc.excludeModels,
				}}}),
			)
			if err != nil {
				t.Fatalf("NewProxyHandler() error = %v", err)
			}
			if got := modelsHits.Load(); got != tc.wantModelsHits {
				t.Fatalf("startup /models hits = %d, want %d", got, tc.wantModelsHits)
			}
			_, canonical := handler.providerSetup().lookupModel(tc.model)
			if canonical != tc.wantCanonicalModel {
				t.Fatalf("canonical ownership for %q = %v, want %v", tc.model, canonical, tc.wantCanonicalModel)
			}

			body := []byte(fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hello"}]}`, tc.model))
			route, err := handler.resolveChatRoute(context.Background(), tc.model)
			var resp *http.Response
			if err == nil {
				resp, err = handler.postResolvedProviderRequest(context.Background(), route.provider, route.owner, route.nativeEndpoint, body, nil)
			}
			if tc.wantStatus == http.StatusOK {
				if err != nil {
					t.Fatalf("captured Chat route error = %v", err)
				}
				defer func() { _ = resp.Body.Close() }()
				if resp.StatusCode != tc.wantStatus {
					t.Fatalf("captured Chat response status = %d, want %d", resp.StatusCode, tc.wantStatus)
				}
			} else {
				if err == nil {
					if resp != nil {
						_ = resp.Body.Close()
					}
					t.Fatal("captured Chat route error = nil, want local routing rejection")
				}
				var providerErr *providerRequestError
				if !errors.As(err, &providerErr) {
					t.Fatalf("captured Chat route error = %T, want *providerRequestError", err)
				}
				if providerErr.statusCode != tc.wantStatus {
					t.Fatalf("providerRequestError.statusCode = %d, want %d", providerErr.statusCode, tc.wantStatus)
				}
			}

			if got := chatHits.Load(); got != tc.wantChatHits {
				t.Fatalf("upstream chat hits = %d, want %d", got, tc.wantChatHits)
			}
		})
	}
}

func TestFilteredGenericDynamicAliasDiscoveryRoutesOnlyCanonicalAlias(t *testing.T) {
	testCases := []struct {
		name              string
		deployment        string
		wantCanonical     bool
		wantCatalog       []string
		wantStatus        int
		wantResponsesHits int32
	}{
		{
			name:              "discovered deployment expands to included public alias",
			deployment:        "upstream-model",
			wantCanonical:     true,
			wantCatalog:       []string{"public-alias"},
			wantStatus:        http.StatusOK,
			wantResponsesHits: 1,
		},
		{
			name:        "included public alias absent from discovery is rejected",
			deployment:  "missing-upstream-model",
			wantCatalog: []string{},
			wantStatus:  http.StatusBadRequest,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			var modelsHits atomic.Int32
			var responsesHits atomic.Int32
			var forwardedModel string
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/models":
					modelsHits.Add(1)
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"upstream-model","object":"model","owned_by":"dynamic","supported_endpoints":["/responses"]}]}`))
				case "/responses":
					responsesHits.Add(1)
					var payload struct {
						Model string `json:"model"`
					}
					if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
						t.Errorf("decode upstream responses request: %v", err)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					forwardedModel = payload.Model
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"id":"resp-1","object":"response","status":"completed","output":[]}`))
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer upstream.Close()

			handler, err := NewProxyHandler(
				auth.NewTestAuthenticator("test-token"),
				logger.New(logger.LevelInfo),
				WithProvidersConfig(ProvidersConfig{Providers: []ProviderConfig{{
					ID:             "dynamic",
					Type:           "openai-compatible",
					Default:        true,
					BaseURL:        upstream.URL,
					AuthType:       "none",
					ModelDiscovery: "openai",
					IncludeModels:  []string{"public-alias"},
					Models: []ProviderModelConfig{{
						PublicID:   "public-alias",
						Deployment: tc.deployment,
						Endpoints:  []string{"/responses"},
					}},
				}}}),
			)
			if err != nil {
				t.Fatalf("NewProxyHandler() error = %v", err)
			}
			if got := modelsHits.Load(); got != 1 {
				t.Fatalf("startup /models hits = %d, want 1", got)
			}
			owner, canonical := handler.providerSetup().lookupModel("public-alias")
			if canonical != tc.wantCanonical {
				t.Fatalf("canonical public-alias ownership = %v, want %v", canonical, tc.wantCanonical)
			}
			if canonical && owner.upstreamModel != tc.deployment {
				t.Fatalf("canonical upstream model = %q, want %q", owner.upstreamModel, tc.deployment)
			}

			modelsReq := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
			modelsW := httptest.NewRecorder()
			handler.HandleModels(modelsW, modelsReq)
			modelsResp := modelsW.Result()
			defer func() { _ = modelsResp.Body.Close() }()
			if modelsResp.StatusCode != http.StatusOK {
				body, _ := io.ReadAll(modelsResp.Body)
				t.Fatalf("models status = %d, want 200: %s", modelsResp.StatusCode, body)
			}
			var catalog struct {
				Data []struct {
					ID string `json:"id"`
				} `json:"data"`
			}
			if err := json.NewDecoder(modelsResp.Body).Decode(&catalog); err != nil {
				t.Fatalf("decode models catalog: %v", err)
			}
			catalogIDs := make([]string, 0, len(catalog.Data))
			for _, model := range catalog.Data {
				catalogIDs = append(catalogIDs, model.ID)
			}
			if !reflect.DeepEqual(catalogIDs, tc.wantCatalog) {
				t.Fatalf("catalog IDs = %v, want %v", catalogIDs, tc.wantCatalog)
			}
			if got := modelsHits.Load(); got != 2 {
				t.Fatalf("/models hits after catalog read = %d, want startup discovery plus canonical read", got)
			}

			resp, err := handler.postResponsesWithHeaders(context.Background(), []byte(`{"model":"public-alias","input":"hello"}`), nil)
			if tc.wantStatus == http.StatusOK {
				if err != nil {
					t.Fatalf("postResponsesWithHeaders() error = %v", err)
				}
				defer func() { _ = resp.Body.Close() }()
				if resp.StatusCode != http.StatusOK {
					t.Fatalf("responses status = %d, want 200", resp.StatusCode)
				}
				if forwardedModel != "upstream-model" {
					t.Fatalf("forwarded model = %q, want upstream-model", forwardedModel)
				}
			} else {
				if err == nil {
					if resp != nil {
						_ = resp.Body.Close()
					}
					t.Fatal("postResponsesWithHeaders() error = nil, want local routing rejection")
				}
				var providerErr *providerRequestError
				if !errors.As(err, &providerErr) || providerErr.statusCode != tc.wantStatus {
					t.Fatalf("postResponsesWithHeaders() error = %v, want provider status %d", err, tc.wantStatus)
				}
			}
			if got := responsesHits.Load(); got != tc.wantResponsesHits {
				t.Fatalf("responses upstream hits = %d, want %d", got, tc.wantResponsesHits)
			}
		})
	}
}

func TestHandleResponses_StripsInternalChatMessageMetadataBeforeUpstream(t *testing.T) {
	var upstreamBody []byte
	handler := newTestProxyHandler(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/responses" {
			t.Fatalf("upstream path = %q, want /responses", r.URL.Path)
		}
		var err error
		upstreamBody, err = io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read upstream body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"resp-1","object":"response","status":"completed"}`))
	})

	body := `{"model":"gpt-5.4","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"}],"internal_chat_message_metadata_passthrough":{"turn_id":"turn-1"}}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
	w := httptest.NewRecorder()

	handler.HandleResponses(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("HandleResponses status = %d, body = %s", w.Code, w.Body.String())
	}
	if strings.Contains(string(upstreamBody), "internal_chat_message_metadata_passthrough") {
		t.Fatalf("upstream body retained internal chat metadata passthrough: %s", upstreamBody)
	}
	if !strings.Contains(string(upstreamBody), `"text":"hello"`) {
		t.Fatalf("upstream body lost user content: %s", upstreamBody)
	}
}

func TestResponsesRequestRewriting_StripsInternalChatMessageMetadataForDefaultCopilot(t *testing.T) {
	handler := newTestProxyHandler(t, func(http.ResponseWriter, *http.Request) {})
	originalBody := []byte(`{
		"model":"gpt-5.4",
		"input":[
			{
				"type":"message",
				"role":"user",
				"content":[{"type":"input_text","text":"hello"}],
				"internal_chat_message_metadata_passthrough":{"turn_id":"turn-1"}
			},
			{
				"type":"function_call_output",
				"call_id":"call-1",
				"output":"{}",
				"nested":{"internal_chat_message_metadata_passthrough":{"turn_id":"nested-turn"}}
			}
		]
	}`)

	rewrittenForResponses := handler.rewriteResponsesRequestBody(originalBody, "responses", true)
	provider, _, rewrittenBody, err := handler.resolveProviderRequest(rewrittenForResponses, "/responses")
	if err != nil {
		t.Fatalf("resolveProviderRequest() error = %v", err)
	}
	if provider == nil {
		t.Fatal("resolveProviderRequest() provider = nil, want default copilot provider")
	}
	if provider.kind != providerTypeCopilot {
		t.Fatalf("resolveProviderRequest() provider.kind = %q, want %q", provider.kind, providerTypeCopilot)
	}

	if strings.Contains(string(rewrittenBody), "internal_chat_message_metadata_passthrough") {
		t.Fatalf("rewritten body retained internal chat metadata passthrough: %s", rewrittenBody)
	}

	payload := decodeResponsesRequestPayload(t, rewrittenBody)
	var input []map[string]interface{}
	if err := json.Unmarshal(payload["input"], &input); err != nil {
		t.Fatalf("json.Unmarshal(input) error = %v", err)
	}
	if len(input) != 2 {
		t.Fatalf("len(input) = %d, want 2", len(input))
	}
	if got := input[0]["type"]; got != "message" {
		t.Fatalf("input[0].type = %v, want message", got)
	}
}

func TestResponsesRequestRewriting_PreservesInternalChatMessageMetadataForOpenAICodex(t *testing.T) {
	body := []byte(`{"model":"gpt-5.4","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"}],"internal_chat_message_metadata_passthrough":{"turn_id":"turn-1"}}],"top_p":1}`)

	rewrittenBody, strippedFields := stripUnsupportedResponsesRequestFields(body, &providerRuntime{kind: providerTypeOpenAICodex})
	if !strings.Contains(string(rewrittenBody), "internal_chat_message_metadata_passthrough") {
		t.Fatalf("rewritten body stripped OpenAI Codex internal chat metadata passthrough: %s", rewrittenBody)
	}
	if strings.Contains(strings.Join(strippedFields, ","), "internal_chat_message_metadata_passthrough") {
		t.Fatalf("stripped fields unexpectedly include internal chat metadata passthrough: %v", strippedFields)
	}

	payload := decodeResponsesRequestPayload(t, rewrittenBody)
	if _, ok := payload["top_p"]; ok {
		t.Fatalf("rewritten payload retained top_p for OpenAI Codex: %s", rewrittenBody)
	}
}

func TestResponsesRequestRewriting_StripsUnsupportedImageGenerationToolForAzure(t *testing.T) {
	handler := newProviderRoutingTestHandler(t, []string{"/responses"})
	originalBody := []byte(`{"model":"gpt-5-public","input":"hello","tools":[{"type":"function","name":"lookup_weather","description":"Lookup the weather","parameters":{"type":"object","properties":{}}},{"type":"image_generation"}],"tool_choice":"auto"}`)

	rewrittenForResponses := handler.rewriteResponsesRequestBody(originalBody, "responses", true)
	provider, _, rewrittenBody, err := handler.resolveProviderRequest(rewrittenForResponses, "/responses")
	if err != nil {
		t.Fatalf("resolveProviderRequest() error = %v", err)
	}
	if provider == nil {
		t.Fatal("resolveProviderRequest() provider = nil, want azure provider")
	}
	if provider.kind != providerTypeAzureOpenAI {
		t.Fatalf("resolveProviderRequest() provider.kind = %q, want %q", provider.kind, providerTypeAzureOpenAI)
	}
	if got := extractResponsesRequestModel(rewrittenBody); got != "gpt-5-4-prod" {
		t.Fatalf("rewritten model = %q, want gpt-5-4-prod", got)
	}

	payload := decodeResponsesRequestPayload(t, rewrittenBody)
	tools := decodeResponsesRequestTools(t, payload)
	if len(tools) != 1 {
		t.Fatalf("len(tools) = %d, want 1 after stripping unsupported tools", len(tools))
	}
	if tools[0].Type != "function" {
		t.Fatalf("tools[0].Type = %q, want function", tools[0].Type)
	}
	if tools[0].Name != "lookup_weather" {
		t.Fatalf("tools[0].Name = %q, want lookup_weather", tools[0].Name)
	}

	rawToolChoice, ok := payload["tool_choice"]
	if !ok {
		t.Fatal("rewritten payload missing tool_choice")
	}
	var toolChoice string
	if err := json.Unmarshal(rawToolChoice, &toolChoice); err != nil {
		t.Fatalf("json.Unmarshal(tool_choice) error = %v", err)
	}
	if toolChoice != "auto" {
		t.Fatalf("tool_choice = %q, want auto", toolChoice)
	}
}

func TestResponsesRequestRewriting_StripsUnsupportedImageGenerationToolForDefaultCopilot(t *testing.T) {
	handler := newTestProxyHandler(t, func(http.ResponseWriter, *http.Request) {})
	originalBody := []byte(`{"model":"gpt-5.4","input":"hello","tools":[{"type":"image_generation"}],"tool_choice":"required"}`)

	rewrittenForResponses := handler.rewriteResponsesRequestBody(originalBody, "responses", true)
	provider, _, rewrittenBody, err := handler.resolveProviderRequest(rewrittenForResponses, "/responses")
	if err != nil {
		t.Fatalf("resolveProviderRequest() error = %v", err)
	}
	if provider == nil {
		t.Fatal("resolveProviderRequest() provider = nil, want default copilot provider")
	}
	if provider.kind != providerTypeCopilot {
		t.Fatalf("resolveProviderRequest() provider.kind = %q, want %q", provider.kind, providerTypeCopilot)
	}
	if provider.id != "copilot" {
		t.Fatalf("resolveProviderRequest() provider.id = %q, want copilot", provider.id)
	}
	if got := extractResponsesRequestModel(rewrittenBody); got != "gpt-5.4" {
		t.Fatalf("rewritten model = %q, want gpt-5.4", got)
	}

	payload := decodeResponsesRequestPayload(t, rewrittenBody)
	tools := decodeResponsesRequestTools(t, payload)
	if len(tools) != 0 {
		t.Fatalf("len(tools) = %d, want 0 after stripping unsupported tools", len(tools))
	}
	if _, ok := payload["tool_choice"]; ok {
		t.Fatalf("rewritten payload unexpectedly retained tool_choice: %s", payload["tool_choice"])
	}
}

func TestResponsesRequestRewriting_StripsUnsupportedImageGenerationToolChoiceForAzure(t *testing.T) {
	handler := newProviderRoutingTestHandler(t, []string{"/responses"})
	originalBody := []byte(`{"model":"gpt-5-public","input":"hello","tools":[{"type":"function","name":"lookup_weather","description":"Lookup the weather","parameters":{"type":"object","properties":{}}},{"type":"image_generation"}],"tool_choice":{"type":"image_generation"}}`)

	rewrittenForResponses := handler.rewriteResponsesRequestBody(originalBody, "responses", true)
	provider, _, rewrittenBody, err := handler.resolveProviderRequest(rewrittenForResponses, "/responses")
	if err != nil {
		t.Fatalf("resolveProviderRequest() error = %v", err)
	}
	if provider == nil {
		t.Fatal("resolveProviderRequest() provider = nil, want azure provider")
	}
	if provider.kind != providerTypeAzureOpenAI {
		t.Fatalf("resolveProviderRequest() provider.kind = %q, want %q", provider.kind, providerTypeAzureOpenAI)
	}

	payload := decodeResponsesRequestPayload(t, rewrittenBody)
	tools := decodeResponsesRequestTools(t, payload)
	if len(tools) != 1 {
		t.Fatalf("len(tools) = %d, want 1 after stripping unsupported tools", len(tools))
	}
	if tools[0].Type != "function" {
		t.Fatalf("tools[0].Type = %q, want function", tools[0].Type)
	}
	if _, ok := payload["tool_choice"]; ok {
		t.Fatalf("rewritten payload unexpectedly retained tool_choice: %s", payload["tool_choice"])
	}
}

type responsesRequestTool struct {
	Type string `json:"type"`
	Name string `json:"name"`
}

func decodeResponsesRequestPayload(t *testing.T, body []byte) map[string]json.RawMessage {
	t.Helper()

	var payload map[string]json.RawMessage
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("json.Unmarshal(body) error = %v", err)
	}
	return payload
}

func decodeResponsesRequestTools(t *testing.T, payload map[string]json.RawMessage) []responsesRequestTool {
	t.Helper()

	rawTools, ok := payload["tools"]
	if !ok {
		return nil
	}

	var tools []responsesRequestTool
	if err := json.Unmarshal(rawTools, &tools); err != nil {
		t.Fatalf("json.Unmarshal(tools) error = %v", err)
	}
	return tools
}

func TestRewriteRequestModelForProvider_RewritesGenericJSONModelAndNoopsWhenUnchanged(t *testing.T) {
	originalBody := []byte(`{"model":"gpt-5-public","messages":[{"role":"user","content":"hello"}]}`)

	rewrittenBody, rewritten, err := rewriteRequestModelForProvider(originalBody, "gpt-5-4-prod")
	if err != nil {
		t.Fatalf("rewriteRequestModelForProvider() error = %v", err)
	}
	if !rewritten {
		t.Fatal("rewriteRequestModelForProvider() rewritten = false, want true")
	}
	if got := extractRequestModel(rewrittenBody); got != "gpt-5-4-prod" {
		t.Fatalf("rewritten model = %q, want gpt-5-4-prod", got)
	}

	var payload struct {
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(rewrittenBody, &payload); err != nil {
		t.Fatalf("json.Unmarshal(rewrittenBody) error = %v", err)
	}
	if len(payload.Messages) != 1 || payload.Messages[0].Content != "hello" {
		t.Fatalf("rewritten messages = %+v, want original message content preserved", payload.Messages)
	}

	unchangedBody, rewritten, err := rewriteRequestModelForProvider(rewrittenBody, "gpt-5-4-prod")
	if err != nil {
		t.Fatalf("rewriteRequestModelForProvider(already mapped) error = %v", err)
	}
	if rewritten {
		t.Fatal("rewriteRequestModelForProvider(already mapped) rewritten = true, want false")
	}
	if string(unchangedBody) != string(rewrittenBody) {
		t.Fatalf("rewriteRequestModelForProvider(already mapped) body changed: got %s want %s", unchangedBody, rewrittenBody)
	}
}

func TestRewriteRequestModelForProviderFallsBackForCaseFoldedModelAlias(t *testing.T) {
	body := []byte(`{"model":"public-model","Model":"shadow-model","messages":[{"role":"user","content":"hello"}]}`)
	tests := []struct {
		name    string
		rewrite func() ([]byte, bool, error)
	}{
		{
			name: "ordinary",
			rewrite: func() ([]byte, bool, error) {
				return rewriteRequestModelForProvider(body, "upstream-model")
			},
		},
		{
			name: "validated",
			rewrite: func() ([]byte, bool, error) {
				return rewriteRequestModelForProviderFromModelJSONValidated(body, "shadow-model", "upstream-model", json.RawMessage(`"upstream-model"`))
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rewritten, changed, err := tt.rewrite()
			if err != nil {
				t.Fatalf("rewrite request model: %v", err)
			}
			if !changed {
				t.Fatal("changed = false, want true")
			}
			var payload struct {
				Model    string `json:"model"`
				Messages []struct {
					Content string `json:"content"`
				} `json:"messages"`
			}
			if err := json.Unmarshal(rewritten, &payload); err != nil {
				t.Fatalf("json.Unmarshal(rewritten) error = %v", err)
			}
			if payload.Model != "upstream-model" {
				t.Fatalf("rewritten model = %q, want upstream-model; body=%s", payload.Model, rewritten)
			}
			if len(payload.Messages) != 1 || payload.Messages[0].Content != "hello" {
				t.Fatalf("rewritten messages = %+v, want original content", payload.Messages)
			}
		})
	}
}

func TestPostChatCompletions_UsesAzureClassicDeploymentURLAndKeepsPublicBodyModel(t *testing.T) {
	var sawRequest bool
	azureServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawRequest = true
		if got, want := r.URL.Path, "/openai/deployments/gpt-5-4-prod/chat/completions"; got != want {
			t.Fatalf("upstream path = %q, want %q", got, want)
		}
		if got, want := r.URL.Query().Get("api-version"), "2025-04-01-preview"; got != want {
			t.Fatalf("api-version = %q, want %q", got, want)
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read upstream body: %v", err)
		}
		var payload map[string]json.RawMessage
		if err := json.Unmarshal(body, &payload); err != nil {
			t.Fatalf("unmarshal upstream body: %v", err)
		}
		if got := rawJSONString(payload["model"]); got != "gpt-5-public" {
			t.Fatalf("upstream body model = %q, want public model to remain unchanged", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"chatcmpl-test","choices":[]}`))
	}))
	defer azureServer.Close()

	handler, err := NewProxyHandler(
		auth.NewTestAuthenticator("test-token"),
		logger.New(logger.LevelError),
		WithProvidersConfig(ProvidersConfig{
			Providers: []ProviderConfig{{
				ID:         "azure",
				Type:       "azure-openai",
				Default:    true,
				BaseURL:    azureServer.URL + "/openai",
				APIVersion: "2025-04-01-preview",
				APIKey:     "azure-test-key",
				Models: []ProviderModelConfig{{
					PublicID:   "gpt-5-public",
					Deployment: "gpt-5-4-prod",
					Endpoints:  []string{providerEndpointChatCompletions},
				}},
			}},
		}),
	)
	if err != nil {
		t.Fatalf("NewProxyHandler() error = %v", err)
	}

	route, err := handler.resolveChatRoute(context.Background(), "gpt-5-public")
	if err != nil {
		t.Fatalf("resolveChatRoute() error = %v", err)
	}
	resp, err := handler.postResolvedProviderRequest(context.Background(), route.provider, route.owner, route.nativeEndpoint, []byte(`{"model":"gpt-5-public","messages":[{"role":"user","content":"hi"}]}`), nil)
	if err != nil {
		t.Fatalf("postResolvedProviderRequest() error = %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("StatusCode = %d, want 200", resp.StatusCode)
	}
	if !sawRequest {
		t.Fatal("upstream server was not called")
	}
}

func fakeBodyResponse(body string) *http.Response {
	return &http.Response{
		StatusCode:    http.StatusOK,
		Header:        http.Header{"Content-Type": []string{"application/json"}},
		Body:          io.NopCloser(strings.NewReader(body)),
		ContentLength: int64(len(body)),
	}
}

func TestWriteSmallKnownLengthPassthroughSniffingUsageHandlesLengthMismatches(t *testing.T) {
	for _, tt := range []struct {
		name          string
		body          string
		contentLength int64
		wantErr       bool
	}{
		{name: "exact", body: `{"ok":true}`, contentLength: int64(len(`{"ok":true}`))},
		{name: "shorter than advertised", body: `{"ok":true}`, contentLength: 100, wantErr: true},
		{name: "longer than advertised", body: `{"ok":true,"extra":true}`, contentLength: 4},
	} {
		t.Run(tt.name, func(t *testing.T) {
			resp := fakeBodyResponse(tt.body)
			resp.ContentLength = tt.contentLength
			resp.Header.Set("Content-Length", strconv.FormatInt(tt.contentLength, 10))
			w := httptest.NewRecorder()
			err := writePassthroughSniffingUsage(w, resp, nil)
			if tt.wantErr {
				if !errors.Is(err, io.ErrUnexpectedEOF) {
					t.Fatalf("writePassthroughSniffingUsage() error = %v, want io.ErrUnexpectedEOF", err)
				}
				if w.Body.Len() != 0 {
					t.Fatalf("body = %q, want no committed partial response", w.Body.String())
				}
				return
			}
			if err != nil {
				t.Fatalf("writePassthroughSniffingUsage() error = %v", err)
			}
			if got := w.Body.String(); got != tt.body {
				t.Fatalf("body = %q, want %q", got, tt.body)
			}
			if int64(len(tt.body)) > tt.contentLength && w.Header().Get("Content-Length") != "" {
				t.Fatalf("Content-Length = %q, want removed after mismatch", w.Header().Get("Content-Length"))
			}
		})
	}
}

func TestWritePassthroughSniffingUsageClearsStaleContentLengthOnRealServer(t *testing.T) {
	for _, tt := range []struct {
		name          string
		body          string
		contentLength int64
	}{
		{name: "small", body: `{"ok":true}`, contentLength: 4},
		{name: "general", body: strings.Repeat("x", usageSniffSmallBufferSize+32), contentLength: usageSniffSmallBufferSize},
	} {
		t.Run(tt.name, func(t *testing.T) {
			writeErr := make(chan error, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				resp := fakeBodyResponse(tt.body)
				resp.ContentLength = tt.contentLength
				resp.Header.Set("Content-Length", strconv.FormatInt(tt.contentLength, 10))
				writeErr <- writePassthroughSniffingUsage(w, resp, nil)
			}))
			defer server.Close()

			resp, err := server.Client().Get(server.URL)
			if err != nil {
				t.Fatalf("GET downstream response: %v", err)
			}
			got, readErr := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if err := <-writeErr; err != nil {
				t.Fatalf("writePassthroughSniffingUsage() error = %v", err)
			}
			if readErr != nil {
				t.Fatalf("read downstream response: %v", readErr)
			}
			if string(got) != tt.body {
				t.Fatalf("body length = %d, want %d", len(got), len(tt.body))
			}
			if resp.ContentLength == tt.contentLength {
				t.Fatalf("downstream ContentLength = %d, stale advertised length was retained", resp.ContentLength)
			}
		})
	}
}

func TestWriteDirectAnthropicJSONResponseClearsStaleContentLengthOnRealServer(t *testing.T) {
	const body = `{"id":"msg","type":"message","model":"claude-public","content":[],"usage":{"input_tokens":1,"output_tokens":1}}`
	const advertisedLength = 4

	writeErr := make(chan error, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header: http.Header{
				"Content-Type":   []string{"application/json"},
				"Content-Length": []string{strconv.Itoa(advertisedLength)},
			},
			Body:          io.NopCloser(strings.NewReader(body)),
			ContentLength: advertisedLength,
		}
		writeErr <- writeDirectAnthropicJSONResponse(context.Background(), context.Background(), w, resp, "claude-public", "claude-public")
	}))
	defer server.Close()

	resp, err := server.Client().Get(server.URL)
	if err != nil {
		t.Fatalf("GET downstream response: %v", err)
	}
	got, readErr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err := <-writeErr; err != nil {
		t.Fatalf("writeDirectAnthropicJSONResponse() error = %v", err)
	}
	if readErr != nil {
		t.Fatalf("read downstream response: %v", readErr)
	}
	if string(got) != body {
		t.Fatalf("body = %q, want %q", got, body)
	}
	if resp.ContentLength == advertisedLength {
		t.Fatalf("downstream ContentLength = %d, stale advertised length was retained", resp.ContentLength)
	}
}

func TestBorrowUsageSniffBufferSelectsSizeTier(t *testing.T) {
	for _, tt := range []struct {
		name          string
		contentLength int64
		wantCapacity  int
	}{
		{name: "tiny", contentLength: usageSniffTinyBufferSize - 1, wantCapacity: usageSniffTinyBufferSize},
		{name: "small", contentLength: usageSniffTinyBufferSize, wantCapacity: usageSniffSmallBufferSize},
	} {
		t.Run(tt.name, func(t *testing.T) {
			buffer := borrowUsageSniffBuffer(tt.contentLength)
			defer releaseUsageSniffBuffer(buffer)
			if got := cap(*buffer); got != tt.wantCapacity {
				t.Fatalf("buffer capacity = %d, want %d", got, tt.wantCapacity)
			}
		})
	}
}

type bytesAndErrorReadCloser struct {
	body []byte
	err  error
	done bool
}

func (r *bytesAndErrorReadCloser) Read(p []byte) (int, error) {
	if r.done {
		return 0, r.err
	}
	r.done = true
	return copy(p, r.body), r.err
}

func (*bytesAndErrorReadCloser) Close() error { return nil }

func TestWriteSmallKnownLengthPassthroughSniffingUsageCapturesCancellationWithBytes(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	cancel(errProxyLifecycleShutdown)
	body := []byte(`{"ok":true}`)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil).WithContext(ctx)
	resp := &http.Response{
		StatusCode:    http.StatusOK,
		Header:        http.Header{"Content-Type": []string{"application/json"}},
		Body:          &bytesAndErrorReadCloser{body: body, err: context.Canceled},
		ContentLength: int64(len(body) - 1),
		Request:       req,
	}

	err := writePassthroughSniffingUsage(httptest.NewRecorder(), resp, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("writePassthroughSniffingUsage() error = %v, want context.Canceled", err)
	}
	var writeErr *responseBodyWriteError
	if !errors.As(err, &writeErr) || !writeErr.cancellationAtFailure || !writeErr.upstream || writeErr.committed {
		t.Fatalf("responseBodyWriteError = %#v, want precommit upstream lifecycle cancellation", writeErr)
	}
}

func TestWriteOpenAIPassthroughObservingUsage_SniffsWithinCap(t *testing.T) {
	h := &ProxyHandler{}
	ctx, summary := WithRequestSummary(context.Background())
	body := `{"choices":[{"message":{"role":"assistant","content":"hi"}}],"usage":{"prompt_tokens":11,"completion_tokens":4,"total_tokens":15}}`

	w := httptest.NewRecorder()
	if err := h.writeOpenAIPassthroughObservingUsage(ctx, w, fakeBodyResponse(body)); err != nil {
		t.Fatalf("write passthrough response: %v", err)
	}

	if got := w.Body.String(); got != body {
		t.Fatalf("body changed:\n got: %s\nwant: %s", got, body)
	}
	if summary.totalTokens == nil || *summary.totalTokens != 15 {
		t.Fatalf("totalTokens = %v, want 15", summary.totalTokens)
	}
	if summary.promptTokens == nil || *summary.promptTokens != 11 {
		t.Fatalf("promptTokens = %v, want 11", summary.promptTokens)
	}
}

func TestWriteOpenAIPassthroughObservingUsage_OversizedStreamsThroughIntact(t *testing.T) {
	h := &ProxyHandler{}
	ctx, summary := WithRequestSummary(context.Background())
	filler := strings.Repeat("x", usageSniffMaxBuffer+1024)
	body := `{"padding":"` + filler + `","usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`

	w := httptest.NewRecorder()
	if err := h.writeOpenAIPassthroughObservingUsage(ctx, w, fakeBodyResponse(body)); err != nil {
		t.Fatalf("write oversized passthrough response: %v", err)
	}

	if got := w.Body.String(); got != body {
		t.Fatalf("oversized body not streamed through intact: got %d bytes, want %d", len(got), len(body))
	}
	if summary.totalTokens != nil {
		t.Fatalf("totalTokens = %v, want nil (usage skipped for oversized body)", *summary.totalTokens)
	}
}

func TestWriteOpenAIPassthroughObservingUsage_Non200PlainCopy(t *testing.T) {
	h := &ProxyHandler{}
	ctx, summary := WithRequestSummary(context.Background())
	resp := fakeBodyResponse(`{"error":"boom"}`)
	resp.StatusCode = http.StatusTooManyRequests

	w := httptest.NewRecorder()
	if err := h.writeOpenAIPassthroughObservingUsage(ctx, w, resp); err != nil {
		t.Fatalf("write passthrough response: %v", err)
	}

	if w.Result().StatusCode != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", w.Result().StatusCode)
	}
	if summary.totalTokens != nil {
		t.Fatal("usage should not be observed on a non-200 response")
	}
}

func chatImagePart(n int) string {
	return fmt.Sprintf(`{"type":"image_url","image_url":{"url":"data:image/png;base64,IMG%d"}}`, n)
}

func chatContentSummary(t *testing.T, body []byte) [][]string {
	t.Helper()
	var payload struct {
		Messages []struct {
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("decode Chat body: %v: %s", err, body)
	}
	summary := make([][]string, 0, len(payload.Messages))
	for _, message := range payload.Messages {
		var text string
		if json.Unmarshal(message.Content, &text) == nil {
			summary = append(summary, []string{text})
			continue
		}
		var flattened []string
		for _, part := range decodeContentParts(t, message.Content) {
			switch {
			case part.Type == "image_url" && part.ImageURL != nil:
				flattened = append(flattened, part.ImageURL.URL)
			case part.Text != nil:
				flattened = append(flattened, *part.Text)
			}
		}
		summary = append(summary, flattened)
	}
	return summary
}

func TestOmitChatImagesBeyondOwnerLimit_KeepsNewestImages(t *testing.T) {
	body := []byte(`{"model":"gemini-test","messages":[` +
		`{"role":"user","content":[{"type":"text","text":"first <b>&</b>"},` + chatImagePart(1) + `]},` +
		`{"role":"assistant","content":"looking"},` +
		`{"role":"user","content":[` + chatImagePart(2) + `,` + chatImagePart(3) + `,{"type":"text","text":"latest"}]}],"stream":true}`)
	owners := []providerModel{{maxPromptImages: 2}}

	got, omitted := omitChatImagesBeyondOwnerLimit(body, providerEndpointChatCompletions, owners)
	const placeholder = `{"type":"text","text":"[image omitted: the model accepts at most 2 images per request]"}`
	want := [][]string{
		{"first <b>&</b>", "[image omitted: the model accepts at most 2 images per request]"},
		{"looking"},
		{"data:image/png;base64,IMG2", "data:image/png;base64,IMG3", "latest"},
	}
	if summary := chatContentSummary(t, got); omitted != 1 || !reflect.DeepEqual(summary, want) {
		t.Fatalf("content = %q omitted = %d, want the oldest image omitted and the newest two kept in order: %q", summary, omitted, want)
	}
	if wantBytes := strings.Replace(string(body), chatImagePart(1), placeholder, 1); string(got) != wantBytes {
		t.Fatalf("body = %s, want only the oldest image part replaced: %s", got, wantBytes)
	}

	for name, tc := range map[string]struct {
		body   []byte
		path   string
		owners []providerModel
	}{
		"Responses":    {body, providerEndpointResponses, owners},
		"no owner":     {body, providerEndpointChatCompletions, nil},
		"no limit":     {body, providerEndpointChatCompletions, []providerModel{{}}},
		"within limit": {body, providerEndpointChatCompletions, []providerModel{{maxPromptImages: 3}}},
		"case-variant type key": {[]byte(`{"messages":[{"role":"user","content":[{"type":"text","text":"keep me","Type":"image_url"},` +
			chatImagePart(1) + `,` + chatImagePart(2) + `]}]}`), providerEndpointChatCompletions, owners},
		"repeated content key": {[]byte(`{"messages":[{"role":"user","content":"shadow","content":[` +
			chatImagePart(1) + `,` + chatImagePart(2) + `,` + chatImagePart(3) + `]}]}`), providerEndpointChatCompletions, owners},
		"repeated messages key": {[]byte(`{"messages":[],"messages":[{"role":"user","content":[` +
			chatImagePart(1) + `,` + chatImagePart(2) + `,` + chatImagePart(3) + `]}]}`), providerEndpointChatCompletions, owners},

		"escaped repeated messages key": {[]byte(`{"mess\u0061ges":[],"messages":[{"role":"user","content":[` +
			chatImagePart(1) + `,` + chatImagePart(2) + `,` + chatImagePart(3) + `]}]}`), providerEndpointChatCompletions, owners},
		"escaped repeated content key": {[]byte(`{"messages":[{"role":"user","cont\u0065nt":"shadow","content":[` +
			chatImagePart(1) + `,` + chatImagePart(2) + `,` + chatImagePart(3) + `]}]}`), providerEndpointChatCompletions, owners},
		"escaped repeated type key": {[]byte(`{"messages":[{"role":"user","content":[{"type":"text","t\u0079pe":"image_url","image_url":{"url":"first"}},` +
			chatImagePart(2) + `,` + chatImagePart(3) + `]}]}`), providerEndpointChatCompletions, owners},
		"escaped key within limit": {[]byte(`{"mess\u0061ges":[{"role":"user","content":[` +
			chatImagePart(1) + `,` + chatImagePart(2) + `]}]}`), providerEndpointChatCompletions, owners},
		"invalid escaped key": {[]byte(`{"mess\uZZZZges":[{"role":"user","content":[` +
			chatImagePart(1) + `,` + chatImagePart(2) + `,` + chatImagePart(3) + `]}]}`), providerEndpointChatCompletions, owners},
	} {
		if unchanged, omitted := omitChatImagesBeyondOwnerLimit(tc.body, tc.path, tc.owners); omitted != 0 || string(unchanged) != string(tc.body) {
			t.Fatalf("%s: body changed to %s (omitted %d), want original %s", name, unchanged, omitted, tc.body)
		}
	}
}

func TestMoveLateChatSystemMessagesToUser_KeepsThePromptPrefixStable(t *testing.T) {
	google := []providerModel{{vendor: "google"}}
	const toolTurn = `{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"read","arguments":"{}"}}]},{"role":"tool","tool_call_id":"c1","content":"42 lines"}`
	body := []byte(`{"model":"gemini-test","messages":[{"role":"system","content":"base <b>&</b>"},{"role":"system","content":"more base"},` +
		`{"role":"user","content":"hi"},{"role":"system","content":"<total_tokens>9 left</total_tokens>"},` + toolTurn + `,` +
		`{"content":[{"type":"text","text":"env"}],"role":"system","copilot_cache_control":{"type":"ephemeral"}}],"stream":true}`)

	got, moved := moveLateChatSystemMessagesToUser(body, providerEndpointChatCompletions, google)
	want := `{"model":"gemini-test","messages":[{"role":"system","content":"base <b>&</b>"},{"role":"system","content":"more base"},` +
		`{"role":"user","content":"hi"},{"role":"user","content":"<system-reminder>\n<total_tokens>9 left</total_tokens>\n</system-reminder>"},` + toolTurn + `,` +
		`{"content":[{"type":"text","text":"<system-reminder>\n"},{"type":"text","text":"env"},{"type":"text","text":"\n</system-reminder>"}],"role":"user","copilot_cache_control":{"type":"ephemeral"}}],"stream":true}`
	if moved != 2 || string(got) != want {
		t.Fatalf("body = %s (moved %d), want both late system messages as user reminders and nothing else changed: %s", got, moved, want)
	}

	nextTurn := []byte(strings.Replace(string(body), `],"stream":true}`, `,{"role":"assistant","content":"ok"},{"role":"system","content":"<total_tokens>8 left</total_tokens>"}],"stream":true}`, 1))
	next, moved := moveLateChatSystemMessagesToUser(nextTurn, providerEndpointChatCompletions, google)
	prefix := strings.TrimSuffix(want, `],"stream":true}`)
	if moved != 3 || !strings.HasPrefix(string(next), prefix) {
		t.Fatalf("next turn = %s (moved %d), want it to start with the previous rewritten turn %s", next, moved, prefix)
	}

	escaped := []byte(`{"mess\u0061ges":[{"role":"user","content":"hi"},{"r\u006fle":"syst\u0065m","content":"late"}]}`)
	if got, moved := moveLateChatSystemMessagesToUser(escaped, providerEndpointChatCompletions, google); moved != 1 ||
		string(got) != `{"mess\u0061ges":[{"role":"user","content":"hi"},{"r\u006fle":"user","content":"<system-reminder>\nlate\n</system-reminder>"}]}` {
		t.Fatalf("escaped keys: body = %s (moved %d), want the escaped system message moved", got, moved)
	}

	const parallelCalls = `{"role":"assistant","content":null,"tool_calls":[{"id":"a","type":"function","function":{"name":"read","arguments":"{}"}},{"id":"b","type":"function","function":{"name":"read","arguments":"{}"}}]}`
	toolBatch := []byte(`{"messages":[{"role":"user","content":"hi"},` + parallelCalls + `,{"role":"system","content":"before"},` +
		`{"role":"tool","tool_call_id":"a","content":"A"},{"role":"system","content":"between"},{"role":"tool","tool_call_id":"b","content":"B"},` +
		`{"role":"system","content":"after"}]}`)
	wantToolBatch := `{"messages":[{"role":"user","content":"hi"},` + parallelCalls + `,{"role":"system","content":"before"},` +
		`{"role":"tool","tool_call_id":"a","content":"A"},{"role":"system","content":"between"},{"role":"tool","tool_call_id":"b","content":"B"},` +
		`{"role":"user","content":"<system-reminder>\nafter\n</system-reminder>"}]}`
	if got, moved := moveLateChatSystemMessagesToUser(toolBatch, providerEndpointChatCompletions, google); moved != 1 || string(got) != wantToolBatch {
		t.Fatalf("tool batch: body = %s (moved %d), want system messages before tool results kept and only the trailing one moved: %s", got, moved, wantToolBatch)
	}

	for name, tc := range map[string]struct {
		body   []byte
		path   string
		owners []providerModel
	}{
		"Responses":        {body, providerEndpointResponses, google},
		"no owner":         {body, providerEndpointChatCompletions, nil},
		"OpenAI vendor":    {body, providerEndpointChatCompletions, []providerModel{{vendor: "openai"}}},
		"no vendor":        {body, providerEndpointChatCompletions, []providerModel{{}}},
		"leading only":     {[]byte(`{"messages":[{"role":"system","content":"a"},{"role":"system","content":"b"},{"role":"user","content":"hi"}]}`), providerEndpointChatCompletions, google},
		"no system at all": {[]byte(`{"messages":[{"role":"user","content":"hi"}]}`), providerEndpointChatCompletions, google},
		"repeated role key": {[]byte(`{"messages":[{"role":"user","content":"hi"},{"role":"user","role":"system","content":"late"}]}`),
			providerEndpointChatCompletions, google},
		"repeated content key": {[]byte(`{"messages":[{"role":"user","content":"hi"},{"role":"system","content":"a","content":"b"}]}`),
			providerEndpointChatCompletions, google},
		"repeated messages key": {[]byte(`{"messages":[],"messages":[{"role":"user","content":"hi"},{"role":"system","content":"late"}]}`),
			providerEndpointChatCompletions, google},
		"message without role": {[]byte(`{"messages":[{"role":"user","content":"hi"},{"content":"x"},{"role":"system","content":"late"}]}`),
			providerEndpointChatCompletions, google},
		"null content": {[]byte(`{"messages":[{"role":"user","content":"hi"},{"role":"system","content":null}]}`),
			providerEndpointChatCompletions, google},
		"null role": {[]byte(`{"messages":[{"role":null,"content":"hi"},{"role":"system","content":"late"}]}`),
			providerEndpointChatCompletions, google},
		"numeric role": {[]byte(`{"messages":[{"role":"user","content":"hi"},{"role":1,"content":"x"},{"role":"system","content":"late"}]}`),
			providerEndpointChatCompletions, google},
	} {
		if unchanged, moved := moveLateChatSystemMessagesToUser(tc.body, tc.path, tc.owners); moved != 0 || string(unchanged) != string(tc.body) {
			t.Fatalf("%s: body changed to %s (moved %d), want original %s", name, unchanged, moved, tc.body)
		}
	}
}

func TestHandleAnthropicMessagesMovesLateSystemMessagesForGoogleModels(t *testing.T) {
	for _, tc := range []struct {
		name   string
		vendor string
		route  bool
		roles  []string
	}{
		{name: "Google", vendor: "Google", roles: []string{"system", "user", "user"}},
		{name: "Google explicit route", vendor: "Google", route: true, roles: []string{"system", "user", "user"}},
		{name: "OpenAI", vendor: "OpenAI", roles: []string{"system", "user", "system"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sent atomic.Value
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodGet && r.URL.Path == providerEndpointModels:
					_, _ = fmt.Fprintf(w, `{"data":[{"id":"chat-test","vendor":%q,"supported_endpoints":["/chat/completions"]}]}`, tc.vendor)
				case r.Method == http.MethodPost && r.URL.Path == providerEndpointChatCompletions:
					body, err := io.ReadAll(r.Body)
					if err != nil {
						t.Error(err)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					sent.Store(body)
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, "data: {\"id\":\"chat-test\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"chat-test\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"ok\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":1,\"total_tokens\":2}}\n\ndata: [DONE]\n\n")
				default:
					http.NotFound(w, r)
				}
			}))
			defer upstream.Close()
			var logs strings.Builder
			options := []Option{WithCopilotBaseURL(upstream.URL)}
			model := "chat-test"
			if tc.route {
				model = "routed-gemini"
				options = append(options, WithDeferredDynamicProviderModelValidation(true),
					WithStateBindingsConfig(StateBindingsConfig{Mode: "memory"}),
					WithProvidersConfig(ProvidersConfig{
						SchemaVersion: ProvidersConfigSchemaVersion2,
						Providers:     []ProviderConfig{{ID: "copilot", Type: "copilot", Default: true}},
						ModelRoutes: []ModelRouteConfig{{
							ID:        "routed",
							PublicID:  model,
							Endpoints: []string{providerEndpointChatCompletions},
							Targets:   []ModelRouteTargetConfig{{ID: "copilot", Provider: "copilot", UpstreamModel: "chat-test"}},
						}},
					}))
			}
			h, err := NewProxyHandler(auth.NewTestAuthenticator("test-token"), logger.NewWithWriter(logger.LevelDebug, &logs), options...)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(h.BeginShutdown)
			if tc.route {
				if err := h.ValidateDynamicProviderModels(context.Background()); err != nil {
					t.Fatalf("ValidateDynamicProviderModels() error = %v", err)
				}
			}
			t.Cleanup(func() {
				if t.Failed() {
					t.Log(logs.String())
				}
			})
			body := `{"model":"` + model + `","max_tokens":16,"system":"base","messages":[{"role":"user","content":"hi"},{"role":"system","content":"<total_tokens>9 left</total_tokens>"}]}`
			rec := httptest.NewRecorder()
			h.HandleAnthropicMessages(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body)))
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
			}
			got, _ := sent.Load().([]byte)
			var request struct {
				Messages []struct {
					Role    string `json:"role"`
					Content string `json:"content"`
				} `json:"messages"`
			}
			if err := json.Unmarshal(got, &request); err != nil {
				t.Fatalf("upstream body %s: %v", got, err)
			}
			roles := make([]string, len(request.Messages))
			for i, message := range request.Messages {
				roles[i] = message.Role
			}
			if !reflect.DeepEqual(roles, tc.roles) {
				t.Fatalf("upstream roles = %q, want %q: %s", roles, tc.roles, got)
			}
			if late := request.Messages[2].Content; (tc.vendor == "Google") != strings.HasPrefix(late, "<system-reminder>\n") {
				t.Fatalf("late message content = %q, want a <system-reminder> wrapper only for Google", late)
			}
		})
	}
}

func TestHandleOpenAIChatCompletionsHonorsGoogleCatalogImageLimitEscapedJSON(t *testing.T) {
	first, second, third := chatImagePart(1), chatImagePart(2), chatImagePart(3)
	for _, tc := range []struct {
		name          string
		messagesKey   string
		contentKey    string
		prefix        string
		first, second string
	}{
		{name: "literal control", first: first, second: second},
		{name: "escaped image types", first: strings.Replace(first, `"type":"image_url"`, `"type":"image\u005furl"`, 1), second: strings.Replace(second, `"type":"image_url"`, `"type":"image\u005furl"`, 1)},
		{name: "escaped image key", first: strings.Replace(first, `"image_url":`, `"image\u005furl":`, 1), second: second},
		{name: "escaped type key", first: strings.Replace(first, `"type":`, `"t\u0079pe":`, 1), second: second},
		{name: "escaped messages key", messagesKey: `"mess\u0061ges"`, first: first, second: second},
		{name: "escaped content key", contentKey: `"cont\u0065nt"`, first: first, second: second},
		{name: "escaped unrelated key", prefix: `"m\u0065tadata":{"note":"keep <b>&</b>"},`, first: first, second: second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sent atomic.Value
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodGet && r.URL.Path == providerEndpointModels:
					_, _ = io.WriteString(w, `{"data":[{"id":"gemini-test","vendor":"Google","supported_endpoints":["/chat/completions"],"capabilities":{"limits":{"vision":{"max_prompt_images":2}}}}]}`)
				case r.Method == http.MethodPost && r.URL.Path == providerEndpointChatCompletions:
					body, err := io.ReadAll(r.Body)
					if err != nil {
						t.Error(err)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					sent.Store(body)
					var request struct {
						Messages []struct {
							Content []struct {
								Type string `json:"type"`
							} `json:"content"`
						} `json:"messages"`
					}
					if err := json.Unmarshal(body, &request); err != nil {
						t.Error(err)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					images := 0
					for _, message := range request.Messages {
						for _, part := range message.Content {
							if part.Type == "image_url" {
								images++
							}
						}
					}
					if images > 2 {
						w.WriteHeader(http.StatusBadRequest)
						_, _ = fmt.Fprintf(w, `{"error":{"message":"too many images: maximum allowed is 2, got %d","type":"invalid_request_error"}}`, images)
						return
					}
					_, _ = io.WriteString(w, `{"id":"chat-test","object":"chat.completion","created":1,"model":"gemini-test","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
				default:
					http.NotFound(w, r)
				}
			}))
			defer upstream.Close()
			h, err := NewProxyHandler(auth.NewTestAuthenticator("test-token"), nil, WithCopilotBaseURL(upstream.URL))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(h.BeginShutdown)
			messagesKey, contentKey := tc.messagesKey, tc.contentKey
			if messagesKey == "" {
				messagesKey = `"messages"`
			}
			if contentKey == "" {
				contentKey = `"content"`
			}
			body := "{\n  \"model\" : \"gemini-test\", " + tc.prefix + messagesKey + `:[{"role":"user",` + contentKey + ":[\n  " + tc.first + ",\n  " + tc.second + ",\n  " + third + "\n]}]}"
			rec := httptest.NewRecorder()
			h.HandleOpenAIChatCompletions(rec, httptest.NewRequest(http.MethodPost, providerEndpointChatCompletions, strings.NewReader(body)))
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
			}
			got, _ := sent.Load().([]byte)
			const placeholder = `{"type":"text","text":"[image omitted: the model accepts at most 2 images per request]"}`
			if want := strings.Replace(body, tc.first, placeholder, 1); string(got) != want {
				t.Fatalf("upstream body = %s, want only the oldest image replaced: %s", got, want)
			}
			want := [][]string{{"[image omitted: the model accepts at most 2 images per request]", "data:image/png;base64,IMG2", "data:image/png;base64,IMG3"}}
			if summary := chatContentSummary(t, got); !reflect.DeepEqual(summary, want) {
				t.Fatalf("upstream content = %q, want %q", summary, want)
			}
		})
	}
}

func TestProviderModelMaxPromptImagesFromRawHonorsOnlyGoogle(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
		want int
	}{
		{name: "Google", raw: `{"vendor":"Google","capabilities":{"limits":{"vision":{"max_prompt_images":10}}}}`, want: 10},
		{name: "vendor case and spacing", raw: `{"vendor":" google ","capabilities":{"limits":{"vision":{"max_prompt_images":10}}}}`, want: 10},
		{name: "integral float", raw: `{"vendor":"Google","capabilities":{"limits":{"vision":{"max_prompt_images":10.0}}}}`, want: 10},
		{name: "integral exponent", raw: `{"vendor":"Google","capabilities":{"limits":{"vision":{"max_prompt_images":1e1}}}}`, want: 10},
		{name: "OpenAI declares one", raw: `{"vendor":"OpenAI","capabilities":{"limits":{"vision":{"max_prompt_images":1}}}}`},
		{name: "Anthropic declares five", raw: `{"vendor":"Anthropic","capabilities":{"limits":{"vision":{"max_prompt_images":5}}}}`},
		{name: "Google without a vision limit", raw: `{"vendor":"Google","capabilities":{"limits":{"max_prompt_tokens":1000}}}`},
		{name: "negative limit", raw: `{"vendor":"Google","capabilities":{"limits":{"vision":{"max_prompt_images":-3}}}}`},
		{name: "fractional limit", raw: `{"vendor":"Google","capabilities":{"limits":{"vision":{"max_prompt_images":10.5}}}}`},
		{name: "overflowing limit", raw: `{"vendor":"Google","capabilities":{"limits":{"vision":{"max_prompt_images":99999999999999999999}}}}`},
		{name: "malformed limit", raw: `{"vendor":"Google","capabilities":{"limits":{"vision":{"max_prompt_images":"10"}}}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := providerModelMaxPromptImagesFromRaw(json.RawMessage(tc.raw)); got != tc.want {
				t.Fatalf("providerModelMaxPromptImagesFromRaw(%s) = %d, want %d", tc.raw, got, tc.want)
			}
		})
	}
}

func TestDecodeProviderModelsDuplicateGoogleEntriesKeepImageLimit(t *testing.T) {
	provider := &providerRuntime{id: "copilot", kind: providerTypeCopilot, paths: providerEndpointPolicyFor(providerTypeCopilot).defaultEndpointPaths()}
	entry := func(state string, limit string) json.RawMessage {
		vision := ""
		if limit != "" {
			vision = `,"capabilities":{"limits":{"vision":{"max_prompt_images":` + limit + `}}}`
		}
		return json.RawMessage(`{"id":"gemini-dup","vendor":"Google","supported_endpoints":["/chat/completions"],"policy":{"state":"` + state + `"}` + vision + `}`)
	}
	for _, tc := range []struct {
		name string
		data []json.RawMessage
		want int
	}{
		{name: "disabled first entry without a limit", data: []json.RawMessage{entry("disabled", ""), entry("enabled", "2")}, want: 2},
		{name: "disabled first entry with another limit", data: []json.RawMessage{entry("disabled", "1"), entry("enabled", "10")}, want: 10},
		{name: "only the later enabled entry declares it", data: []json.RawMessage{entry("enabled", ""), entry("enabled", "2")}, want: 2},
		{name: "identical entries", data: []json.RawMessage{entry("enabled", "10"), entry("enabled", "10")}, want: 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body, err := json.Marshal(map[string]any{"data": tc.data})
			if err != nil {
				t.Fatal(err)
			}
			models, err := decodeProviderModelsFromBody(provider, body)
			if err != nil {
				t.Fatalf("decodeProviderModelsFromBody() error = %v", err)
			}
			if len(models) != 1 || models[0].disabled || models[0].maxPromptImages != tc.want {
				t.Fatalf("decoded models = %+v, want one enabled model limited to %d images", models, tc.want)
			}
		})
	}
}

func TestMergeDiscoveredProviderModelsWithStaticConfigKeepsImageLimit(t *testing.T) {
	provider := &providerRuntime{
		id:            "relay",
		kind:          providerTypeOpenAICompatible,
		paths:         providerEndpointPolicyFor(providerTypeOpenAICompatible).defaultEndpointPaths(),
		staticOrder:   []string{"gemini-test"},
		staticConfigs: map[string]ProviderModelConfig{"gemini-test": {PublicID: "gemini-test"}},
	}
	discovered := []providerModel{{
		publicID: "gemini-test", upstreamModel: "gemini-test", providerID: "relay", maxPromptImages: 2,
		raw: json.RawMessage(`{"id":"gemini-test","vendor":"Google","capabilities":{"limits":{"vision":{"max_prompt_images":2}}}}`),
	}}
	merged := mergeDiscoveredProviderModelsWithStaticConfig(provider, discovered)
	if len(merged) != 1 || merged[0].maxPromptImages != 2 {
		t.Fatalf("merged models = %+v, want the overlay to keep the catalog limit of 2 images", merged)
	}
}

func TestHandleAnthropicMessagesHonorsGoogleCatalogImageLimit(t *testing.T) {
	var mu sync.Mutex
	sent := map[string][]byte{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == providerEndpointModels:
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"object":"list","data":[
				{"id":"gemini-test","vendor":"Google","supported_endpoints":["/chat/completions"],"capabilities":{"limits":{"vision":{"max_prompt_images":2}}}},
				{"id":"gpt-test","vendor":"OpenAI","supported_endpoints":["/chat/completions"],"capabilities":{"limits":{"vision":{"max_prompt_images":1}}}}]}`)
		case r.Method == http.MethodPost && r.URL.Path == providerEndpointChatCompletions:
			body, _ := io.ReadAll(r.Body)
			mu.Lock()
			sent[extractRequestModel(body)] = body
			mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			for _, chunk := range []string{
				`{"id":"chat","object":"chat.completion.chunk","created":1,"choices":[{"index":0,"delta":{"role":"assistant","content":"compared"},"finish_reason":null}]}`,
				`{"id":"chat","object":"chat.completion.chunk","created":1,"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
				`[DONE]`,
			} {
				_, _ = io.WriteString(w, "data: "+chunk+"\n\n")
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()
	logs := &conversationLogBuffer{}
	h, err := NewProxyHandler(
		auth.NewTestAuthenticator("test-token"),
		logger.NewWithWriter(logger.LevelInfo, logs),
		WithCopilotBaseURL(upstream.URL),
	)
	if err != nil {
		t.Fatalf("NewProxyHandler() error = %v", err)
	}
	t.Cleanup(h.BeginShutdown)

	image := func(n int) string {
		return fmt.Sprintf(`{"type":"image","source":{"type":"base64","media_type":"image/png","data":"IMG%d"}}`, n)
	}
	for _, model := range []string{"gemini-test", "gpt-test"} {
		body := `{"model":"` + model + `","max_tokens":64,
			"system":[{"type":"text","text":"be brief","cache_control":{"type":"ephemeral"}}],
			"messages":[
			{"role":"user","content":[` + image(1) + `,{"type":"text","text":"first capture","cache_control":{"type":"ephemeral"}},{"type":"text","text":"keep it for later"}]},
			{"role":"assistant","content":"noted"},
			{"role":"user","content":[` + image(2) + `,{"type":"text","text":"second capture"}]},
			{"role":"assistant","content":"noted"},
			{"role":"user","content":[` + image(3) + `,{"type":"text","text":"compare them","cache_control":{"type":"ephemeral"}}]}]}`
		rec := httptest.NewRecorder()
		h.HandleAnthropicMessages(rec, httptest.NewRequest(http.MethodPost, providerEndpointMessages, strings.NewReader(body)))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status = %d body = %s", model, rec.Code, rec.Body.String())
		}
	}

	mu.Lock()
	defer mu.Unlock()
	const placeholder = "[image omitted: the model accepts at most 2 images per request]"
	img := func(n int) string { return fmt.Sprintf("data:image/png;base64,IMG%d", n) }
	transcript := func(first string) [][]string {
		return [][]string{
			{"be brief"},
			{first, "first capture"},
			{"keep it for later"},
			{"noted"},
			{img(2), "second capture"},
			{"noted"},
			{img(3), "compare them"},
		}
	}
	if got, want := chatContentSummary(t, sent["gemini-test"]), transcript(placeholder); !reflect.DeepEqual(got, want) {
		t.Fatalf("Google request = %q, want the oldest image replaced in place and the newest two kept: %q", got, want)
	}
	if got, want := chatContentSummary(t, sent["gpt-test"]), transcript(img(1)); !reflect.DeepEqual(got, want) {
		t.Fatalf("another vendor's declared limit changed its request = %q, want %q", got, want)
	}
	for model, body := range sent {
		if count := strings.Count(string(body), `"copilot_cache_control"`); count != 3 {
			t.Fatalf("%s carries %d cache breakpoints, want the client's 3: %s", model, count, body)
		}
	}
	if count := strings.Count(logs.String(), "omitted images beyond the model's per-request limit"); count != 1 {
		t.Fatalf("omission log entries = %d, want 1 for the Google request: %s", count, logs.String())
	}
}

func TestPinnedCopilotRouteHonorsCatalogImageLimit(t *testing.T) {
	images := make(chan int, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == providerEndpointModels {
			_, _ = io.WriteString(w, `{"data":[{"id":"gemini-test","vendor":"Google","supported_endpoints":["/chat/completions"],"capabilities":{"limits":{"vision":{"max_prompt_images":1}}}}]}`)
			return
		}
		body, _ := io.ReadAll(r.Body)
		images <- strings.Count(string(body), `"type":"image_url"`)
		_, _ = io.WriteString(w, `{"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
	}))
	defer upstream.Close()
	h := newCatalogTestHandler(t, WithCopilotBaseURL(upstream.URL), WithProvidersConfig(ProvidersConfig{
		SchemaVersion: ProvidersConfigSchemaVersion2,
		StateBindings: &StateBindingsConfig{Mode: "memory"},
		Providers:     []ProviderConfig{{ID: "copilot", Type: string(providerTypeCopilot), Default: true}},
		ModelRoutes: []ModelRouteConfig{{
			ID: "vision", PublicID: "vision-model", Endpoints: []string{providerEndpointChatCompletions},
			Targets: []ModelRouteTargetConfig{{ID: "gemini", Provider: "copilot", UpstreamModel: "gemini-test"}},
		}},
	}))
	recorder := httptest.NewRecorder()
	h.HandleOpenAIChatCompletions(recorder, httptest.NewRequest(http.MethodPost, providerEndpointChatCompletions, strings.NewReader(
		`{"model":"vision-model","messages":[{"role":"user","content":[`+chatImagePart(1)+`,`+chatImagePart(2)+`]}]}`)))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	if got := <-images; got != 1 {
		t.Fatalf("upstream images = %d, want 1", got)
	}
}

func newCatalogTestHandler(t *testing.T, options ...Option) *ProxyHandler {
	t.Helper()
	h, err := NewProxyHandler(auth.NewTestAuthenticator("fixture-token"), nil, options...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.BeginShutdown)
	return h
}

func TestDiscoveredModelsDoNotDuplicateRenamedDeployment(t *testing.T) {
	provider := &providerRuntime{
		id: "a", kind: providerTypeOpenAICompatible, staticOrder: []string{"small"},
		staticConfigs: map[string]ProviderModelConfig{"small": {PublicID: "small", Deployment: "big", Endpoints: []string{providerEndpointChatCompletions}}},
	}
	for discovered, want := range map[string]string{"small big other": "small=big other=other", "big": "small=big", "small": "small=big"} {
		var models []providerModel
		for _, id := range strings.Fields(discovered) {
			models = append(models, providerModel{publicID: id, upstreamModel: id, providerID: "a", raw: []byte(`{"id":"` + id + `"}`)})
		}
		var got []string
		for _, model := range mergeDiscoveredProviderModelsWithStaticConfig(provider, models) {
			got = append(got, model.publicID+"="+model.upstreamModel)
		}
		if strings.Join(got, " ") != want {
			t.Errorf("discovering %q published %q, want %q", discovered, got, want)
		}
	}
}

func TestToolExecutionScopeRecognizesCodexThreadHeaders(t *testing.T) {
	for want, headers := range map[string]http.Header{
		"session:s":        {"Session-Id": {"s"}, "Thread-Id": {"t"}},
		"session:legacy":   {"Session_id": {"legacy"}},
		"thread:t":         {"Thread-Id": {"t"}, "X-Client-Request-Id": {"r"}},
		"client-request:r": {"X-Client-Request-Id": {"r"}},
	} {
		if got := toolExecutionScopeFromHeaders(headers); got != want {
			t.Errorf("scope for %v = %q, want %q", headers, got, want)
		}
	}
}

func BenchmarkApplyProviderModelRequestPolicy(b *testing.B) {
	sampling := providerModel{dropSamplingParams: true}
	all := providerModel{dropSamplingParams: true, dropStopSequences: true, useMaxCompletionTokens: true, parallelToolCalls: boolPointer(false)}
	for _, size := range []struct {
		name, content string
	}{
		{"small", "hello"},
		{"large", strings.Repeat(`func run() error { return nil }\n`, 18000)},
		{"html", strings.Repeat(`\u003ctag\u003evalue\u003c/tag\u003e`, 16500)},
	} {
		for _, tc := range []struct {
			name   string
			owner  providerModel
			fields string
		}{
			{"off", providerModel{}, ""},
			{"sampling_absent", sampling, ""},
			{"all_absent", all, ""},
			{"sampling_present", sampling, `,"temperature":0.2`},
		} {
			b.Run(size.name+"/"+tc.name, func(b *testing.B) {
				body := []byte(`{"model":"test","messages":[{"role":"user","content":"` + size.content + `"}]` + tc.fields + `}`)
				b.ReportAllocs()
				for b.Loop() {
					applyProviderModelRequestPolicy(body, providerEndpointChatCompletions, tc.owner)
				}
			})
		}
	}
}
