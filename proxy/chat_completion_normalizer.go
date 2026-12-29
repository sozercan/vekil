package proxy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/sozercan/vekil/models"
)

const (
	openAIChatCompletionObject      = "chat.completion"
	openAIChatCompletionChunkObject = "chat.completion.chunk"
)

type openAIChatCompletionChunkNormalizer struct {
	requestedModel    string
	streamID          string
	syntheticStreamID bool
	created           int64
	model             string
}

func newOpenAIChatCompletionChunkNormalizer(requestedModel string) *openAIChatCompletionChunkNormalizer {
	return &openAIChatCompletionChunkNormalizer{requestedModel: strings.TrimSpace(requestedModel)}
}

func openAIChatStreamEventMayCarryChunk(eventType string) bool {
	switch strings.TrimSpace(eventType) {
	case "", "message", openAIChatCompletionChunkObject:
		return true
	default:
		return false
	}
}

func rewriteOpenAIChatCompletionModelIdentity(payload map[string]json.RawMessage, publicModel string) bool {
	publicModel = strings.TrimSpace(publicModel)
	if payload == nil || publicModel == "" {
		return false
	}

	changed := false
	if jsonRawString(payload["model"]) != publicModel {
		payload["model"] = mustMarshalRaw(publicModel)
		changed = true
	}

	copilotUsageRaw, ok := payload["copilot_usage"]
	if !ok {
		return changed
	}
	var copilotUsage map[string]json.RawMessage
	if json.Unmarshal(copilotUsageRaw, &copilotUsage) != nil || copilotUsage == nil {
		return changed
	}
	tokenDetailsRaw, ok := copilotUsage["token_details"]
	if !ok {
		return changed
	}
	var tokenDetails []json.RawMessage
	if json.Unmarshal(tokenDetailsRaw, &tokenDetails) != nil {
		return changed
	}

	detailsChanged := false
	for i, detailRaw := range tokenDetails {
		var detail map[string]json.RawMessage
		if json.Unmarshal(detailRaw, &detail) != nil || detail == nil {
			continue
		}
		modelRaw, ok := detail["model"]
		if !ok || !isJSONString(modelRaw) || jsonRawString(modelRaw) == publicModel {
			continue
		}
		detail["model"] = mustMarshalRaw(publicModel)
		rewritten, err := json.Marshal(detail)
		if err != nil {
			continue
		}
		tokenDetails[i] = rewritten
		detailsChanged = true
	}
	if !detailsChanged {
		return changed
	}

	rewrittenDetails, err := json.Marshal(tokenDetails)
	if err != nil {
		return changed
	}
	copilotUsage["token_details"] = rewrittenDetails
	rewrittenUsage, err := json.Marshal(copilotUsage)
	if err != nil {
		return changed
	}
	payload["copilot_usage"] = rewrittenUsage
	return true
}

func (n *openAIChatCompletionChunkNormalizer) normalizeStream(eventType, data string) (out string, changed, noUsage bool) {
	if n != nil && !n.syntheticStreamID && openAIChatStreamEventMayCarryChunk(eventType) && strings.Contains(data, `"object"`) {
		if noUsage, ok := n.acceptCanonicalChunk([]byte(data)); ok {
			return data, false, noUsage
		}
	}
	out, changed = n.normalize(eventType, data)
	return out, changed, false
}

func (n *openAIChatCompletionChunkNormalizer) acceptCanonicalChunk(data []byte) (noUsage, accepted bool) {
	object, ok := newStrictRawJSONObjectScanner(data)
	var id, model []byte
	var created int64
	var kind, choices, fingerprint, tier, usage, copilotUsage bool
	noUsage = true
	for ok {
		key, start, done, valid := object.nextKey()
		if !valid {
			break
		}
		if done {
			if !object.atEnd() || id == nil || model == nil || created == 0 || !kind || !choices {
				break
			}
			if string(id) != n.streamID {
				n.streamID = string(id)
			}
			if string(model) != n.model {
				n.model = string(model)
			}
			n.created = created
			return noUsage, true
		}
		if string(key) == "choices" {
			if choices {
				break
			}
			object.pos, choices = inspectCanonicalChatChunkChoices(data, start)
			ok = choices
			continue
		}
		raw, valid := object.value(start)
		if !valid {
			break
		}
		switch string(key) {
		case "id":
			ok = id == nil && rawJSONNonEmptyString(raw)
			if ok {
				id = bytes.TrimSpace(raw[1 : len(raw)-1])
			}
		case "model":
			ok = model == nil && rawJSONNonEmptyString(raw)
			if ok {
				model = bytes.TrimSpace(raw[1 : len(raw)-1])
			}
		case "object":
			ok = !kind && rawJSONStringIs(raw, openAIChatCompletionChunkObject)
			kind = true
		case "created":
			value, err := strconv.ParseInt(string(raw), 10, 64)
			ok = created == 0 && err == nil && value > 0
			created = value
		case "usage":
			ok = !usage && (raw[0] == '{' || string(raw) == "null")
			usage = true
			noUsage = noUsage && string(raw) == "null"
		case "copilot_usage":
			ok = !copilotUsage && (raw[0] == '{' || string(raw) == "null")
			copilotUsage = true
			noUsage = noUsage && string(raw) == "null"
		case "system_fingerprint":
			ok = !fingerprint && (raw[0] == '"' || string(raw) == "null")
			fingerprint = true
		case "service_tier":
			ok = !tier && (raw[0] == '"' || string(raw) == "null")
			tier = true
		default:
			return false, false
		}
	}
	return false, false
}

func inspectCanonicalChatChunkChoices(data []byte, start int) (int, bool) {
	array, ok := newRawJSONCursor(data, start, '[')
	for ok {
		pos, done, valid := array.nextStart(']')
		if !valid || done {
			return array.pos, valid
		}
		array.pos, ok = inspectCanonicalChatChunkChoice(data, pos)
	}
	return 0, false
}

func inspectCanonicalChatChunkChoice(data []byte, pos int) (int, bool) {
	choice, ok := rawJSONObjectAt(data, pos, 3)
	var index, delta, finish, logprobs bool
	for ok {
		key, start, done, valid := choice.nextKey()
		if !valid || done {
			return choice.pos, valid && index && delta
		}
		raw, valid := choice.value(start)
		if !valid {
			break
		}
		switch string(key) {
		case "index":
			value, valid := rawJSONInt(raw)
			ok = !index && valid && value >= 0
			index = true
		case "delta":
			ok = !delta && raw[0] == '{'
			delta = true
		case "finish_reason":
			ok = !finish && (raw[0] == '"' || string(raw) == "null")
			finish = true
		case "logprobs":
			ok = !logprobs && (raw[0] == '{' || string(raw) == "null")
			logprobs = true
		default:
			return 0, false
		}
	}
	return 0, false
}

func (n *openAIChatCompletionChunkNormalizer) normalize(eventType, data string) (string, bool) {
	if n == nil || !openAIChatStreamEventMayCarryChunk(eventType) {
		return data, false
	}
	if strings.TrimSpace(data) == "" || strings.TrimSpace(data) == "[DONE]" {
		return data, false
	}

	var payload map[string]json.RawMessage
	if err := json.Unmarshal([]byte(data), &payload); err != nil || payload == nil {
		return data, false
	}
	if hasNonNullJSONField(payload, "error") {
		return data, false
	}

	changed := false
	if !hasNonEmptyStringJSONField(payload, "object") {
		payload["object"] = mustMarshalRaw(openAIChatCompletionChunkObject)
		changed = true
	}
	if hasNonEmptyStringJSONField(payload, "id") {
		upstreamID := jsonRawString(payload["id"])
		if n.streamID == "" {
			n.streamID = upstreamID
		} else if n.syntheticStreamID && upstreamID != n.streamID {
			payload["id"] = mustMarshalRaw(n.streamID)
			changed = true
		} else {
			n.streamID = upstreamID
		}
	} else {
		if n.streamID == "" {
			n.streamID = "chatcmpl-" + uuid.NewString()
			n.syntheticStreamID = true
		}
		payload["id"] = mustMarshalRaw(n.streamID)
		changed = true
	}
	if created, ok := jsonRawNumberAsInt64(payload["created"]); ok && created > 0 {
		n.created = created
	} else {
		if n.created == 0 {
			n.created = time.Now().Unix()
		}
		payload["created"] = mustMarshalRaw(n.created)
		changed = true
	}
	if hasNonEmptyStringJSONField(payload, "model") {
		n.model = jsonRawString(payload["model"])
	} else {
		model := strings.TrimSpace(n.model)
		if model == "" {
			model = n.requestedModel
		}
		if model != "" {
			payload["model"] = mustMarshalRaw(model)
			changed = true
		}
	}

	if !hasNonNullJSONField(payload, "choices") {
		payload["choices"] = json.RawMessage("[]")
		changed = true
	} else if choices, choicesChanged, err := normalizeOpenAIChatCompletionChunkChoices(payload["choices"]); err == nil && choicesChanged {
		payload["choices"] = choices
		changed = true
	}

	if !changed {
		return data, false
	}
	out, err := json.Marshal(payload)
	if err != nil {
		return data, false
	}
	return string(out), true
}

func normalizeOpenAIChatCompletionChunkChoices(raw json.RawMessage) (json.RawMessage, bool, error) {
	var choices []json.RawMessage
	if err := json.Unmarshal(raw, &choices); err != nil {
		return nil, false, err
	}

	changed := false
	for i := range choices {
		choiceRaw, choiceChanged, err := normalizeOpenAIChatCompletionChunkChoice(choices[i], i)
		if err != nil {
			return nil, false, err
		}
		if choiceChanged {
			choices[i] = choiceRaw
			changed = true
		}
	}

	if !changed {
		return raw, false, nil
	}
	out, err := json.Marshal(choices)
	if err != nil {
		return nil, false, err
	}
	return out, true, nil
}

func normalizeOpenAIChatCompletionChunkChoice(raw json.RawMessage, arrayIndex int) (json.RawMessage, bool, error) {
	var choice map[string]json.RawMessage
	if len(bytes.TrimSpace(raw)) > 0 && string(bytes.TrimSpace(raw)) != "null" {
		if err := json.Unmarshal(raw, &choice); err != nil {
			return nil, false, err
		}
	}
	if choice == nil {
		choice = make(map[string]json.RawMessage)
	}

	changed := false
	if !hasNonNullJSONField(choice, "index") {
		choice["index"] = mustMarshalRaw(arrayIndex)
		changed = true
	}
	if !hasNonNullJSONField(choice, "delta") {
		choice["delta"] = defaultOpenAIChatCompletionChunkDelta(choice)
		changed = true
	}

	if !changed {
		return raw, false, nil
	}
	out, err := json.Marshal(choice)
	if err != nil {
		return nil, false, err
	}
	return out, true, nil
}

func defaultOpenAIChatCompletionChunkDelta(choice map[string]json.RawMessage) json.RawMessage {
	delta := make(map[string]json.RawMessage)
	if content, ok := firstProviderChoiceContent(choice); ok {
		delta["content"] = content
	}
	if role, ok := firstProviderChoiceStringField(choice, "role"); ok {
		delta["role"] = role
	}
	if toolCalls, ok := choice["tool_calls"]; ok && rawToolCallsNonEmpty(toolCalls) {
		delta["tool_calls"] = toolCalls
	}
	if functionCall, ok := choice["function_call"]; ok && rawFunctionCallNonEmpty(functionCall) {
		delta["function_call"] = functionCall
	}
	if len(delta) == 0 {
		return json.RawMessage("{}")
	}
	out, err := json.Marshal(delta)
	if err != nil {
		return json.RawMessage("{}")
	}
	return out
}

func firstProviderChoiceStringField(choice map[string]json.RawMessage, key string) (json.RawMessage, bool) {
	raw, ok := choice[key]
	if !ok || len(bytes.TrimSpace(raw)) == 0 || string(bytes.TrimSpace(raw)) == "null" {
		return nil, false
	}
	if isJSONString(raw) {
		return raw, true
	}
	return nil, false
}

func canonicalizeChatUsageKey(body []byte, payload map[string]json.RawMessage) {
	alias := false
	for key := range payload {
		if key != "usage" && strings.EqualFold(key, "usage") {
			delete(payload, key)
			alias = true
		}
	}
	if alias {
		payload["usage"] = rawOpenAIUsage(body)
	}
}

func normalizeOpenAIChatCompletionResponse(body []byte, requestedModel string, now time.Time) ([]byte, bool, error) {
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, false, err
	}
	if payload == nil {
		return nil, false, fmt.Errorf("chat completion response is not a JSON object")
	}
	if hasNonNullJSONField(payload, "error") {
		return body, false, nil
	}

	_, hasUsage := payload["usage"]
	canonicalizeChatUsageKey(body, payload)
	changed := !hasUsage
	if !hasNonEmptyStringJSONField(payload, "object") {
		payload["object"] = mustMarshalRaw(openAIChatCompletionObject)
		changed = true
	}
	created, createdOK := jsonRawNumberAsInt64(payload["created"])
	if !hasNonNullJSONField(payload, "created") || createdOK && created == 0 {
		created := now.Unix()
		if created <= 0 {
			created = time.Now().Unix()
		}
		payload["created"] = mustMarshalRaw(created)
		changed = true
	}
	if !hasNonEmptyStringJSONField(payload, "id") {
		payload["id"] = mustMarshalRaw("chatcmpl-" + uuid.NewString())
		changed = true
	}
	if !hasNonEmptyStringJSONField(payload, "model") {
		if model := strings.TrimSpace(requestedModel); model != "" {
			payload["model"] = mustMarshalRaw(model)
			changed = true
		}
	}

	usage, usageChanged := normalizeOpenAIChatCompletionUsage(payload["usage"], false)
	if usageChanged {
		payload["usage"] = usage
		changed = true
	}

	if !hasNonNullJSONField(payload, "choices") {
		payload["choices"] = json.RawMessage("[]")
		changed = true
	} else {
		choices, choicesChanged, err := normalizeOpenAIChatCompletionChoices(payload["choices"])
		if err != nil {
			return nil, false, err
		}
		if choicesChanged {
			payload["choices"] = choices
			changed = true
		}
	}

	if !changed {
		return body, false, nil
	}
	out, err := json.Marshal(payload)
	if err != nil {
		return nil, false, err
	}
	return out, true, nil
}

func normalizeOpenAIChatCompletionStruct(resp *models.OpenAIResponse, requestedModel string) {
	if resp == nil {
		return
	}
	if strings.TrimSpace(resp.ID) == "" {
		resp.ID = "chatcmpl-" + uuid.NewString()
	}
	if strings.TrimSpace(resp.Object) == "" {
		resp.Object = openAIChatCompletionObject
	}
	if resp.Created == 0 {
		resp.Created = time.Now().Unix()
	}
	if strings.TrimSpace(resp.Model) == "" {
		resp.Model = strings.TrimSpace(requestedModel)
	}
	if resp.Usage == nil {
		resp.Usage = &models.OpenAIUsage{}
	} else if resp.Usage.TotalTokens == 0 && (resp.Usage.PromptTokens != 0 || resp.Usage.CompletionTokens != 0) {
		resp.Usage.TotalTokens = resp.Usage.PromptTokens + resp.Usage.CompletionTokens
	}

	for i := range resp.Choices {
		choice := &resp.Choices[i]
		if choice.FinishReason == nil || strings.TrimSpace(*choice.FinishReason) == "" {
			finishReason := defaultOpenAIChatStructFinishReason(*choice)
			choice.FinishReason = &finishReason
		}
		if strings.TrimSpace(choice.Message.Role) == "" {
			choice.Message.Role = "assistant"
		}
		if len(bytes.TrimSpace(choice.Message.Content)) == 0 {
			choice.Message.Content = json.RawMessage(`""`)
		}
	}
}

func defaultOpenAIChatStructFinishReason(choice models.OpenAIChoice) string {
	if len(choice.Message.ToolCalls) > 0 {
		return "tool_calls"
	}
	return "stop"
}

func normalizeOpenAIChatCompletionChoices(raw json.RawMessage) (json.RawMessage, bool, error) {
	var choices []json.RawMessage
	if err := json.Unmarshal(raw, &choices); err != nil {
		return nil, false, err
	}

	changed := false
	for i := range choices {
		choiceRaw, choiceChanged, err := normalizeOpenAIChatCompletionChoice(choices[i], i)
		if err != nil {
			return nil, false, err
		}
		if choiceChanged {
			choices[i] = choiceRaw
			changed = true
		}
	}

	if !changed {
		return raw, false, nil
	}
	out, err := json.Marshal(choices)
	if err != nil {
		return nil, false, err
	}
	return out, true, nil
}

func normalizeOpenAIChatCompletionChoice(raw json.RawMessage, arrayIndex int) (json.RawMessage, bool, error) {
	var choice map[string]json.RawMessage
	if len(bytes.TrimSpace(raw)) > 0 && string(bytes.TrimSpace(raw)) != "null" {
		if err := json.Unmarshal(raw, &choice); err != nil {
			return nil, false, err
		}
	}
	if choice == nil {
		choice = make(map[string]json.RawMessage)
	}

	changed := false
	if !hasNonNullJSONField(choice, "index") {
		choice["index"] = mustMarshalRaw(arrayIndex)
		changed = true
	}
	if !hasNonEmptyStringJSONField(choice, "finish_reason") {
		choice["finish_reason"] = mustMarshalRaw(defaultOpenAIChatChoiceFinishReason(choice))
		changed = true
	}

	message, messageChanged := normalizeOpenAIChatCompletionMessage(choice)
	if messageChanged {
		choice["message"] = message
		changed = true
	}

	if !changed {
		return raw, false, nil
	}
	out, err := json.Marshal(choice)
	if err != nil {
		return nil, false, err
	}
	return out, true, nil
}

func normalizeOpenAIChatCompletionMessage(choice map[string]json.RawMessage) (json.RawMessage, bool) {
	var message map[string]json.RawMessage
	changed := false
	if raw, ok := choice["message"]; ok && len(bytes.TrimSpace(raw)) > 0 && string(bytes.TrimSpace(raw)) != "null" {
		if err := json.Unmarshal(raw, &message); err == nil && message != nil {
		} else {
			message = make(map[string]json.RawMessage)
			changed = true
		}
	} else {
		message = make(map[string]json.RawMessage)
		changed = true
	}

	if !hasNonEmptyStringJSONField(message, "role") {
		message["role"] = mustMarshalRaw("assistant")
		changed = true
	}
	if !hasNonNullJSONField(message, "content") {
		if content, ok := firstProviderChoiceContent(choice); ok {
			message["content"] = content
		} else {
			message["content"] = mustMarshalRaw("")
		}
		changed = true
	}
	if !hasNonNullJSONField(message, "tool_calls") {
		if toolCalls, ok := choice["tool_calls"]; ok && rawToolCallsNonEmpty(toolCalls) {
			message["tool_calls"] = toolCalls
			changed = true
		}
	}
	if !hasNonNullJSONField(message, "function_call") {
		if functionCall, ok := choice["function_call"]; ok && rawFunctionCallNonEmpty(functionCall) {
			message["function_call"] = functionCall
			changed = true
		}
	}

	if !changed {
		return choice["message"], false
	}
	out, err := json.Marshal(message)
	if err != nil {
		return choice["message"], false
	}
	return out, true
}

func firstProviderChoiceContent(choice map[string]json.RawMessage) (json.RawMessage, bool) {
	for _, key := range []string{"content", "text", "output_text"} {
		raw, ok := choice[key]
		if !ok || len(bytes.TrimSpace(raw)) == 0 || string(bytes.TrimSpace(raw)) == "null" {
			continue
		}
		if isJSONString(raw) {
			return raw, true
		}
	}
	return nil, false
}

func choiceMessageHasToolCall(choice map[string]json.RawMessage) bool {
	raw, ok := choice["message"]
	if !ok || len(bytes.TrimSpace(raw)) == 0 || string(bytes.TrimSpace(raw)) == "null" {
		return false
	}
	var message map[string]json.RawMessage
	if err := json.Unmarshal(raw, &message); err != nil || message == nil {
		return false
	}
	return rawToolCallsNonEmpty(message["tool_calls"]) || rawFunctionCallNonEmpty(message["function_call"])
}

func choiceHasToolCall(choice map[string]json.RawMessage) bool {
	return rawToolCallsNonEmpty(choice["tool_calls"]) || rawFunctionCallNonEmpty(choice["function_call"]) || choiceMessageHasToolCall(choice)
}

func rawToolCallsNonEmpty(raw json.RawMessage) bool {
	if len(bytes.TrimSpace(raw)) == 0 || string(bytes.TrimSpace(raw)) == "null" {
		return false
	}
	var calls []json.RawMessage
	return json.Unmarshal(raw, &calls) == nil && len(calls) > 0
}

func rawFunctionCallNonEmpty(raw json.RawMessage) bool {
	if len(bytes.TrimSpace(raw)) == 0 || string(bytes.TrimSpace(raw)) == "null" {
		return false
	}
	var call map[string]json.RawMessage
	return json.Unmarshal(raw, &call) == nil && len(call) > 0
}

func defaultOpenAIChatChoiceFinishReason(choice map[string]json.RawMessage) string {
	if choiceHasToolCall(choice) {
		return "tool_calls"
	}
	if raw, ok := choice["stop_reason"]; ok {
		var reason string
		if err := json.Unmarshal(raw, &reason); err == nil {
			switch strings.TrimSpace(reason) {
			case "tool_use":
				return "tool_calls"
			case "max_tokens":
				return "length"
			case "end_turn", "stop_sequence":
				return "stop"
			}
		}
	}
	return "stop"
}

var chatUsageFields = [...]string{
	"prompt_tokens", "completion_tokens", "total_tokens", "reasoning_tokens", "prompt_tokens_details", "completion_tokens_details",
}

func chatUsageNeedsResolution(usage map[string]json.RawMessage) bool {
	for _, name := range []string{"prompt_tokens", "completion_tokens", "total_tokens", "reasoning_tokens"} {
		if raw, ok := usage[name]; ok && rawJSONIsNullOrEmpty(raw) {
			return true
		}
	}
	return hasCaseFoldedJSONFieldAlias(usage, chatUsageFields[:]...)
}

func resolveChatUsageFields(raw json.RawMessage, usage map[string]json.RawMessage) {
	members, ok := decodeOrderedRawJSONObject(raw)
	if !ok {
		return
	}
	for _, member := range members {
		for _, name := range chatUsageFields {
			if !strings.EqualFold(member.name, name) {
				continue
			}
			if member.name != name {
				delete(usage, member.name)
			}
			if name == "prompt_tokens_details" || name == "completion_tokens_details" || !rawJSONIsNullOrEmpty(member.value) {
				usage[name] = member.value
			}
			break
		}
	}
}

func normalizeOpenAIChatCompletionUsage(raw json.RawMessage, rewriteAliases bool) (json.RawMessage, bool) {
	if rawJSONIsNullOrEmpty(raw) {
		return json.RawMessage(`{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0}`), true
	}

	var usage map[string]json.RawMessage
	if err := json.Unmarshal(raw, &usage); err != nil || usage == nil {
		return raw, false
	}
	needsResolution := chatUsageNeedsResolution(usage)
	if rewriteAliases && !needsResolution {
		return raw, false
	}
	canonical := usage["prompt_tokens"] != nil && usage["completion_tokens"] != nil && usage["total_tokens"] != nil
	if needsResolution {
		resolveChatUsageFields(raw, usage)
	}

	prompt, hasPrompt := jsonRawNumberAsInt64(usage["prompt_tokens"])
	completion, hasCompletion := jsonRawNumberAsInt64(usage["completion_tokens"])
	total, hasTotal := jsonRawNumberAsInt64(usage["total_tokens"])
	inferTotal := !hasTotal || total == 0 && (prompt != 0 || completion != 0)
	if !rewriteAliases && canonical && hasPrompt && hasCompletion && !inferTotal {
		return raw, false
	}
	if !hasPrompt {
		usage["prompt_tokens"] = json.RawMessage("0")
	}
	if !hasCompletion {
		usage["completion_tokens"] = json.RawMessage("0")
	}
	if inferTotal {
		usage["total_tokens"] = json.RawMessage(strconv.FormatInt(prompt+completion, 10))
	}
	out, err := json.Marshal(usage)
	if err != nil {
		return raw, false
	}
	return out, true
}

func hasNonNullJSONField(m map[string]json.RawMessage, key string) bool {
	raw, ok := m[key]
	if !ok {
		return false
	}
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && string(trimmed) != "null"
}

func hasNonEmptyStringJSONField(m map[string]json.RawMessage, key string) bool {
	raw, ok := m[key]
	if !ok {
		return false
	}
	var value string
	return json.Unmarshal(raw, &value) == nil && strings.TrimSpace(value) != ""
}

func jsonRawString(raw json.RawMessage) string {
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return ""
	}
	return strings.TrimSpace(value)
}

func isJSONString(raw json.RawMessage) bool {
	var value string
	return json.Unmarshal(raw, &value) == nil
}

func jsonRawNumberAsInt64(raw json.RawMessage) (int64, bool) {
	if len(bytes.TrimSpace(raw)) == 0 || string(bytes.TrimSpace(raw)) == "null" {
		return 0, false
	}
	var number json.Number
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&number); err != nil {
		return 0, false
	}
	value, err := number.Int64()
	if err != nil {
		return 0, false
	}
	return value, true
}

func mustMarshalRaw(v interface{}) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}
