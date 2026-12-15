package proxy

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/sozercan/vekil/models"
)

const optionalPropertySchema = `{"type":"object","properties":{"met":{"type":"boolean"},"impossible":{"type":"boolean"}},"required":["met"],"additionalProperties":false}`

func TestTranslateChatRequestToResponsesResponseFormatStrictDefaults(t *testing.T) {
	tests := []struct {
		name        string
		strictField string
		wantStrict  bool
	}{
		{name: "omitted", wantStrict: false},
		{name: "null", strictField: `,"strict":null`, wantStrict: false},
		{name: "true", strictField: `,"strict":true`, wantStrict: true},
		{name: "false", strictField: `,"strict":false`, wantStrict: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := []byte(fmt.Sprintf(`{
				"model":"gpt-public",
				"messages":[{"role":"user","content":"return json"}],
				"response_format":{"type":"json_schema","json_schema":{"name":"result","schema":%s%s}}
			}`, optionalPropertySchema, tt.strictField))

			requireResponsesFormatStrict(t, body, tt.wantStrict)
		})
	}
}

func TestTranslateChatRequestToResponsesTranslatedResponseFormatsDefaultNonStrict(t *testing.T) {
	tests := []struct {
		name string
		body func(t *testing.T) []byte
	}{
		{
			name: "Anthropic output_config",
			body: func(t *testing.T) []byte {
				t.Helper()
				maxTokens := 64
				request, err := TranslateAnthropicToOpenAI(&models.AnthropicRequest{
					Model:        "claude-sonnet-4-5",
					MaxTokens:    &maxTokens,
					OutputConfig: &models.AnthropicOutputConfig{Format: json.RawMessage(`{"type":"json_schema","schema":` + optionalPropertySchema + `}`)},
					Messages: []models.AnthropicMessage{{
						Role:    "user",
						Content: json.RawMessage(`"return json"`),
					}},
				})
				if err != nil {
					t.Fatalf("TranslateAnthropicToOpenAI() error = %v", err)
				}
				return marshalCanonicalChatRequest(t, request)
			},
		},
		{
			name: "Gemini responseSchema",
			body: func(t *testing.T) []byte {
				t.Helper()
				prompt := "return json"
				request, err := TranslateGeminiToOpenAI(&models.GeminiGenerateContentRequest{
					Contents: []models.GeminiContent{{
						Role:  "user",
						Parts: []models.GeminiPart{{Text: &prompt}},
					}},
					GenerationConfig: &models.GeminiGenerationConfig{
						ResponseMimeType: "application/json",
						ResponseSchema:   json.RawMessage(`{"type":"OBJECT","properties":{"met":{"type":"BOOLEAN"},"impossible":{"type":"BOOLEAN"}},"required":["met"]}`),
					},
				}, "gemini-2.5-pro", false)
				if err != nil {
					t.Fatalf("TranslateGeminiToOpenAI() error = %v", err)
				}
				return marshalCanonicalChatRequest(t, request)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			requireResponsesFormatStrict(t, tt.body(t), false)
		})
	}
}

func marshalCanonicalChatRequest(t *testing.T, request *models.OpenAIRequest) []byte {
	t.Helper()
	var format struct {
		Type       string                     `json:"type"`
		JSONSchema map[string]json.RawMessage `json:"json_schema"`
	}
	if err := json.Unmarshal(request.ResponseFormat, &format); err != nil || format.Type != "json_schema" {
		t.Fatalf("canonical Chat response_format = %s, want json_schema", request.ResponseFormat)
	}
	if _, ok := format.JSONSchema["strict"]; ok {
		t.Fatalf("canonical Chat json_schema = %s, want strict omitted", request.ResponseFormat)
	}
	body, err := json.Marshal(request)
	if err != nil {
		t.Fatalf("marshal canonical Chat request: %v", err)
	}
	return body
}

func requireResponsesFormatStrict(t *testing.T, body []byte, want bool) {
	t.Helper()
	plan, err := translateChatRequestToResponses(body, responsesChatRequestOptions{UpstreamModel: "gpt-upstream"})
	if err != nil {
		t.Fatalf("translateChatRequestToResponses() error = %v", err)
	}

	var request struct {
		Text struct {
			Format map[string]json.RawMessage `json:"format"`
		} `json:"text"`
	}
	if err := json.Unmarshal(plan.Body, &request); err != nil {
		t.Fatalf("decode Responses request: %v", err)
	}
	rawStrict, ok := request.Text.Format["strict"]
	if !ok {
		t.Fatalf("Responses text.format = %v, want explicit strict boolean", request.Text.Format)
	}
	var got bool
	if err := json.Unmarshal(rawStrict, &got); err != nil {
		t.Fatalf("Responses text.format.strict = %s, want boolean", rawStrict)
	}
	if got != want {
		t.Fatalf("Responses text.format.strict = %v, want %v", got, want)
	}
}
