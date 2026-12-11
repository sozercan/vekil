package proxy

import (
	"bytes"
	"cmp"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
)

type skippedGeminiToolSchemasKey struct{}

func normalizeCopilotGeminiToolSchemas(provider *providerRuntime, path string, body []byte, owners []providerModel) ([]byte, int) {
	if provider == nil || provider.kind != providerTypeCopilot || path != providerEndpointChatCompletions {
		return body, 0
	}
	if !strings.HasPrefix(strings.ToLower(copilotInferenceModel(body, owners)), "gemini-") {
		return body, 0
	}
	start, end, found, ok := uniqueRawJSONObjectField(body, 0, len(body), "tools")
	if !ok || !found {
		return body, 0
	}
	tools, ok := newRawJSONArrayScanner(body[start:end])
	if !ok {
		return body, 0
	}
	var out []byte
	copied, skipped := 0, 0
	for {
		first, last, done, ok := tools.next()
		if !ok {
			return body, 0
		}
		if done {
			break
		}
		first, last = start+first, start+last
		kind, kindEnd, found, ok := uniqueRawJSONObjectField(body, first, last, "type")
		if !ok || !found || !rawJSONStringIs(body[kind:kindEnd], "function") {
			continue
		}
		fn, fnEnd, found, ok := uniqueRawJSONObjectField(body, first, last, "function")
		if !ok || !found {
			continue
		}
		params, paramsEnd, found, ok := uniqueRawJSONObjectField(body, fn, fnEnd, "parameters")
		if !found || !ok {
			continue
		}
		original := body[params:paramsEnd]
		updated, preserved := normalizeToolInputSchema(original)
		if preserved {
			skipped++
		}
		if !bytes.Equal(updated, original) {
			out = append(out, body[copied:params]...)
			out = append(out, updated...)
			copied = paramsEnd
		}
	}
	if copied == 0 {
		return body, skipped
	}
	return append(out, body[copied:]...), skipped
}

type geminiSchemaEdit struct {
	start, end int
	text       string
}

type geminiArraySchemaPlan struct {
	edits         []geminiSchemaEdit
	skipped       bool
	hasGuardedRef bool
}

type geminiSchemaObject struct {
	fields      map[string]any
	closeBrace  int
	maxItemsEnd int
}

func decodeGeminiSchemaValue(d *json.Decoder) (any, bool) {
	token, err := d.Token()
	if err != nil {
		return nil, false
	}
	switch token {
	case json.Delim('{'):
		obj := &geminiSchemaObject{fields: make(map[string]any)}
		for d.More() {
			key, err := d.Token()
			name, ok := key.(string)
			if err != nil || !ok {
				return nil, false
			}
			if _, duplicate := obj.fields[name]; duplicate {
				return nil, false
			}
			value, ok := decodeGeminiSchemaValue(d)
			if !ok {
				return nil, false
			}
			obj.fields[name] = value
			if name == "maxItems" {
				obj.maxItemsEnd = int(d.InputOffset())
			}
		}
		end, err := d.Token()
		obj.closeBrace = int(d.InputOffset()) - 1
		return obj, err == nil && end == json.Delim('}')
	case json.Delim('['):
		var items []any
		for d.More() {
			child, ok := decodeGeminiSchemaValue(d)
			if !ok {
				return nil, false
			}
			items = append(items, child)
		}
		end, err := d.Token()
		return items, err == nil && end == json.Delim(']')
	default:
		return token, true
	}
}

func normalizeToolInputSchema(raw json.RawMessage) (json.RawMessage, bool) {
	if !bytes.Contains(raw, []byte(`"array"`)) && !bytes.Contains(raw, []byte(`\u`)) {
		return raw, false
	}
	if !json.Valid(raw) {
		return raw, false
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	value, valid := decodeGeminiSchemaValue(decoder)
	root, object := value.(*geminiSchemaObject)
	if !valid || !object {
		return raw, false
	}
	var plan geminiArraySchemaPlan
	plan.visit(root, false, true)
	if len(plan.edits) == 0 {
		return raw, plan.skipped
	}
	if plan.hasGuardedRef {
		return raw, true
	}
	slices.SortFunc(plan.edits, func(a, b geminiSchemaEdit) int { return cmp.Compare(a.start, b.start) })
	var out bytes.Buffer
	out.Grow(len(raw))
	last := 0
	for _, edit := range plan.edits {
		out.Write(raw[last:edit.start])
		out.WriteString(edit.text)
		last = edit.end
	}
	out.Write(raw[last:])
	return out.Bytes(), plan.skipped
}

func (p *geminiArraySchemaPlan) visit(value any, preserveAnnotations, modernTuple bool) {
	if children, ok := value.([]any); ok {
		for _, child := range children {
			p.visit(child, preserveAnnotations, modernTuple)
		}
		return
	}
	obj, ok := value.(*geminiSchemaObject)
	if !ok {
		return
	}
	node := obj.fields
	if dialect, ok := node["$schema"].(string); ok {
		modernTuple = strings.TrimSuffix(dialect, "#") == "https://json-schema.org/draft/2020-12/schema"
	}
	tail, hasTail := node["unevaluatedItems"]
	guard := preserveAnnotations || hasTail
	otherItemEvaluators := false
	for key, child := range node {
		switch key {
		case "$ref", "$recursiveRef", "$dynamicRef":
			p.hasGuardedRef = p.hasGuardedRef || guard
			otherItemEvaluators = true
		case "allOf", "anyOf", "oneOf", "if", "then", "else":
			otherItemEvaluators = true
			p.visit(child, guard, modernTuple)
		case "properties", "patternProperties", "$defs", "definitions", "dependencies", "dependentSchemas":
			if children, ok := child.(*geminiSchemaObject); ok {
				for _, item := range children.fields {
					p.visit(item, false, modernTuple)
				}
			}
		case "items", "prefixItems", "contains", "not", "additionalProperties", "additionalItems", "propertyNames", "unevaluatedProperties", "unevaluatedItems", "contentSchema":
			otherItemEvaluators = otherItemEvaluators || key == "contains"
			p.visit(child, false, modernTuple)
		}
	}
	if _, ok := node["items"]; ok || !schemaTypeIncludesArray(node["type"]) {
		return
	}
	allow, booleanTail := tail.(bool)
	if preserveAnnotations || hasTail && (!modernTuple || otherItemEvaluators || !booleanTail) {
		p.skipped = true
		return
	}
	add := `,"items":{}`
	if hasTail && !allow {
		prefix, _ := node["prefixItems"].([]any)
		limit := strconv.Itoa(len(prefix))
		if obj.maxItemsEnd == 0 {
			add += `,"maxItems":` + limit
		} else {
			number, ok := node["maxItems"].(json.Number)
			if !ok {
				p.skipped = true
				return
			}
			maximum, err := number.Float64()
			if err != nil {
				p.skipped = true
				return
			}
			if maximum > float64(len(prefix)) {
				end := obj.maxItemsEnd
				p.edits = append(p.edits, geminiSchemaEdit{end - len(number), end, limit})
			}
		}
	}
	p.edits = append(p.edits, geminiSchemaEdit{obj.closeBrace, obj.closeBrace, add})
}

func schemaTypeIncludesArray(t any) bool {
	switch value := t.(type) {
	case string:
		return value == "array"
	case []any:
		for _, member := range value {
			if member == "array" {
				return true
			}
		}
	}
	return false
}
