package proxy

import (
	"bytes"
	"strconv"
	"strings"
)

type ordinaryChatDelta struct {
	progress             upstreamSemanticProgress
	id, model            string
	created              int64
	modelStart, modelEnd int
	identified           bool
}

var (
	ordinaryChatDeltaFields = []string{
		"choices", "created", "id", "model", "object", "usage", "copilot_usage",
		"system_fingerprint", "service_tier", "obfuscation", "padding",
	}
	ordinaryChatDeltaChoiceFields = []string{
		"index", "delta", "finish_reason", "logprobs", "content_filter_results", "content_filter_offsets",
	}
	ordinaryChatDeltaMessageFields = []string{
		"content", "tool_calls", "role", "reasoning_text", "reasoning_content", "reasoning",
		"refusal", "function_call", "audio",
	}
	ordinaryChatDeltaToolCallFields = []string{"index", "function", "id", "type"}
	ordinaryChatDeltaFunctionFields = []string{"arguments", "name"}
)

func scanOrdinaryChatDelta(eventType, data string) (ordinaryChatDelta, bool) {
	if eventType != "" && eventType != "message" {
		return ordinaryChatDelta{}, false
	}
	var scratch [1024]byte
	payload := append(scratch[:0], data...)
	members, ok := newRawJSONMemberScanner(payload, 1, ordinaryChatDeltaFields)
	out := ordinaryChatDelta{progress: upstreamProgressAllowedPreamble}
	hasObject, hasChoices := false, false
	for ok {
		name, start, end, done, valid := members.next()
		if !valid {
			break
		}
		if done {
			out.identified = hasObject && out.id != "" && out.model != "" && out.created > 0
			return out, hasChoices
		}
		raw := payload[start:end]
		switch name {
		case "id":
			out.id, ok = ordinaryChatIdentity(data[start:end])
		case "model":
			out.model, ok = ordinaryChatIdentity(data[start:end])
			out.modelStart, out.modelEnd = start, end
		case "object":
			hasObject = string(raw) == `"chat.completion.chunk"`
			ok = hasObject
		case "created":
			created, err := strconv.ParseInt(data[start:end], 10, 64)
			out.created, ok = created, err == nil
		case "choices":
			hasChoices = scanOrdinaryChatDeltaChoices(raw, &out)
			ok = hasChoices
		case "usage", "copilot_usage":
			ok = rawJSONIsNullOrEmpty(raw)
		case "system_fingerprint", "service_tier":
			ok = rawJSONStringOrNull(raw)
		case "obfuscation", "padding":
			ok = rawJSONStringOrNull(raw)
			if raw[0] == '"' {
				out.progress = upstreamProgressUnknown
			}
		}
	}
	return ordinaryChatDelta{}, false
}

func ordinaryChatIdentity(raw string) (string, bool) {
	if len(raw) < 3 || raw[0] != '"' || strings.IndexByte(raw, '\\') >= 0 {
		return "", false
	}
	value := raw[1 : len(raw)-1]
	return value, strings.TrimSpace(value) == value
}

func rawJSONStringOrNull(raw []byte) bool {
	return raw[0] == '"' || raw[0] == 'n'
}

func scanOrdinaryChatDeltaChoices(raw []byte, out *ordinaryChatDelta) bool {
	choices, ok := newRawJSONArrayScanner(raw)
	if !ok {
		return false
	}
	start, end, done, ok := choices.next()
	if !ok || done {
		return false
	}
	if _, _, done, ok = choices.next(); !ok || !done {
		return false
	}
	choice := raw[start:end]
	members, ok := newRawJSONMemberScanner(choice, 0, ordinaryChatDeltaChoiceFields)
	hasIndex, hasDelta := false, false
	for ok {
		name, start, end, done, valid := members.next()
		if !valid || done {
			return valid && hasIndex && hasDelta
		}
		value := choice[start:end]
		switch name {
		case "index":
			hasIndex = string(value) == "0"
			ok = hasIndex
		case "delta":
			hasDelta = scanOrdinaryChatDeltaMessage(value, out)
			ok = hasDelta
		case "finish_reason":
			ok = value[0] == 'n'
		}
	}
	return false
}

func scanOrdinaryChatDeltaMessage(delta []byte, out *ordinaryChatDelta) bool {
	members, ok := newRawJSONMemberScanner(delta, 0, ordinaryChatDeltaMessageFields)
	for ok {
		name, start, end, done, valid := members.next()
		if !valid || done {
			return valid
		}
		value := delta[start:end]
		if value[0] == 'n' {
			continue
		}
		switch name {
		case "role":
			ok = value[0] == '"'
		case "tool_calls":
			ok = scanOrdinaryChatDeltaToolCalls(value)
			out.progress = mergeUpstreamSemanticProgress(out.progress, upstreamProgressToolActivity)
		case "function_call", "audio":
			ok = false
		default:
			ok = value[0] == '"'
			if len(value) > 2 {
				out.progress = mergeUpstreamSemanticProgress(out.progress, upstreamProgressSemanticOutput)
			}
		}
	}
	return false
}

func scanOrdinaryChatDeltaToolCalls(raw []byte) bool {
	calls, ok := newRawJSONArrayScanner(raw)
	for ok {
		start, end, done, valid := calls.next()
		if !valid || done {
			return valid
		}
		ok = scanOrdinaryChatDeltaToolCall(raw[start:end])
	}
	return false
}

func scanOrdinaryChatDeltaToolCall(call []byte) bool {
	members, ok := newRawJSONMemberScanner(call, 0, ordinaryChatDeltaToolCallFields)
	for ok {
		name, start, end, done, valid := members.next()
		if !valid || done {
			return valid
		}
		value := call[start:end]
		switch name {
		case "index":
			_, ok = rawJSONInt(value)
		case "function":
			ok = scanOrdinaryChatDeltaFunction(value)
		default:
			ok = rawJSONStringOrNull(value)
		}
	}
	return false
}

func scanOrdinaryChatDeltaFunction(function []byte) bool {
	members, ok := newRawJSONMemberScanner(function, 0, ordinaryChatDeltaFunctionFields)
	for ok {
		_, start, _, done, valid := members.next()
		if !valid || done {
			return valid
		}
		ok = rawJSONStringOrNull(function[start:])
	}
	return false
}

func anthropicStreamDataInert(data []byte) bool {
	object, ok := newStrictRawJSONObjectScanner(data)
	inert := false
	for ok {
		key, start, end, done, valid := object.next()
		if !valid || done {
			return valid && inert
		}
		switch string(key) {
		case "index", "delta", "content_block":
		case "type":
			if inert {
				return false
			}
			switch string(data[start:end]) {
			case `"content_block_delta"`, `"content_block_start"`, `"content_block_stop"`, `"ping"`:
				inert = true
			default:
				return false
			}
		default:
			for _, name := range [...]string{"type", "error", "usage", "copilot_usage", "message", "model"} {
				if bytes.EqualFold(key, []byte(name)) {
					return false
				}
			}
		}
	}
	return false
}
