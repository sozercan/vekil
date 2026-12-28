package proxy

import (
	"bytes"
	"encoding/json"
	"regexp"
)

const responsesToolSearchType = "tool_search"

var copilotSearchToolModel = regexp.MustCompile(`^gpt-(?:5\.(?:[6-9]|[1-9]\d)|[6-9]|[1-9]\d)(?:\.\d+)?-(?:sol|luna|terra|astra)(?:-|$)`)

func providerReplaysResponsesToolSearch(provider *providerRuntime, upstreamModel string) bool {
	switch {
	case provider == nil, provider.kind == providerTypeOpenAICodex:
		return true
	case provider.kind == providerTypeCopilot:
		return copilotSearchToolModel.MatchString(upstreamModel)
	default:
		return false
	}
}

func stripUnsupportedResponsesToolSearchHistory(body []byte, provider *providerRuntime, upstreamModel string) ([]byte, int) {
	if !bytes.Contains(body, []byte(responsesToolSearchType)) || providerReplaysResponsesToolSearch(provider, upstreamModel) {
		return body, 0
	}
	var request struct {
		Tools []json.RawMessage `json:"tools"`
		Input json.RawMessage   `json:"input"`
	}
	if json.Unmarshal(body, &request) != nil || declaresResponsesToolSearch(request.Tools) {
		return body, 0
	}
	var items []json.RawMessage
	_ = json.Unmarshal(request.Input, &items)
	for _, raw := range items {
		var item struct {
			Tools []json.RawMessage `json:"tools"`
		}
		if responsesInputItemType(raw) == responsesAdditionalToolsType && json.Unmarshal(raw, &item) == nil && declaresResponsesToolSearch(item.Tools) {
			return body, 0
		}
	}
	input, stripped := stripResponsesToolSearchInputItems(request.Input)
	if stripped == 0 {
		return body, 0
	}
	rewritten, ok := replaceTopLevelRawJSONField(body, "input", input)
	if !ok {
		return body, 0
	}
	return rewritten, stripped
}

func stripResponsesToolSearchInputItems(rawInput json.RawMessage) (json.RawMessage, int) {
	var input []json.RawMessage
	if !bytes.Contains(rawInput, []byte(responsesToolSearchType)) || json.Unmarshal(rawInput, &input) != nil {
		return rawInput, 0
	}
	kept := make([]json.RawMessage, 0, len(input))
	for _, raw := range input {
		if itemType := responsesInputItemType(raw); itemType != "tool_search_call" && itemType != "tool_search_output" {
			kept = append(kept, raw)
		}
	}
	if len(kept) == len(input) {
		return rawInput, 0
	}
	rewritten, err := json.Marshal(kept)
	if err != nil {
		return rawInput, 0
	}
	return rewritten, len(input) - len(kept)
}

func declaresResponsesToolSearch(tools []json.RawMessage) bool {
	for _, tool := range tools {
		if responsesToolType(tool) == responsesToolSearchType {
			return true
		}
	}
	return false
}
