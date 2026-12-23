package proxy

import (
	"io"
	"net/http"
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

func TestStreamedChatUsageSplitAcrossChunksIsMerged(t *testing.T) {
	stream := `data: {"id":"c","choices":[{"index":0,"delta":{"content":"hi"}}],"usage":{"prompt_tokens":100}}` + "\n\n" +
		`data: {"id":"c","choices":[],"usage":{"completion_tokens":7}}` + "\n\n" + "data: [DONE]\n\n"
	response, err := aggregateStreamToResponse(io.NopCloser(strings.NewReader(stream)))
	if err != nil {
		t.Fatal(err)
	}
	if usage := response.Usage; usage == nil || usage.PromptTokens != 100 || usage.CompletionTokens != 7 || usage.TotalTokens != 107 {
		t.Fatalf("usage = %+v, want 100/7/107", response.Usage)
	}
}

func TestStreamedChatUsageKeepsLatestCumulativeCounts(t *testing.T) {
	previous := &models.OpenAIUsage{PromptTokens: 100, CompletionTokens: 3, TotalTokens: 103}
	current := &models.OpenAIUsage{PromptTokens: 100, CompletionTokens: 7, TotalTokens: 107}
	if got := mergeStreamedOpenAIUsage(previous, current); got.CompletionTokens != 7 || got.TotalTokens != 107 {
		t.Fatalf("usage = %+v", got)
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
