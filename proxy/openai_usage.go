package proxy

import "github.com/sozercan/vekil/models"

func openAIReasoningTokens(usage *models.OpenAIUsage) int {
	if usage == nil {
		return 0
	}
	if usage.CompletionTokensDetails != nil && usage.CompletionTokensDetails.ReasoningTokens > 0 {
		return usage.CompletionTokensDetails.ReasoningTokens
	}
	return usage.ReasoningTokens
}

func accumulateOpenAIUsage(total, next *models.OpenAIUsage) *models.OpenAIUsage {
	if next == nil {
		return total
	}
	if total == nil {
		total = &models.OpenAIUsage{}
	}
	merged := *total
	merged.PromptTokens += next.PromptTokens
	merged.CompletionTokens += next.CompletionTokens
	merged.TotalTokens += next.TotalTokens
	merged.ReasoningTokens += next.ReasoningTokens
	if total.PromptTokensDetails != nil || next.PromptTokensDetails != nil {
		details := models.OpenAIPromptTokensDetails{}
		if total.PromptTokensDetails != nil {
			details.CachedTokens = total.PromptTokensDetails.CachedTokens
		}
		if next.PromptTokensDetails != nil {
			details.CachedTokens += next.PromptTokensDetails.CachedTokens
		}
		merged.PromptTokensDetails = &details
	}
	if total.CompletionTokensDetails != nil || next.CompletionTokensDetails != nil {
		merged.CompletionTokensDetails = &models.OpenAICompletionTokensDetails{
			ReasoningTokens: openAIReasoningTokens(total) + openAIReasoningTokens(next),
		}
	}
	return &merged
}
