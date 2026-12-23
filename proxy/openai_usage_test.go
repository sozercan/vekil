package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sozercan/vekil/models"
)

func TestAccumulateOpenAIUsageAddsReasoningAcrossFieldShapes(t *testing.T) {
	topLevel := &models.OpenAIUsage{CompletionTokens: 10, ReasoningTokens: 8}
	nested := &models.OpenAIUsage{CompletionTokens: 5, CompletionTokensDetails: &models.OpenAICompletionTokensDetails{ReasoningTokens: 3}}
	for _, total := range []*models.OpenAIUsage{
		accumulateOpenAIUsage(accumulateOpenAIUsage(nil, topLevel), nested),
		accumulateOpenAIUsage(accumulateOpenAIUsage(nil, nested), topLevel),
	} {
		if got := openAIReasoningTokens(total); got != 11 || total.CompletionTokens != 15 {
			t.Fatalf("usage = %+v reasoning = %d, want 11 of 15", total, got)
		}
	}
}

func TestStreamedChatUsageInheritsOnlyAbsentCounts(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		reports                   []string
		prompt, completion, total int
	}{
		{"split counts", []string{`{"prompt_tokens":100}`, `{"completion_tokens":7}`}, 100, 7, 107},
		{"latest cumulative report", []string{`{"prompt_tokens":100,"completion_tokens":3,"total_tokens":103}`, `{"prompt_tokens":100,"completion_tokens":7,"total_tokens":107}`}, 100, 7, 107},
		{"explicit zero correction", []string{`{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}`, `{"prompt_tokens":10,"completion_tokens":0,"total_tokens":10}`}, 10, 0, 10},
		{"all counts corrected to zero", []string{`{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}`, `{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0}`}, 0, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stream strings.Builder
			for _, usage := range tc.reports {
				stream.WriteString(`data: {"id":"c","choices":[{"index":0,"delta":{"content":"x"}}],"usage":` + usage + "}\n\n")
			}
			stream.WriteString("data: [DONE]\n\n")
			check := func(lane string, usage *models.OpenAIUsage) {
				t.Helper()
				if usage == nil || usage.PromptTokens != tc.prompt || usage.CompletionTokens != tc.completion || usage.TotalTokens != tc.total {
					t.Errorf("%s usage = %+v, want %d/%d/%d", lane, usage, tc.prompt, tc.completion, tc.total)
				}
			}
			body := func() io.ReadCloser { return io.NopCloser(strings.NewReader(stream.String())) }

			response, err := aggregateStreamToResponse(body())
			if err != nil {
				t.Fatal(err)
			}
			check("aggregate", response.Usage)

			var streamed *models.OpenAIUsage
			var final *models.OpenAIResponse
			record := func(usage *models.OpenAIUsage) { streamed = usage }
			keep := func(response *models.OpenAIResponse) { final = response }
			streamOpenAIToAnthropicWithLifecycle(httptest.NewRecorder(), body(), "m", "msg", nil, keep, streamLifecycleHooks{}, record)
			check("Anthropic stream", streamed)
			check("Anthropic final", final.Usage)

			streamOpenAIChatPassthroughWithLifecycle(httptest.NewRecorder(), body(), "m", false, nil, keep, streamLifecycleHooks{}, record)
			check("passthrough stream", streamed)
			check("passthrough final", final.Usage)
		})
	}
}

func TestUpstreamFailureCodesHaveOneStatus(t *testing.T) {
	for code, want := range map[string]int{
		"server_overloaded": http.StatusServiceUnavailable, "model_overloaded": http.StatusServiceUnavailable,
		"quota_exceeded": http.StatusTooManyRequests, "rate_limit_exceeded": http.StatusTooManyRequests,
		"gateway_timeout": http.StatusGatewayTimeout, "bad_gateway": http.StatusBadGateway,
	} {
		event := responsesWebSocketStreamEvent{Type: "response.failed"}
		event.Response.Error.Code = code
		status, _, ok := classifyResponsesFailure(event, nil)
		if !ok || status != want {
			t.Errorf("%s: Responses status = %d, %v, want %d", code, status, ok, want)
		}
		if got := (&openAIStreamError{Code: code}).httpStatus(); got != want {
			t.Errorf("%s: Chat stream status = %d, want %d", code, got, want)
		}
		if got := responsesChatFailureStatus(responsesChatErrorTypeForCode(code), code); got != want {
			t.Errorf("%s: Chat-over-Responses status = %d, want %d", code, got, want)
		}
	}
}
