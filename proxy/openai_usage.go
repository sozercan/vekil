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

func mergeStreamedOpenAIUsage(previous, current *models.OpenAIUsage) *models.OpenAIUsage {
	if previous == nil || current == nil || previous == current {
		return current
	}
	merged := *current
	carried := false
	if merged.PromptTokens == 0 && previous.PromptTokens > 0 {
		merged.PromptTokens = previous.PromptTokens
		carried = true
	}
	if merged.CompletionTokens == 0 && previous.CompletionTokens > 0 {
		merged.CompletionTokens = previous.CompletionTokens
		carried = true
	}
	if carried || merged.TotalTokens == 0 {
		merged.TotalTokens = max(merged.TotalTokens, merged.PromptTokens+merged.CompletionTokens)
	}
	if merged.PromptTokensDetails == nil {
		merged.PromptTokensDetails = previous.PromptTokensDetails
	}
	if openAIReasoningTokens(&merged) == 0 {
		merged.ReasoningTokens = previous.ReasoningTokens
		if merged.CompletionTokensDetails == nil || previous.CompletionTokensDetails != nil {
			merged.CompletionTokensDetails = previous.CompletionTokensDetails
		}
	}
	return &merged
}
