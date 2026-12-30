package proxy

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/sozercan/vekil/models"
)

type rawJSONCursor struct {
	data        []byte
	pos         int
	first, done bool
}

func newRawJSONCursor(data []byte, pos int, opening byte) (rawJSONCursor, bool) {
	pos = skipRawJSONSpace(data, pos)
	if pos >= len(data) || data[pos] != opening {
		return rawJSONCursor{}, false
	}
	return rawJSONCursor{data: data, pos: pos + 1, first: true}, true
}

func (c *rawJSONCursor) nextStart(close byte) (start int, done, ok bool) {
	if c.done {
		return 0, true, true
	}
	pos := skipRawJSONSpace(c.data, c.pos)
	if pos >= len(c.data) {
		return 0, false, false
	}
	if c.data[pos] == close {
		c.done = true
		c.pos = pos + 1
		return 0, true, true
	}
	if !c.first {
		if c.data[pos] != ',' {
			return 0, false, false
		}
		pos = skipRawJSONSpace(c.data, pos+1)
	}
	c.first = false
	return pos, false, true
}

func (c *rawJSONCursor) atEnd() bool {
	return skipRawJSONSpace(c.data, c.pos) == len(c.data)
}

type rawJSONObjectScanner struct {
	rawJSONCursor
	depth int
}

func newRawJSONObjectScanner(data []byte) (rawJSONObjectScanner, bool) {
	return rawJSONObjectAt(data, 0, 0)
}

func newStrictRawJSONObjectScanner(data []byte) (rawJSONObjectScanner, bool) {
	return rawJSONObjectAt(data, 0, 1)
}

func rawJSONObjectAt(data []byte, pos, depth int) (rawJSONObjectScanner, bool) {
	c, ok := newRawJSONCursor(data, pos, '{')
	return rawJSONObjectScanner{rawJSONCursor: c, depth: depth}, ok
}

func (s *rawJSONObjectScanner) nextKey() (key []byte, start int, done, ok bool) {
	pos, done, ok := s.nextStart('}')
	if done || !ok {
		return nil, 0, done, ok
	}
	left, right, after, escaped, ok := scanRawJSONString(s.data, pos)
	if !ok || escaped {
		return nil, 0, false, false
	}
	pos = skipRawJSONSpace(s.data, after)
	if pos >= len(s.data) || s.data[pos] != ':' {
		return nil, 0, false, false
	}
	return s.data[left:right], skipRawJSONSpace(s.data, pos+1), false, true
}

func (s *rawJSONObjectScanner) value(start int) ([]byte, bool) {
	var ok bool
	if s.depth == 0 {
		s.pos, ok = skipRawJSONValue(s.data, start)
	} else {
		s.pos, ok = scanStrictRawJSONValue(s.data, start, s.depth)
	}
	if !ok {
		return nil, false
	}
	return s.data[start:s.pos], true
}

func (s *rawJSONObjectScanner) next() (key []byte, start, end int, done, ok bool) {
	key, start, done, ok = s.nextKey()
	if done || !ok {
		return nil, 0, 0, done, ok && s.atEnd()
	}
	_, ok = s.value(start)
	return key, start, s.pos, false, ok
}

type rawJSONFieldRange struct{ start, end int }

type rawJSONFieldValue struct{ name, value string }

type rawJSONUniqueFields struct {
	body    []byte
	fields  map[string]rawJSONFieldRange
	closing int
}

func scanUniqueRawJSONFields(body []byte, rewritten ...string) (rawJSONUniqueFields, bool) {
	object, ok := newStrictRawJSONObjectScanner(body)
	if !ok {
		return rawJSONUniqueFields{}, false
	}
	scanned := rawJSONUniqueFields{body: body, fields: make(map[string]rawJSONFieldRange, 16)}
	for {
		key, start, end, done, ok := object.next()
		if !ok {
			return rawJSONUniqueFields{}, false
		}
		if done {
			scanned.closing = object.pos - 1
			return scanned, true
		}
		if _, duplicate := scanned.fields[string(key)]; duplicate {
			return rawJSONUniqueFields{}, false
		}
		for _, name := range rewritten {
			if string(key) != name && strings.EqualFold(string(key), name) {
				return rawJSONUniqueFields{}, false
			}
		}
		scanned.fields[string(key)] = rawJSONFieldRange{start: start, end: end}
	}
}

func (f rawJSONUniqueFields) raw(name string) (json.RawMessage, bool) {
	field, ok := f.fields[name]
	return f.body[field.start:field.end:field.end], ok
}

func (f rawJSONUniqueFields) with(values ...rawJSONFieldValue) []byte {
	type edit struct {
		start, end int
		text       string
	}
	size := len(f.body)
	edits := make([]edit, 0, len(values))
	members := len(f.fields)
	for _, value := range values {
		if field, exists := f.fields[value.name]; exists {
			edits = append(edits, edit{start: field.start, end: field.end, text: value.value})
		} else {
			text := strconv.Quote(value.name) + ":" + value.value
			if members > 0 {
				text = "," + text
			}
			members++
			edits = append(edits, edit{start: f.closing, end: f.closing, text: text})
		}
		size += len(edits[len(edits)-1].text)
	}
	slices.SortStableFunc(edits, func(a, b edit) int { return a.start - b.start })
	out := make([]byte, 0, size)
	next := 0
	for _, edit := range edits {
		out = append(out, f.body[next:edit.start]...)
		out = append(out, edit.text...)
		next = edit.end
	}
	return append(out, f.body[next:]...)
}

func rawJSONMayContain(raw []byte, token string) bool {
	return bytes.Contains(raw, []byte(token)) || rawJSONEscapesASCIIWord(raw)
}

func rawJSONMayContainCacheControl(raw []byte) bool {
	return rawJSONMayContainFoldedUnderscoreToken(raw, "cache_control")
}

func rawJSONMayContainFoldedUnderscoreToken(raw []byte, token string) bool {
	anchor := strings.IndexByte(token, '_')
	for pos := 0; pos < len(raw); pos++ {
		next := bytes.IndexByte(raw[pos:], '_')
		if next < 0 {
			break
		}
		pos += next
		start := pos - anchor
		if start >= 0 && start+len(token) <= len(raw) && strings.EqualFold(string(raw[start:start+len(token)]), token) {
			return true
		}
	}
	return rawJSONEscapesASCIIWord(raw)
}

func rawJSONEscapesASCIIWord(raw []byte) bool {
	prefix := []byte(`\u00`)
	for {
		index := bytes.Index(raw, prefix)
		if index < 0 {
			return false
		}
		raw = raw[index+len(prefix):]
		if len(raw) < 2 {
			return false
		}
		value, err := strconv.ParseUint(string(raw[:2]), 16, 8)
		if err != nil {
			continue
		}
		char := byte(value)
		if char == '_' || char == '-' || char >= '0' && char <= '9' || char|0x20 >= 'a' && char|0x20 <= 'z' {
			return true
		}
	}
}

func reusableRawJSONString(validJSON json.RawMessage) (json.RawMessage, bool) {
	raw := bytes.TrimSpace(validJSON)
	if len(raw) < 2 || raw[0] != '"' || !utf8.Valid(raw) ||
		bytes.Contains(raw, []byte(`\u`)) || bytes.Contains(raw, []byte(`\/`)) {
		return nil, false
	}
	return raw[:len(raw):len(raw)], true
}

type rawJSONArrayScanner struct{ rawJSONCursor }

func newRawJSONArrayScanner(data []byte) (rawJSONArrayScanner, bool) {
	c, ok := newRawJSONCursor(data, 0, '[')
	return rawJSONArrayScanner{c}, ok
}

func (s *rawJSONArrayScanner) next() (start, end int, done, ok bool) {
	start, done, ok = s.nextStart(']')
	if done || !ok {
		return 0, 0, done, ok && s.atEnd()
	}
	s.pos, ok = skipRawJSONValue(s.data, start)
	return start, s.pos, false, ok
}

func skipRawJSONSpace(data []byte, pos int) int {
	for pos < len(data) {
		switch data[pos] {
		case ' ', '\t', '\n', '\r':
			pos++
		default:
			return pos
		}
	}
	return pos
}

const maxFastRawJSONNestingDepth = 64

func scanRawJSONString(data []byte, pos int) (contentStart, contentEnd, end int, escaped, ok bool) {
	if pos >= len(data) || data[pos] != '"' {
		return 0, 0, 0, false, false
	}
	contentStart = pos + 1
	nonASCII := false
	for pos = contentStart; pos < len(data); pos++ {
		switch data[pos] {
		case '\\':
			escaped = true
			pos++
			if pos >= len(data) {
				return 0, 0, 0, false, false
			}
			if data[pos] == 'u' {
				if !hasJSONHexQuad(data[pos+1:]) {
					return 0, 0, 0, false, false
				}
				pos += 4
			} else if !isJSONSimpleEscape(data[pos]) {
				return 0, 0, 0, false, false
			}
		case '"':
			if nonASCII && !utf8.Valid(data[contentStart:pos]) {
				return 0, 0, 0, false, false
			}
			return contentStart, pos, pos + 1, escaped, true
		default:
			if data[pos] < 0x20 {
				return 0, 0, 0, false, false
			}
			nonASCII = nonASCII || data[pos] >= utf8.RuneSelf
		}
	}
	return 0, 0, 0, false, false
}

func isJSONSimpleEscape(c byte) bool {
	switch c {
	case 'b', 'f', 'n', 'r', 't', '\\', '/', '"':
		return true
	default:
		return false
	}
}

func hasJSONHexQuad(data []byte) bool {
	return len(data) >= 4 && isRawJSONHex(data[0]) && isRawJSONHex(data[1]) && isRawJSONHex(data[2]) && isRawJSONHex(data[3])
}

func isRawJSONHex(value byte) bool {
	return value >= '0' && value <= '9' || value >= 'a' && value <= 'f' || value >= 'A' && value <= 'F'
}

func scanStrictRawJSONValue(data []byte, pos, depth int) (int, bool) {
	pos = skipRawJSONSpace(data, pos)
	if pos >= len(data) {
		return 0, false
	}
	switch data[pos] {
	case '"':
		_, _, end, _, ok := scanRawJSONString(data, pos)
		return end, ok
	case '{', '[':
		if depth >= maxFastRawJSONNestingDepth {
			return 0, false
		}
		return scanStrictRawJSONContainer(data, pos, depth+1)
	case 't':
		return scanStrictRawJSONLiteral(data, pos, "true")
	case 'f':
		return scanStrictRawJSONLiteral(data, pos, "false")
	case 'n':
		return scanStrictRawJSONLiteral(data, pos, "null")
	default:
		return scanStrictRawJSONNumber(data, pos)
	}
}

func scanStrictRawJSONContainer(data []byte, pos, depth int) (int, bool) {
	closing := byte(']')
	if data[pos] == '{' {
		closing = '}'
	}
	cursor := rawJSONCursor{data: data, pos: pos + 1, first: true}
	for {
		start, done, ok := cursor.nextStart(closing)
		if !ok || done {
			return cursor.pos, ok
		}
		if closing == '}' {
			_, _, after, _, valid := scanRawJSONString(data, start)
			if !valid {
				return 0, false
			}
			colon := skipRawJSONSpace(data, after)
			if colon >= len(data) || data[colon] != ':' {
				return 0, false
			}
			start = colon + 1
		}
		cursor.pos, ok = scanStrictRawJSONValue(data, start, depth)
		if !ok {
			return 0, false
		}
	}
}

func scanStrictRawJSONLiteral(data []byte, pos int, literal string) (int, bool) {
	if len(data)-pos < len(literal) {
		return 0, false
	}
	for i := range literal {
		if data[pos+i] != literal[i] {
			return 0, false
		}
	}
	return pos + len(literal), true
}

type jsonNumberState uint8

const (
	numberInvalid jsonNumberState = iota
	numberStart
	numberMinus
	numberZero
	numberInteger
	numberDot
	numberFraction
	numberExponent
	numberExponentSign
	numberExponentDigits
)

func (s jsonNumberState) complete() bool {
	return s == numberInteger || s == numberZero || s == numberFraction || s == numberExponentDigits
}

func (s jsonNumberState) next(c byte) jsonNumberState {
	switch {
	case c == '-' && s == numberStart:
		return numberMinus
	case c == '.' && (s == numberZero || s == numberInteger):
		return numberDot
	case (c == 'e' || c == 'E') && (s == numberZero || s == numberInteger || s == numberFraction):
		return numberExponent
	case (c == '+' || c == '-') && s == numberExponent:
		return numberExponentSign
	case c >= '0' && c <= '9':
		switch s {
		case numberStart, numberMinus:
			if c == '0' {
				return numberZero
			}
			return numberInteger
		case numberInteger:
			return numberInteger
		case numberInvalid, numberZero:
			return numberInvalid
		case numberDot, numberFraction:
			return numberFraction
		case numberExponent, numberExponentSign, numberExponentDigits:
			return numberExponentDigits
		}
	}
	return numberInvalid
}

func scanStrictRawJSONNumber(data []byte, pos int) (int, bool) {
	state := numberStart
	for pos < len(data) {
		next := state.next(data[pos])
		if next == numberInvalid {
			break
		}
		state = next
		pos++
	}
	return pos, state.complete()
}

func skipRawJSONValue(data []byte, pos int) (int, bool) {
	pos = skipRawJSONSpace(data, pos)
	if pos >= len(data) {
		return 0, false
	}
	switch data[pos] {
	case '"':
		_, _, end, _, ok := scanRawJSONString(data, pos)
		return end, ok
	case '{', '[':
		depth := 0
		for i := pos; i < len(data); i++ {
			switch data[i] {
			case '"':
				_, _, end, _, ok := scanRawJSONString(data, i)
				if !ok {
					return 0, false
				}
				i = end - 1
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				if depth == 0 {
					return i + 1, true
				}
			}
		}
		return 0, false
	default:
		for i := pos; i < len(data); i++ {
			switch data[i] {
			case ',', '}', ']', ' ', '\t', '\n', '\r':
				return i, i > pos
			}
		}
		return len(data), true
	}
}

func rawJSONKeyEqualFold(key []byte, want string) bool {
	return bytes.EqualFold(key, []byte(want))
}

func rawJSONNonEmptyString(raw []byte) bool {
	raw = bytes.TrimSpace(raw)
	contentStart, contentEnd, end, escaped, ok := scanRawJSONString(raw, 0)
	if !ok || escaped || end != len(raw) {
		return false
	}
	return len(bytes.TrimSpace(raw[contentStart:contentEnd])) > 0
}

func rawJSONNonNull(raw []byte) bool {
	raw = bytes.TrimSpace(raw)
	return len(raw) > 0 && !bytes.Equal(raw, []byte("null"))
}

func nonEmptyJSONArray(validJSON []byte) bool {
	raw := bytes.TrimSpace(validJSON)
	if len(raw) < 3 || raw[0] != '[' {
		return false
	}
	first := skipRawJSONSpace(raw, 1)
	return first < len(raw) && raw[first] != ']'
}

func rawJSONInt(raw []byte) (int, bool) {
	raw = bytes.TrimSpace(raw)
	value, err := strconv.Atoi(string(raw))
	if err != nil {
		return 0, false
	}
	return value, true
}

func rawJSONCreatedUnchangedByNormalizer(raw []byte) bool {
	raw = bytes.TrimSpace(raw)
	if !rawJSONNonNull(raw) {
		return false
	}
	value, err := strconv.ParseInt(string(raw), 10, 64)
	return err != nil || value != 0
}

func extractTopLevelJSONStringFast(body []byte, field string, lastMatch bool) (value string, found, ok bool) {
	if !json.Valid(body) {
		return "", false, false
	}
	return extractTopLevelJSONStringFastValidated(body, field, lastMatch)
}

func extractTopLevelJSONStringFastValidated(body []byte, field string, lastMatch bool) (value string, found, ok bool) {
	object, ok := newRawJSONObjectScanner(body)
	if !ok {
		return "", false, false
	}
	var raw []byte
	for {
		key, start, end, done, scanOK := object.next()
		if !scanOK {
			return "", false, false
		}
		if done {
			break
		}
		if string(key) != field {
			continue
		}
		raw = body[start:end]
		found = true
		if !lastMatch {
			break
		}
	}
	if !found {
		return "", false, true
	}

	return decodeRequestString(raw), true, true
}

func inspectCanonicalOpenAIChatCompletionResponse(data []byte, requestedModel string) (models.OpenAIUsage, json.RawMessage, bool) {
	var copilot json.RawMessage
	object, ok := newStrictRawJSONObjectScanner(data)
	var usage models.OpenAIUsage
	var id, kind, created, choices, hasUsage bool
	model := strings.TrimSpace(requestedModel) == ""
	for ok {
		key, start, done, valid := object.nextKey()
		if !valid {
			break
		}
		if done {
			return usage, copilot, object.atEnd() && id && kind && created && model && choices && hasUsage
		}
		switch string(key) {
		case "error":
			return models.OpenAIUsage{}, nil, false
		case "choices":
			object.pos, choices = inspectCanonicalChatChoices(data, start)
			ok = choices
		case "usage":
			usage, object.pos, hasUsage = inspectCanonicalChatUsage(data, start)
			ok = hasUsage
		default:
			raw, valid := object.value(start)
			if !valid {
				return models.OpenAIUsage{}, nil, false
			}
			switch string(key) {
			case "id":
				id = rawJSONNonEmptyString(raw)
				ok = id
			case "object":
				kind = rawJSONNonEmptyString(raw)
				ok = kind
			case "model":
				model = rawJSONNonEmptyString(raw)
				ok = model
			case "created":
				created = rawJSONCreatedUnchangedByNormalizer(raw)
				ok = created
			default:
				if rawJSONKeyEqualFold(key, "copilot_usage") {
					copilot = raw
				}
				ok = !rawJSONKeyEqualFold(key, "usage")
			}
		}
	}
	return models.OpenAIUsage{}, nil, false
}

func inspectCanonicalChatUsage(data []byte, pos int) (models.OpenAIUsage, int, bool) {
	object, ok := rawJSONObjectAt(data, pos, 2)
	var usage models.OpenAIUsage
	var prompt, completion, total bool
	for ok {
		key, start, done, valid := object.nextKey()
		if !valid {
			break
		}
		if done {
			return usage, object.pos, prompt && completion && total && (usage.TotalTokens != 0 || usage.PromptTokens == 0 && usage.CompletionTokens == 0)
		}
		raw, valid := object.value(start)
		if !valid {
			break
		}
		switch string(key) {
		case "prompt_tokens":
			usage.PromptTokens, prompt = rawJSONInt(raw)
			ok = prompt
		case "completion_tokens":
			usage.CompletionTokens, completion = rawJSONInt(raw)
			ok = completion
		case "total_tokens":
			usage.TotalTokens, total = rawJSONInt(raw)
			ok = total
		case "reasoning_tokens":
			usage.ReasoningTokens, ok = rawJSONInt(raw)
		case "prompt_tokens_details":
			usage.PromptTokensDetails = nil
			ok = json.Unmarshal(raw, &usage.PromptTokensDetails) == nil
		case "completion_tokens_details":
			usage.CompletionTokensDetails = nil
			ok = json.Unmarshal(raw, &usage.CompletionTokensDetails) == nil
		default:
			for _, field := range chatUsageFields {
				if rawJSONKeyEqualFold(key, field) {
					return models.OpenAIUsage{}, 0, false
				}
			}
		}
	}
	return models.OpenAIUsage{}, 0, false
}

func inspectCanonicalChatChoices(data []byte, pos int) (int, bool) {
	array, ok := newRawJSONCursor(data, pos, '[')
	for ok {
		start, done, valid := array.nextStart(']')
		if !valid || done {
			return array.pos, valid
		}
		array.pos, ok = inspectCanonicalChatChoice(data, start)
	}
	return 0, false
}

func inspectCanonicalChatChoice(data []byte, pos int) (int, bool) {
	object, ok := rawJSONObjectAt(data, pos, 3)
	var index, finish, message bool
	for ok {
		key, start, done, valid := object.nextKey()
		if !valid {
			break
		}
		if done {
			return object.pos, index && finish && message
		}
		switch string(key) {
		case "tool_calls", "function_call":
			return 0, false
		case "message":
			object.pos, message = inspectCanonicalChatMessage(data, start)
			ok = message
		default:
			raw, valid := object.value(start)
			if !valid {
				return 0, false
			}
			switch string(key) {
			case "index":
				index = rawJSONNonNull(raw)
				ok = index
			case "finish_reason":
				finish = rawJSONNonEmptyString(raw)
				ok = finish
			}
		}
	}
	return 0, false
}

func plainJSONASCIIWord(word uint64) bool {
	const (
		ones        = 0x0101010101010101
		highBits    = 0x80 * ones
		spaces      = ' ' * ones
		quotes      = '"' * ones
		backslashes = '\\' * ones
	)
	belowSpace := word - spaces
	quoteMatch := (word ^ quotes) - ones
	backslashMatch := (word ^ backslashes) - ones
	return (word|belowSpace|quoteMatch|backslashMatch)&highBits == 0
}

func responseStringRun(p []byte) int {
	i := 0
	for {
		for len(p)-i >= 8 && plainJSONASCIIWord(binary.LittleEndian.Uint64(p[i:])) {
			i += 8
		}
		for i < len(p) && p[i] >= ' ' && p[i] != '"' && p[i] != '\\' {
			i++
		}
		if len(p)-i < 2 || p[i] != '\\' {
			return i
		}
		if isJSONSimpleEscape(p[i+1]) {
			i += 2
		} else if p[i+1] == 'u' && hasJSONHexQuad(p[i+2:]) {
			i += 6
		} else {
			return i
		}
	}
}

func inspectCanonicalChatMessage(data []byte, pos int) (int, bool) {
	object, ok := rawJSONObjectAt(data, pos, 4)
	var role, content bool
	for ok {
		key, start, done, valid := object.nextKey()
		if !valid {
			break
		}
		if done {
			return object.pos, role && content
		}
		if string(key) == "content" && start < len(data) && data[start] == '"' {
			end := start + 1 + responseStringRun(data[start+1:])
			if end >= len(data) || data[end] != '"' || !utf8.Valid(data[start+1:end]) {
				return 0, false
			}
			content = true
			object.pos = end + 1
			continue
		}
		raw, valid := object.value(start)
		if !valid {
			break
		}
		switch string(key) {
		case "role":
			role = rawJSONNonEmptyString(raw)
			ok = role
		case "content":
			content = rawJSONNonNull(raw)
			ok = content
		}
	}
	return 0, false
}

func replaceSingleTopLevelRawJSONField(body []byte, field string, replacement json.RawMessage) ([]byte, bool) {
	if !json.Valid(body) {
		return body, false
	}
	return replaceSingleTopLevelRawJSONFieldValidated(body, field, replacement)
}

func replaceSingleTopLevelRawJSONFieldValidated(body []byte, field string, replacement json.RawMessage) ([]byte, bool) {
	if !json.Valid(replacement) {
		return body, false
	}
	object, ok := newRawJSONObjectScanner(body)
	if !ok {
		return body, false
	}
	matchStart := -1
	matchEnd := -1
	for {
		key, start, end, done, ok := object.next()
		if !ok {
			return body, false
		}
		if done {
			break
		}
		if string(key) == field {
			if matchStart >= 0 {
				return body, false
			}
			matchStart = start
			matchEnd = end
			continue
		}
		if rawJSONKeyEqualFold(key, field) {
			return body, false
		}
	}
	if matchStart < 0 {
		return body, false
	}
	if matchEnd < matchStart || matchEnd > len(body) {
		return body, false
	}
	newLen := len(body) - (matchEnd - matchStart)
	maxInt := int(^uint(0) >> 1)
	if len(replacement) > maxInt-newLen {
		return body, false
	}
	newLen += len(replacement)
	out := make([]byte, 0, newLen)
	out = append(out, body[:matchStart]...)
	out = append(out, replacement...)
	out = append(out, body[matchEnd:]...)
	return out, true
}
