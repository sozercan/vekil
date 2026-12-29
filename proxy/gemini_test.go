package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sozercan/vekil/auth"
	"github.com/sozercan/vekil/logger"
	"github.com/sozercan/vekil/models"
)

func TestTranslateGeminiToOpenAI(t *testing.T) {
	t.Run("omitted content role defaults to user", func(t *testing.T) {
		req := &models.GeminiGenerateContentRequest{
			Contents: []models.GeminiContent{{
				Parts: []models.GeminiPart{{Text: stringPtr("Hello")}},
			}},
		}

		got, err := TranslateGeminiToOpenAI(req, "gemini-2.5-pro", false)
		if err != nil {
			t.Fatalf("TranslateGeminiToOpenAI() error = %v", err)
		}
		if len(got.Messages) != 1 {
			t.Fatalf("len(Messages) = %d, want 1", len(got.Messages))
		}
		if got.Messages[0].Role != "user" {
			t.Fatalf("Messages[0].Role = %q, want user", got.Messages[0].Role)
		}

		var text string
		if err := json.Unmarshal(got.Messages[0].Content, &text); err != nil {
			t.Fatalf("unmarshal user content: %v", err)
		}
		if text != "Hello" {
			t.Fatalf("Messages[0].Content = %q, want Hello", text)
		}
	})

	t.Run("system text and user text", func(t *testing.T) {
		req := &models.GeminiGenerateContentRequest{
			Model: "models/gemini-2.5-pro",
			SystemInstruction: &models.GeminiContent{
				Parts: []models.GeminiPart{
					{Text: stringPtr("Be concise")},
					{Text: stringPtr("Return JSON")},
				},
			},
			Contents: []models.GeminiContent{{
				Role: "user",
				Parts: []models.GeminiPart{
					{Text: stringPtr("Hello")},
				},
			}},
			GenerationConfig: &models.GeminiGenerationConfig{
				Temperature:      floatPtr(0.2),
				TopP:             floatPtr(0.8),
				MaxOutputTokens:  intPtr(256),
				ResponseMimeType: "application/json",
			},
		}

		got, err := TranslateGeminiToOpenAI(req, "models/gemini-2.5-pro", false)
		if err != nil {
			t.Fatalf("TranslateGeminiToOpenAI() error = %v", err)
		}

		if got.Model != "gemini-2.5-pro" {
			t.Fatalf("Model = %q, want %q", got.Model, "gemini-2.5-pro")
		}
		if len(got.Messages) != 2 {
			t.Fatalf("len(Messages) = %d, want 2", len(got.Messages))
		}

		var systemText string
		if err := json.Unmarshal(got.Messages[0].Content, &systemText); err != nil {
			t.Fatalf("unmarshal system content: %v", err)
		}
		if systemText != "Be concise\nReturn JSON" {
			t.Errorf("system content = %q, want %q", systemText, "Be concise\nReturn JSON")
		}

		var userText string
		if err := json.Unmarshal(got.Messages[1].Content, &userText); err != nil {
			t.Fatalf("unmarshal user content: %v", err)
		}
		if userText != "Hello" {
			t.Errorf("user content = %q, want %q", userText, "Hello")
		}

		if got.MaxTokens == nil || *got.MaxTokens != 256 {
			t.Errorf("MaxTokens = %v, want 256", got.MaxTokens)
		}
		if got.Stream != nil {
			t.Errorf("Stream = %v, want nil", got.Stream)
		}

		var responseFormat map[string]interface{}
		if err := json.Unmarshal(got.ResponseFormat, &responseFormat); err != nil {
			t.Fatalf("unmarshal response_format: %v", err)
		}
		if responseFormat["type"] != "json_object" {
			t.Errorf("response_format.type = %v, want json_object", responseFormat["type"])
		}
	})

	t.Run("function call history matches earliest unmatched call", func(t *testing.T) {
		req := &models.GeminiGenerateContentRequest{
			Contents: []models.GeminiContent{
				{
					Role: "model",
					Parts: []models.GeminiPart{
						{FunctionCall: &models.GeminiFunctionCall{Name: "search", Args: json.RawMessage(`{"q":"first"}`)}},
					},
				},
				{
					Role: "model",
					Parts: []models.GeminiPart{
						{FunctionCall: &models.GeminiFunctionCall{Name: "search", Args: json.RawMessage(`{"q":"second"}`)}},
					},
				},
				{
					Role: "user",
					Parts: []models.GeminiPart{
						{FunctionResponse: &models.GeminiFunctionResponse{Name: "search", Response: json.RawMessage(`{"ok":1}`)}},
					},
				},
				{
					Role: "user",
					Parts: []models.GeminiPart{
						{FunctionResponse: &models.GeminiFunctionResponse{Name: "search", Response: json.RawMessage(`{"ok":2}`)}},
					},
				},
			},
		}

		got, err := TranslateGeminiToOpenAI(req, "gemini-2.5-pro", false)
		if err != nil {
			t.Fatalf("TranslateGeminiToOpenAI() error = %v", err)
		}

		if len(got.Messages) != 4 {
			t.Fatalf("len(Messages) = %d, want 4", len(got.Messages))
		}
		if got.Messages[0].ToolCalls[0].ID != "gemini-fc-0-0" {
			t.Errorf("first tool call ID = %q, want %q", got.Messages[0].ToolCalls[0].ID, "gemini-fc-0-0")
		}
		if got.Messages[1].ToolCalls[0].ID != "gemini-fc-1-0" {
			t.Errorf("second tool call ID = %q, want %q", got.Messages[1].ToolCalls[0].ID, "gemini-fc-1-0")
		}
		if got.Messages[2].ToolCallID != "gemini-fc-0-0" {
			t.Errorf("first tool response ToolCallID = %q, want %q", got.Messages[2].ToolCallID, "gemini-fc-0-0")
		}
		if got.Messages[3].ToolCallID != "gemini-fc-1-0" {
			t.Errorf("second tool response ToolCallID = %q, want %q", got.Messages[3].ToolCallID, "gemini-fc-1-0")
		}
	})

	t.Run("function response IDs match explicit Gemini call IDs", func(t *testing.T) {
		req := &models.GeminiGenerateContentRequest{
			Contents: []models.GeminiContent{
				{
					Role: "model",
					Parts: []models.GeminiPart{
						{FunctionCall: &models.GeminiFunctionCall{ID: "call-first", Name: "search", Args: json.RawMessage(`{"q":"first"}`)}},
					},
				},
				{
					Role: "model",
					Parts: []models.GeminiPart{
						{FunctionCall: &models.GeminiFunctionCall{ID: "call-second", Name: "search", Args: json.RawMessage(`{"q":"second"}`)}},
					},
				},
				{
					Role: "user",
					Parts: []models.GeminiPart{
						{FunctionResponse: &models.GeminiFunctionResponse{ID: "call-second", Name: "search", Response: json.RawMessage(`{"ok":2}`)}},
					},
				},
				{
					Role: "user",
					Parts: []models.GeminiPart{
						{FunctionResponse: &models.GeminiFunctionResponse{ID: "call-first", Name: "search", Response: json.RawMessage(`{"ok":1}`)}},
					},
				},
			},
		}

		got, err := TranslateGeminiToOpenAI(req, "gemini-2.5-pro", false)
		if err != nil {
			t.Fatalf("TranslateGeminiToOpenAI() error = %v", err)
		}

		if len(got.Messages) != 4 {
			t.Fatalf("len(Messages) = %d, want 4", len(got.Messages))
		}
		if got.Messages[0].ToolCalls[0].ID != "call-first" {
			t.Errorf("first tool call ID = %q, want %q", got.Messages[0].ToolCalls[0].ID, "call-first")
		}
		if got.Messages[1].ToolCalls[0].ID != "call-second" {
			t.Errorf("second tool call ID = %q, want %q", got.Messages[1].ToolCalls[0].ID, "call-second")
		}
		if got.Messages[2].ToolCallID != "call-second" {
			t.Errorf("first tool response ToolCallID = %q, want %q", got.Messages[2].ToolCallID, "call-second")
		}
		if got.Messages[3].ToolCallID != "call-first" {
			t.Errorf("second tool response ToolCallID = %q, want %q", got.Messages[3].ToolCallID, "call-first")
		}
	})

	t.Run("model role function response becomes tool message", func(t *testing.T) {
		req := &models.GeminiGenerateContentRequest{
			Contents: []models.GeminiContent{
				{Role: "user", Parts: []models.GeminiPart{{Text: stringPtr("Read word.txt")}}},
				{
					Role: "model",
					Parts: []models.GeminiPart{
						{FunctionCall: &models.GeminiFunctionCall{ID: "call-read", Name: "read_file", Args: json.RawMessage(`{"path":"word.txt"}`)}, ThoughtSignature: "sig"},
					},
				},
				{
					Role: "model",
					Parts: []models.GeminiPart{
						{FunctionResponse: &models.GeminiFunctionResponse{ID: "call-read", Name: "read_file", Response: json.RawMessage(`{"output":"hello"}`)}},
					},
				},
			},
		}

		got, err := TranslateGeminiToOpenAI(req, "gemini-2.5-pro", false)
		if err != nil {
			t.Fatalf("TranslateGeminiToOpenAI() error = %v", err)
		}

		if len(got.Messages) != 3 {
			t.Fatalf("len(Messages) = %d, want 3", len(got.Messages))
		}
		if got.Messages[1].Role != "assistant" || len(got.Messages[1].ToolCalls) != 1 || got.Messages[1].ToolCalls[0].ID != "call-read" {
			t.Fatalf("Messages[1] = %#v, want assistant tool call call-read", got.Messages[1])
		}
		if got.Messages[2].Role != "tool" || got.Messages[2].ToolCallID != "call-read" {
			t.Fatalf("Messages[2] = %#v, want tool result for call-read", got.Messages[2])
		}
		var result string
		if err := json.Unmarshal(got.Messages[2].Content, &result); err != nil {
			t.Fatalf("decode tool result: %v", err)
		}
		if result != `{"output":"hello"}` {
			t.Errorf("tool result = %q, want %q", result, `{"output":"hello"}`)
		}
	})

	t.Run("model role calls and responses in one content keep order", func(t *testing.T) {
		req := &models.GeminiGenerateContentRequest{
			Contents: []models.GeminiContent{
				{Role: "user", Parts: []models.GeminiPart{{Text: stringPtr("Search twice")}}},
				{
					Role: "model",
					Parts: []models.GeminiPart{
						{Text: stringPtr("Searching.")},
						{FunctionCall: &models.GeminiFunctionCall{Name: "search", Args: json.RawMessage(`{"q":"a"}`)}},
						{FunctionCall: &models.GeminiFunctionCall{Name: "search", Args: json.RawMessage(`{"q":"b"}`)}},
						{FunctionResponse: &models.GeminiFunctionResponse{Name: "search", Response: json.RawMessage(`{"ok":1}`)}},
						{FunctionResponse: &models.GeminiFunctionResponse{Name: "search", Response: json.RawMessage(`{"ok":2}`)}},
						{Text: stringPtr("Both done.")},
					},
				},
			},
		}

		got, err := TranslateGeminiToOpenAI(req, "gemini-2.5-pro", false)
		if err != nil {
			t.Fatalf("TranslateGeminiToOpenAI() error = %v", err)
		}

		wantRoles := []string{"user", "assistant", "tool", "tool", "assistant"}
		if len(got.Messages) != len(wantRoles) {
			t.Fatalf("len(Messages) = %d, want %d: %#v", len(got.Messages), len(wantRoles), got.Messages)
		}
		for i, role := range wantRoles {
			if got.Messages[i].Role != role {
				t.Fatalf("Messages[%d].Role = %q, want %q", i, got.Messages[i].Role, role)
			}
		}
		calls := got.Messages[1].ToolCalls
		if len(calls) != 2 {
			t.Fatalf("len(ToolCalls) = %d, want 2", len(calls))
		}
		if got.Messages[2].ToolCallID != calls[0].ID || got.Messages[3].ToolCallID != calls[1].ID {
			t.Errorf("tool result IDs = %q, %q, want %q, %q", got.Messages[2].ToolCallID, got.Messages[3].ToolCallID, calls[0].ID, calls[1].ID)
		}
		if string(got.Messages[1].Content) != `"Searching."` || string(got.Messages[4].Content) != `"Both done."` {
			t.Errorf("assistant contents = %s, %s", got.Messages[1].Content, got.Messages[4].Content)
		}
	})

	t.Run("text interleaved with parallel tool results follows the results", func(t *testing.T) {
		searchCalls := []models.GeminiPart{
			{FunctionCall: &models.GeminiFunctionCall{Name: "search", Args: json.RawMessage(`{"q":"a"}`)}},
			{FunctionCall: &models.GeminiFunctionCall{Name: "search", Args: json.RawMessage(`{"q":"b"}`)}},
		}
		interleavedResults := []models.GeminiPart{
			{FunctionResponse: &models.GeminiFunctionResponse{Name: "search", Response: json.RawMessage(`{"ok":1}`)}},
			{Text: stringPtr("Halfway.")},
			{FunctionResponse: &models.GeminiFunctionResponse{Name: "search", Response: json.RawMessage(`{"ok":2}`)}},
		}

		tests := []struct {
			name      string
			contents  []models.GeminiContent
			wantRoles []string
			textIdx   int
		}{
			{
				name: "model role",
				contents: []models.GeminiContent{
					{Role: "user", Parts: []models.GeminiPart{{Text: stringPtr("Search twice")}}},
					{Role: "model", Parts: append(append([]models.GeminiPart{}, searchCalls...), interleavedResults...)},
				},
				wantRoles: []string{"user", "assistant", "tool", "tool", "assistant"},
				textIdx:   4,
			},
			{
				name: "user role",
				contents: []models.GeminiContent{
					{Role: "user", Parts: []models.GeminiPart{{Text: stringPtr("Search twice")}}},
					{Role: "model", Parts: searchCalls},
					{Role: "user", Parts: interleavedResults},
				},
				wantRoles: []string{"user", "assistant", "tool", "tool", "user"},
				textIdx:   4,
			},
			{
				name: "results split across contents",
				contents: []models.GeminiContent{
					{Role: "user", Parts: []models.GeminiPart{{Text: stringPtr("Search twice")}}},
					{Role: "model", Parts: append(append([]models.GeminiPart{}, searchCalls...), interleavedResults[:2]...)},
					{Role: "user", Parts: interleavedResults[2:]},
				},
				wantRoles: []string{"user", "assistant", "tool", "tool", "assistant"},
				textIdx:   4,
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				got, err := TranslateGeminiToOpenAI(&models.GeminiGenerateContentRequest{Contents: tt.contents}, "gemini-2.5-pro", false)
				if err != nil {
					t.Fatalf("TranslateGeminiToOpenAI() error = %v", err)
				}

				if len(got.Messages) != len(tt.wantRoles) {
					t.Fatalf("len(Messages) = %d, want %d: %#v", len(got.Messages), len(tt.wantRoles), got.Messages)
				}
				for i, role := range tt.wantRoles {
					if got.Messages[i].Role != role {
						t.Fatalf("Messages[%d].Role = %q, want %q", i, got.Messages[i].Role, role)
					}
				}
				calls := got.Messages[1].ToolCalls
				if len(calls) != 2 {
					t.Fatalf("len(ToolCalls) = %d, want 2", len(calls))
				}
				if got.Messages[2].ToolCallID != calls[0].ID || got.Messages[3].ToolCallID != calls[1].ID {
					t.Errorf("tool result IDs = %q, %q, want %q, %q", got.Messages[2].ToolCallID, got.Messages[3].ToolCallID, calls[0].ID, calls[1].ID)
				}
				if string(got.Messages[2].Content) != `"{\"ok\":1}"` || string(got.Messages[3].Content) != `"{\"ok\":2}"` {
					t.Errorf("tool results = %s, %s", got.Messages[2].Content, got.Messages[3].Content)
				}
				if string(got.Messages[tt.textIdx].Content) != `"Halfway."` {
					t.Errorf("Messages[%d].Content = %s, want \"Halfway.\"", tt.textIdx, got.Messages[tt.textIdx].Content)
				}
			})
		}
	})

	t.Run("tool results are not pulled across a later tool call", func(t *testing.T) {
		req := &models.GeminiGenerateContentRequest{
			Contents: []models.GeminiContent{
				{Role: "user", Parts: []models.GeminiPart{{Text: stringPtr("Go")}}},
				{Role: "model", Parts: []models.GeminiPart{{FunctionCall: &models.GeminiFunctionCall{ID: "x", Name: "search", Args: json.RawMessage(`{}`)}}}},
				{Role: "user", Parts: []models.GeminiPart{{FunctionResponse: &models.GeminiFunctionResponse{ID: "x", Name: "search", Response: json.RawMessage(`{"n":1}`)}}}},
				{Role: "model", Parts: []models.GeminiPart{{FunctionCall: &models.GeminiFunctionCall{ID: "x", Name: "search", Args: json.RawMessage(`{}`)}}}},
				{Role: "user", Parts: []models.GeminiPart{{FunctionResponse: &models.GeminiFunctionResponse{ID: "x", Name: "search", Response: json.RawMessage(`{"n":2}`)}}}},
			},
		}

		got, err := TranslateGeminiToOpenAI(req, "gemini-2.5-pro", false)
		if err != nil {
			t.Fatalf("TranslateGeminiToOpenAI() error = %v", err)
		}

		wantRoles := []string{"user", "assistant", "tool", "assistant", "tool"}
		if len(got.Messages) != len(wantRoles) {
			t.Fatalf("len(Messages) = %d, want %d: %#v", len(got.Messages), len(wantRoles), got.Messages)
		}
		for i, role := range wantRoles {
			if got.Messages[i].Role != role {
				t.Fatalf("Messages[%d].Role = %q, want %q", i, got.Messages[i].Role, role)
			}
		}
		if string(got.Messages[2].Content) != `"{\"n\":1}"` || string(got.Messages[4].Content) != `"{\"n\":2}"` {
			t.Errorf("tool results = %s, %s", got.Messages[2].Content, got.Messages[4].Content)
		}
	})

	t.Run("function response parts with text and inline images", func(t *testing.T) {
		body := `{
			"contents": [
				{"role": "user", "parts": [{"text": "Take screenshots"}]},
				{"role": "model", "parts": [
					{"function_call": {"id": "call-1", "name": "screenshot", "args": {"page": 1}}},
					{"function_call": {"id": "call-2", "name": "screenshot", "args": {"page": 2}}}
				]},
				{"role": "model", "parts": [
					{"function_response": {
						"id": "call-1",
						"name": "screenshot",
						"response": {"ok": true},
						"parts": [
							{"text": "captured page 1"},
							{"inline_data": {"mime_type": "image/png", "data": "AQID", "display_name": "page1.png"}}
						]
					}},
					{"function_response": {
						"id": "call-2",
						"name": "screenshot",
						"parts": [
							{"inlineData": {"mimeType": "image/jpeg", "data": "BAUG"}}
						]
					}}
				]}
			]
		}`

		req, err := decodeGeminiGenerateContentRequest([]byte(body))
		if err != nil {
			t.Fatalf("decodeGeminiGenerateContentRequest() error = %v", err)
		}

		got, err := TranslateGeminiToOpenAI(req, "gemini-2.5-pro", false)
		if err != nil {
			t.Fatalf("TranslateGeminiToOpenAI() error = %v", err)
		}

		wantRoles := []string{"user", "assistant", "tool", "tool", "user", "user"}
		if len(got.Messages) != len(wantRoles) {
			t.Fatalf("len(Messages) = %d, want %d: %#v", len(got.Messages), len(wantRoles), got.Messages)
		}
		for i, role := range wantRoles {
			if got.Messages[i].Role != role {
				t.Fatalf("Messages[%d].Role = %q, want %q", i, got.Messages[i].Role, role)
			}
		}

		if got.Messages[2].ToolCallID != "call-1" || got.Messages[3].ToolCallID != "call-2" {
			t.Fatalf("tool call IDs = %q, %q, want call-1, call-2", got.Messages[2].ToolCallID, got.Messages[3].ToolCallID)
		}

		var tool1, tool2 string
		if err := json.Unmarshal(got.Messages[2].Content, &tool1); err != nil {
			t.Fatalf("decode tool1: %v", err)
		}
		if err := json.Unmarshal(got.Messages[3].Content, &tool2); err != nil {
			t.Fatalf("decode tool2: %v", err)
		}
		if tool1 != "{\"ok\":true}\ncaptured page 1\n[Tool result 1 image 1]" {
			t.Errorf("tool1 = %q", tool1)
		}
		if tool2 != "[Tool result 2 image 1]" {
			t.Errorf("tool2 = %q", tool2)
		}

		var img1, img2 []models.OpenAIContentPart
		if err := json.Unmarshal(got.Messages[4].Content, &img1); err != nil {
			t.Fatalf("decode img1: %v", err)
		}
		if err := json.Unmarshal(got.Messages[5].Content, &img2); err != nil {
			t.Fatalf("decode img2: %v", err)
		}
		if len(img1) != 2 || img1[0].Type != "text" || !strings.Contains(derefString(img1[0].Text), "Tool result 1 image 1") || img1[1].Type != "image_url" || img1[1].ImageURL == nil || img1[1].ImageURL.URL != "data:image/png;base64,AQID" {
			t.Errorf("img1 = %#v", img1)
		}
		if len(img2) != 2 || img2[0].Type != "text" || !strings.Contains(derefString(img2[0].Text), "Tool result 2 image 1") || img2[1].Type != "image_url" || img2[1].ImageURL == nil || img2[1].ImageURL.URL != "data:image/jpeg;base64,BAUG" {
			t.Errorf("img2 = %#v", img2)
		}
	})

	t.Run("function response parts degrade non-image inlineData to text placeholders", func(t *testing.T) {
		body := `{
			"contents": [
				{"role": "user", "parts": [{"text": "Inspect the recording"}]},
				{"role": "model", "parts": [
					{"function_call": {"id": "call-1", "name": "read_file", "args": {"path": "clip.mp4"}}},
					{"function_call": {"id": "call-2", "name": "read_file", "args": {"path": "report.pdf"}}}
				]},
				{"role": "model", "parts": [
					{"function_response": {
						"id": "call-1",
						"name": "read_file",
						"response": {"ok": true},
						"parts": [
							{"inline_data": {"mime_type": "video/mp4", "data": "***not-base64***", "display_name": "clip.mp4"}},
							{"inline_data": {"mime_type": "image/png", "data": "AQID"}}
						]
					}},
					{"function_response": {
						"id": "call-2",
						"name": "read_file",
						"parts": [
							{"inlineData": {"mimeType": "application/pdf", "data": "JVBERi0="}}
						]
					}}
				]}
			]
		}`

		req, err := decodeGeminiGenerateContentRequest([]byte(body))
		if err != nil {
			t.Fatalf("decodeGeminiGenerateContentRequest() error = %v", err)
		}

		got, err := TranslateGeminiToOpenAI(req, "gemini-2.5-pro", false)
		if err != nil {
			t.Fatalf("TranslateGeminiToOpenAI() error = %v", err)
		}

		wantRoles := []string{"user", "assistant", "tool", "tool", "user"}
		if len(got.Messages) != len(wantRoles) {
			t.Fatalf("len(Messages) = %d, want %d: %#v", len(got.Messages), len(wantRoles), got.Messages)
		}
		for i, role := range wantRoles {
			if got.Messages[i].Role != role {
				t.Fatalf("Messages[%d].Role = %q, want %q", i, got.Messages[i].Role, role)
			}
		}

		var tool1, tool2 string
		if err := json.Unmarshal(got.Messages[2].Content, &tool1); err != nil {
			t.Fatalf("decode tool1: %v", err)
		}
		if err := json.Unmarshal(got.Messages[3].Content, &tool2); err != nil {
			t.Fatalf("decode tool2: %v", err)
		}
		wantTool1 := "{\"ok\":true}\n[omitted unsupported video/mp4 attachment \"clip.mp4\" from tool output]\n[Tool result 1 image 1]"
		if tool1 != wantTool1 {
			t.Errorf("tool1 = %q, want %q", tool1, wantTool1)
		}
		wantTool2 := "[omitted unsupported application/pdf attachment from tool output]"
		if tool2 != wantTool2 {
			t.Errorf("tool2 = %q, want %q", tool2, wantTool2)
		}

		var img1 []models.OpenAIContentPart
		if err := json.Unmarshal(got.Messages[4].Content, &img1); err != nil {
			t.Fatalf("decode img1: %v", err)
		}
		if len(img1) != 2 || img1[1].Type != "image_url" || img1[1].ImageURL == nil || img1[1].ImageURL.URL != "data:image/png;base64,AQID" {
			t.Errorf("img1 = %#v", img1)
		}
	})

	t.Run("function response parts fileData translates http image and degrades non-http or non-image", func(t *testing.T) {
		body := `{
			"generation_config": {"media_resolution": "MEDIA_RESOLUTION_HIGH"},
			"contents": [
				{"role": "user", "parts": [{"text": "Fetch artifacts"}]},
				{"role": "model", "parts": [
					{"function_call": {"id": "call-1", "name": "fetch", "args": {}}}
				]},
				{"role": "user", "parts": [
					{"function_response": {
						"id": "call-1",
						"name": "fetch",
						"parts": [
							{"file_data": {"mime_type": "image/png", "file_uri": "https://example.com/a.png", "display_name": "a.png"}},
							{"file_data": {"mime_type": "image/png", "file_uri": "gs://bucket/b.png", "displayName": "b.png"}},
							{"file_data": {"mime_type": "video/mp4", "file_uri": "https://example.com/c.mp4"}}
						]
					}}
				]}
			]
		}`

		req, err := decodeGeminiGenerateContentRequest([]byte(body))
		if err != nil {
			t.Fatalf("decodeGeminiGenerateContentRequest() error = %v", err)
		}

		got, err := TranslateGeminiToOpenAI(req, "gemini-2.5-pro", false)
		if err != nil {
			t.Fatalf("TranslateGeminiToOpenAI() error = %v", err)
		}

		wantRoles := []string{"user", "assistant", "tool", "user"}
		if len(got.Messages) != len(wantRoles) {
			t.Fatalf("len(Messages) = %d, want %d", len(got.Messages), len(wantRoles))
		}
		var toolText string
		if err := json.Unmarshal(got.Messages[2].Content, &toolText); err != nil {
			t.Fatalf("decode toolText: %v", err)
		}
		wantTool := "[Tool result 1 image 1]\n[omitted unsupported image/png file reference \"gs://bucket/b.png\" from tool output]\n[omitted unsupported video/mp4 file reference \"https://example.com/c.mp4\" from tool output]"
		if toolText != wantTool {
			t.Errorf("toolText = %q, want %q", toolText, wantTool)
		}

		var imgParts []models.OpenAIContentPart
		if err := json.Unmarshal(got.Messages[3].Content, &imgParts); err != nil {
			t.Fatalf("decode imgParts: %v", err)
		}
		if len(imgParts) != 2 || imgParts[1].ImageURL == nil || imgParts[1].ImageURL.URL != "https://example.com/a.png" || imgParts[1].ImageURL.Detail != "high" {
			t.Errorf("imgParts = %#v", imgParts)
		}
	})

	t.Run("top-level non-image inlineData, fileData, executableCode, codeExecutionResult, and ignored config fields", func(t *testing.T) {
		body := `{
			"safety_settings": [{"category": "HARM_CATEGORY_DANGEROUS_CONTENT", "threshold": "BLOCK_NONE"}],
			"generation_config": {
				"response_modalities": ["TEXT"],
				"response_logprobs": false,
				"media_resolution": "MEDIA_RESOLUTION_LOW"
			},
			"contents": [
				{"role": "user", "parts": [
					{"text": "Check these"},
					{"inline_data": {"mime_type": "audio/wav", "data": "***not-base64***", "display_name": "note.wav"}},
					{"file_data": {"mime_type": "image/jpeg", "file_uri": "https://example.com/photo.jpg"}},
					{"file_data": {"mime_type": "application/pdf", "file_uri": "gs://bucket/doc.pdf"}}
				]},
				{"role": "model", "parts": [
					{"text": "Running calculation:"},
					{"executable_code": {"language": "PYTHON", "code": "print(1+1)"}},
					{"code_execution_result": {"outcome": "OUTCOME_OK", "output": "2"}},
					{"text": "The answer is 2."}
				]}
			]
		}`

		req, err := decodeGeminiGenerateContentRequest([]byte(body))
		if err != nil {
			t.Fatalf("decodeGeminiGenerateContentRequest() error = %v", err)
		}

		got, err := TranslateGeminiToOpenAI(req, "gemini-2.5-pro", false)
		if err != nil {
			t.Fatalf("TranslateGeminiToOpenAI() error = %v", err)
		}

		if len(got.Messages) != 2 {
			t.Fatalf("len(Messages) = %d, want 2", len(got.Messages))
		}

		var userParts []models.OpenAIContentPart
		if err := json.Unmarshal(got.Messages[0].Content, &userParts); err != nil {
			t.Fatalf("decode userParts: %v", err)
		}
		if len(userParts) != 4 {
			t.Fatalf("len(userParts) = %d, want 4: %#v", len(userParts), userParts)
		}
		if gotText := derefString(userParts[0].Text); gotText != "Check these" {
			t.Errorf("userParts[0].Text = %q", gotText)
		}
		if gotText := derefString(userParts[1].Text); gotText != "[omitted unsupported audio/wav attachment \"note.wav\"]" {
			t.Errorf("userParts[1].Text = %q", gotText)
		}
		if userParts[2].Type != "image_url" || userParts[2].ImageURL == nil || userParts[2].ImageURL.URL != "https://example.com/photo.jpg" || userParts[2].ImageURL.Detail != "low" {
			t.Errorf("userParts[2] = %#v", userParts[2])
		}
		if gotText := derefString(userParts[3].Text); gotText != "[omitted unsupported application/pdf file reference \"gs://bucket/doc.pdf\"]" {
			t.Errorf("userParts[3].Text = %q", gotText)
		}

		var assistantText string
		if err := json.Unmarshal(got.Messages[1].Content, &assistantText); err != nil {
			t.Fatalf("decode assistantText: %v", err)
		}
		wantAssistant := "Running calculation:\n```python\nprint(1+1)\n```\n\n[code execution result (OUTCOME_OK)]\n2\nThe answer is 2."
		if assistantText != wantAssistant {
			t.Errorf("assistantText = %q, want %q", assistantText, wantAssistant)
		}
	})

	t.Run("thinkingConfig thinkingLevel maps to reasoning_effort", func(t *testing.T) {
		cases := []struct {
			level string
			want  string
		}{
			{level: "MINIMAL", want: "low"},
			{level: "LOW", want: "low"},
			{level: "MEDIUM", want: "medium"},
			{level: "HIGH", want: "high"},
			{level: "THINKING_LEVEL_UNSPECIFIED", want: ""},
		}
		for _, tc := range cases {
			req := &models.GeminiGenerateContentRequest{
				Contents: []models.GeminiContent{{Role: "user", Parts: []models.GeminiPart{{Text: stringPtr("hi")}}}},
				GenerationConfig: &models.GeminiGenerationConfig{
					ThinkingConfig: json.RawMessage(fmt.Sprintf(`{"thinkingLevel":%q}`, tc.level)),
				},
			}
			got, err := TranslateGeminiToOpenAI(req, "gemini-2.5-pro", false)
			if err != nil {
				t.Fatalf("level %q: TranslateGeminiToOpenAI() error = %v", tc.level, err)
			}
			if got.ReasoningEffort != tc.want {
				t.Errorf("level %q: ReasoningEffort = %q, want %q", tc.level, got.ReasoningEffort, tc.want)
			}
		}
	})

	t.Run("function response images stay after grouped tool results when text is interleaved", func(t *testing.T) {
		req := &models.GeminiGenerateContentRequest{
			Contents: []models.GeminiContent{
				{Role: "user", Parts: []models.GeminiPart{{Text: stringPtr("Go")}}},
				{
					Role: "model",
					Parts: []models.GeminiPart{
						{FunctionCall: &models.GeminiFunctionCall{ID: "c1", Name: "snap", Args: json.RawMessage(`{}`)}},
						{FunctionCall: &models.GeminiFunctionCall{ID: "c2", Name: "snap", Args: json.RawMessage(`{}`)}},
					},
				},
				{
					Role: "user",
					Parts: []models.GeminiPart{
						{FunctionResponse: &models.GeminiFunctionResponse{
							ID:       "c1",
							Name:     "snap",
							Response: json.RawMessage(`{"ok":1}`),
							Parts:    []models.GeminiFunctionResponsePart{{InlineData: json.RawMessage(`{"mimeType":"image/png","data":"AQID"}`)}},
						}},
						{Text: stringPtr("Middle note")},
						{FunctionResponse: &models.GeminiFunctionResponse{
							ID:       "c2",
							Name:     "snap",
							Response: json.RawMessage(`{"ok":2}`),
							Parts:    []models.GeminiFunctionResponsePart{{InlineData: json.RawMessage(`{"mimeType":"image/png","data":"BAUG"}`)}},
						}},
					},
				},
			},
		}

		got, err := TranslateGeminiToOpenAI(req, "gemini-2.5-pro", false)
		if err != nil {
			t.Fatalf("TranslateGeminiToOpenAI() error = %v", err)
		}

		wantRoles := []string{"user", "assistant", "tool", "tool", "user", "user", "user"}
		if len(got.Messages) != len(wantRoles) {
			t.Fatalf("len(Messages) = %d, want %d: %#v", len(got.Messages), len(wantRoles), got.Messages)
		}
		for i, role := range wantRoles {
			if got.Messages[i].Role != role {
				t.Fatalf("Messages[%d].Role = %q, want %q", i, got.Messages[i].Role, role)
			}
		}
		if got.Messages[2].ToolCallID != "c1" || got.Messages[3].ToolCallID != "c2" {
			t.Fatalf("tool call IDs = %q, %q, want c1, c2", got.Messages[2].ToolCallID, got.Messages[3].ToolCallID)
		}
		if err := validateCompleteImageToolHistory(got.Messages); err != nil {
			t.Fatalf("validateCompleteImageToolHistory() error = %v", err)
		}
	})

	t.Run("user inline image becomes multimodal content array", func(t *testing.T) {
		req := &models.GeminiGenerateContentRequest{
			Contents: []models.GeminiContent{{
				Role: "user",
				Parts: []models.GeminiPart{
					{Text: stringPtr("Describe ")},
					{InlineData: json.RawMessage(`{"mimeType":"image/png","data":"AQID"}`)},
					{Text: stringPtr("in one sentence.")},
				},
			}},
		}

		got, err := TranslateGeminiToOpenAI(req, "gemini-2.5-pro", false)
		if err != nil {
			t.Fatalf("TranslateGeminiToOpenAI() error = %v", err)
		}

		if len(got.Messages) != 1 {
			t.Fatalf("len(Messages) = %d, want 1", len(got.Messages))
		}

		var parts []models.OpenAIContentPart
		if err := json.Unmarshal(got.Messages[0].Content, &parts); err != nil {
			t.Fatalf("unmarshal multimodal content: %v", err)
		}

		if len(parts) != 3 {
			t.Fatalf("len(parts) = %d, want 3", len(parts))
		}
		if parts[0].Type != "text" || parts[0].Text == nil || *parts[0].Text != "Describe " {
			t.Errorf("parts[0] = %#v, want text part", parts[0])
		}
		if parts[1].Type != "image_url" || parts[1].ImageURL == nil {
			t.Fatalf("parts[1] = %#v, want image_url part", parts[1])
		}
		if parts[1].ImageURL.URL != "data:image/png;base64,AQID" {
			t.Errorf("parts[1].ImageURL.URL = %q, want data URL", parts[1].ImageURL.URL)
		}
		if parts[2].Type != "text" || parts[2].Text == nil || *parts[2].Text != "in one sentence." {
			t.Errorf("parts[2] = %#v, want trailing text part", parts[2])
		}
	})

	t.Run("tools, tool choice, structured output, and streaming", func(t *testing.T) {
		req := &models.GeminiGenerateContentRequest{
			Contents: []models.GeminiContent{{
				Role: "user",
				Parts: []models.GeminiPart{
					{Text: stringPtr("Use the tool")},
				},
			}},
			Tools: []models.GeminiTool{{
				FunctionDeclarations: []models.GeminiFunctionDeclaration{{
					Name:        "lookup_weather",
					Description: "Looks up weather",
					Parameters:  json.RawMessage(`{"type":"object","properties":{"city":{"type":"string"}}}`),
				}},
			}},
			ToolConfig: &models.GeminiToolConfig{
				FunctionCallingConfig: &models.GeminiFunctionCallingConfig{
					Mode:                 "ANY",
					AllowedFunctionNames: []string{"lookup_weather"},
				},
			},
			GenerationConfig: &models.GeminiGenerationConfig{
				ResponseMimeType: "application/json",
				ResponseSchema:   json.RawMessage(`{"type":"object","properties":{"answer":{"type":"string"}}}`),
			},
		}

		got, err := TranslateGeminiToOpenAI(req, "gemini-2.5-pro", true)
		if err != nil {
			t.Fatalf("TranslateGeminiToOpenAI() error = %v", err)
		}

		if got.Stream == nil || !*got.Stream {
			t.Fatalf("Stream = %v, want true", got.Stream)
		}
		if got.StreamOptions == nil || !got.StreamOptions.IncludeUsage {
			t.Fatalf("StreamOptions = %#v, want include_usage", got.StreamOptions)
		}
		if len(got.Tools) != 1 {
			t.Fatalf("len(Tools) = %d, want 1", len(got.Tools))
		}
		if got.ParallelToolCalls == nil || !*got.ParallelToolCalls {
			t.Fatalf("ParallelToolCalls = %v, want true", got.ParallelToolCalls)
		}

		var toolChoice map[string]interface{}
		if err := json.Unmarshal(got.ToolChoice, &toolChoice); err != nil {
			t.Fatalf("unmarshal tool_choice: %v", err)
		}
		if toolChoice["type"] != "function" {
			t.Errorf("tool_choice.type = %v, want function", toolChoice["type"])
		}

		var responseFormat map[string]interface{}
		if err := json.Unmarshal(got.ResponseFormat, &responseFormat); err != nil {
			t.Fatalf("unmarshal response_format: %v", err)
		}
		if responseFormat["type"] != "json_schema" {
			t.Errorf("response_format.type = %v, want json_schema", responseFormat["type"])
		}
	})

	t.Run("tools accept parametersJsonSchema", func(t *testing.T) {
		req := &models.GeminiGenerateContentRequest{
			Contents: []models.GeminiContent{{
				Role: "user",
				Parts: []models.GeminiPart{
					{Text: stringPtr("Use the tool")},
				},
			}},
			Tools: []models.GeminiTool{{
				FunctionDeclarations: []models.GeminiFunctionDeclaration{{
					Name: "lookup_weather",
					ParametersJSONSchema: json.RawMessage(`{
						"type":"object",
						"properties":{"city":{"type":"string"}},
						"required":["city"]
					}`),
				}},
			}},
		}

		got, err := TranslateGeminiToOpenAI(req, "gemini-2.5-pro", false)
		if err != nil {
			t.Fatalf("TranslateGeminiToOpenAI() error = %v", err)
		}

		if len(got.Tools) != 1 {
			t.Fatalf("len(Tools) = %d, want 1", len(got.Tools))
		}

		var parameters map[string]interface{}
		if err := json.Unmarshal(got.Tools[0].Function.Parameters, &parameters); err != nil {
			t.Fatalf("unmarshal tool parameters: %v", err)
		}
		if parameters["type"] != "object" {
			t.Fatalf("tool parameters type = %v, want object", parameters["type"])
		}
		properties, ok := parameters["properties"].(map[string]interface{})
		if !ok {
			t.Fatalf("tool parameters properties = %#v, want object", parameters["properties"])
		}
		if _, ok := properties["city"]; !ok {
			t.Fatalf("tool parameters properties = %#v, want city property", properties)
		}
	})

	t.Run("tool parameters convert Gemini schema types to JSON schema", func(t *testing.T) {
		req := &models.GeminiGenerateContentRequest{
			Contents: []models.GeminiContent{{Role: "user", Parts: []models.GeminiPart{{Text: stringPtr("Use the tool")}}}},
			Tools: []models.GeminiTool{{
				FunctionDeclarations: []models.GeminiFunctionDeclaration{
					{
						Name: "read_file",
						Parameters: json.RawMessage(`{
							"type":"OBJECT",
							"properties":{
								"type":{"type":"STRING","enum":["OBJECT","file"]},
								"Lines":{"type":"ARRAY","items":{"type":"INTEGER"},"minItems":"1","maxItems":"12"},
								"Name":{"type":"STRING","minLength":"1","maxLength":"not-a-number"},
								"Mode":{"anyOf":[{"type":"BOOLEAN"},{"type":["NUMBER","NULL"]}]}
							},
							"required":["type"]
						}`),
					},
					{
						Name:                 "verbatim",
						ParametersJSONSchema: json.RawMessage(`{"type":"object","properties":{"x":{"type":"STRING"}}}`),
					},
				},
			}},
		}

		got, err := TranslateGeminiToOpenAI(req, "gemini-2.5-pro", false)
		if err != nil {
			t.Fatalf("TranslateGeminiToOpenAI() error = %v", err)
		}
		if len(got.Tools) != 2 {
			t.Fatalf("len(Tools) = %d, want 2", len(got.Tools))
		}
		wantConverted := `{"properties":{"Lines":{"items":{"type":"integer"},"maxItems":12,"minItems":1,"type":"array"},"Mode":{"anyOf":[{"type":"boolean"},{"type":["number","null"]}]},"Name":{"maxLength":"not-a-number","minLength":1,"type":"string"},"type":{"enum":["OBJECT","file"],"type":"string"}},"required":["type"],"type":"object"}`
		if gotParams := string(got.Tools[0].Function.Parameters); gotParams != wantConverted {
			t.Fatalf("converted parameters = %s, want %s", gotParams, wantConverted)
		}
		wantVerbatim := `{"properties":{"x":{"type":"STRING"}},"type":"object"}`
		if gotParams := string(got.Tools[1].Function.Parameters); gotParams != wantVerbatim {
			t.Fatalf("parametersJsonSchema = %s, want unchanged %s", gotParams, wantVerbatim)
		}
	})

	t.Run("tool parameters translate Gemini nullable to JSON schema", func(t *testing.T) {
		req := &models.GeminiGenerateContentRequest{
			Contents: []models.GeminiContent{{Role: "user", Parts: []models.GeminiPart{{Text: stringPtr("Use the tool")}}}},
			Tools: []models.GeminiTool{{
				FunctionDeclarations: []models.GeminiFunctionDeclaration{{
					Name: "lookup",
					Parameters: json.RawMessage(`{
						"type":"OBJECT",
						"properties":{
							"Note":{"type":"STRING","nullable":true},
							"Mode":{"type":"STRING","enum":["fast","slow"],"nullable":true},
							"Strict":{"type":"BOOLEAN","nullable":false},
							"Either":{"anyOf":[{"type":"STRING"},{"type":"INTEGER"}],"nullable":true},
							"Items":{"type":"ARRAY","items":{"type":"OBJECT","properties":{"Tag":{"type":"STRING","nullable":true}}}}
						}
					}`),
				}},
			}},
		}

		got, err := TranslateGeminiToOpenAI(req, "gemini-2.5-pro", false)
		if err != nil {
			t.Fatalf("TranslateGeminiToOpenAI() error = %v", err)
		}
		want := `{"properties":{"Either":{"anyOf":[{"type":"string"},{"type":"integer"},{"type":"null"}]},"Items":{"items":{"properties":{"Tag":{"type":["string","null"]}},"type":"object"},"type":"array"},"Mode":{"enum":["fast","slow",null],"type":["string","null"]},"Note":{"type":["string","null"]},"Strict":{"type":"boolean"}},"type":"object"}`
		if gotParams := string(got.Tools[0].Function.Parameters); gotParams != want {
			t.Fatalf("converted parameters = %s, want %s", gotParams, want)
		}
	})

	t.Run("allowed function names narrow the forwarded tool list", func(t *testing.T) {
		req := &models.GeminiGenerateContentRequest{
			Contents: []models.GeminiContent{{
				Role: "user",
				Parts: []models.GeminiPart{
					{Text: stringPtr("Use one of the allowed tools")},
				},
			}},
			Tools: []models.GeminiTool{{
				FunctionDeclarations: []models.GeminiFunctionDeclaration{
					{Name: "lookup_weather", Parameters: json.RawMessage(`{"type":"object"}`)},
					{Name: "lookup_time", Parameters: json.RawMessage(`{"type":"object"}`)},
					{Name: "delete_everything", Parameters: json.RawMessage(`{"type":"object"}`)},
				},
			}},
			ToolConfig: &models.GeminiToolConfig{
				FunctionCallingConfig: &models.GeminiFunctionCallingConfig{
					Mode:                 "ANY",
					AllowedFunctionNames: []string{"lookup_weather", "lookup_time"},
				},
			},
		}

		got, err := TranslateGeminiToOpenAI(req, "gemini-2.5-pro", false)
		if err != nil {
			t.Fatalf("TranslateGeminiToOpenAI() error = %v", err)
		}

		if len(got.Tools) != 2 {
			t.Fatalf("len(Tools) = %d, want 2", len(got.Tools))
		}
		if got.Tools[0].Function.Name != "lookup_weather" {
			t.Errorf("tools[0].function.name = %q, want lookup_weather", got.Tools[0].Function.Name)
		}
		if got.Tools[1].Function.Name != "lookup_time" {
			t.Errorf("tools[1].function.name = %q, want lookup_time", got.Tools[1].Function.Name)
		}

		var toolChoice string
		if err := json.Unmarshal(got.ToolChoice, &toolChoice); err != nil {
			t.Fatalf("unmarshal tool_choice: %v", err)
		}
		if toolChoice != "required" {
			t.Errorf("tool_choice = %q, want required", toolChoice)
		}
	})

	t.Run("auto mode keeps auto tool choice while filtering allowed tools", func(t *testing.T) {
		req := &models.GeminiGenerateContentRequest{
			Contents: []models.GeminiContent{{
				Role: "user",
				Parts: []models.GeminiPart{
					{Text: stringPtr("Pick automatically from the allowed tools")},
				},
			}},
			Tools: []models.GeminiTool{{
				FunctionDeclarations: []models.GeminiFunctionDeclaration{
					{Name: "lookup_weather", Parameters: json.RawMessage(`{"type":"object"}`)},
					{Name: "lookup_time", Parameters: json.RawMessage(`{"type":"object"}`)},
					{Name: "delete_everything", Parameters: json.RawMessage(`{"type":"object"}`)},
				},
			}},
			ToolConfig: &models.GeminiToolConfig{
				FunctionCallingConfig: &models.GeminiFunctionCallingConfig{
					Mode:                 "AUTO",
					AllowedFunctionNames: []string{"lookup_weather", "lookup_time"},
				},
			},
		}

		got, err := TranslateGeminiToOpenAI(req, "gemini-2.5-pro", false)
		if err != nil {
			t.Fatalf("TranslateGeminiToOpenAI() error = %v", err)
		}

		if len(got.Tools) != 2 {
			t.Fatalf("len(Tools) = %d, want 2", len(got.Tools))
		}
		if got.Tools[0].Function.Name != "lookup_weather" {
			t.Errorf("tools[0].function.name = %q, want lookup_weather", got.Tools[0].Function.Name)
		}
		if got.Tools[1].Function.Name != "lookup_time" {
			t.Errorf("tools[1].function.name = %q, want lookup_time", got.Tools[1].Function.Name)
		}

		var toolChoice string
		if err := json.Unmarshal(got.ToolChoice, &toolChoice); err != nil {
			t.Fatalf("unmarshal tool_choice: %v", err)
		}
		if toolChoice != "auto" {
			t.Errorf("tool_choice = %q, want auto", toolChoice)
		}
	})
}

func TestDecodeGeminiGenerateContentRequestSnakeCase(t *testing.T) {
	body := []byte(`{
		"model": "models/gemini-2.5-pro",
		"system_instruction": {
			"parts": [{"text":"Be terse"}]
		},
		"contents": [{
			"role": "user",
			"parts": [
				{"text":"Describe "},
				{"inline_data":{"mime_type":"image/png","data":"AQID"}}
			]
		}],
		"tools": [{
			"function_declarations": [{
				"name": "lookup_weather",
				"parameters": {"type":"object","properties":{"city":{"type":"string"}}}
			}]
		}],
		"tool_config": {
			"function_calling_config": {
				"mode": "ANY",
				"allowed_function_names": ["lookup_weather"]
			}
		},
		"generation_config": {
			"top_k": 64,
			"max_output_tokens": 64,
			"response_json_schema": {"type":"object","properties":{"answer":{"type":"string"}}},
			"thinking_config": {
				"include_thoughts": true,
				"thinking_budget": 8192,
				"thinking_level": "HIGH"
			},
			"presence_penalty": 0.1,
			"frequency_penalty": 0.2,
			"seed": 7
		}
	}`)

	req, err := decodeGeminiGenerateContentRequest(body)
	if err != nil {
		t.Fatalf("decodeGeminiGenerateContentRequest() error = %v", err)
	}
	if req.GenerationConfig == nil {
		t.Fatal("GenerationConfig = nil, want non-nil")
	}
	if req.GenerationConfig.TopK == nil || *req.GenerationConfig.TopK != 64 {
		t.Fatalf("TopK = %v, want 64", req.GenerationConfig.TopK)
	}

	var thinking struct {
		IncludeThoughts *bool   `json:"includeThoughts"`
		ThinkingBudget  *int    `json:"thinkingBudget"`
		ThinkingLevel   *string `json:"thinkingLevel"`
	}
	if err := json.Unmarshal(req.GenerationConfig.ThinkingConfig, &thinking); err != nil {
		t.Fatalf("unmarshal thinkingConfig: %v", err)
	}
	if thinking.IncludeThoughts == nil || !*thinking.IncludeThoughts {
		t.Fatalf("IncludeThoughts = %v, want true", thinking.IncludeThoughts)
	}
	if thinking.ThinkingBudget == nil || *thinking.ThinkingBudget != 8192 {
		t.Fatalf("ThinkingBudget = %v, want 8192", thinking.ThinkingBudget)
	}
	if thinking.ThinkingLevel == nil || *thinking.ThinkingLevel != "HIGH" {
		t.Fatalf("ThinkingLevel = %v, want HIGH", thinking.ThinkingLevel)
	}

	got, err := TranslateGeminiToOpenAI(req, "models/gemini-2.5-pro", false)
	if err != nil {
		t.Fatalf("TranslateGeminiToOpenAI() error = %v", err)
	}

	if len(got.Messages) != 2 {
		t.Fatalf("len(Messages) = %d, want 2", len(got.Messages))
	}

	var systemText string
	if err := json.Unmarshal(got.Messages[0].Content, &systemText); err != nil {
		t.Fatalf("unmarshal system content: %v", err)
	}
	if systemText != "Be terse" {
		t.Errorf("system content = %q, want %q", systemText, "Be terse")
	}

	var parts []models.OpenAIContentPart
	if err := json.Unmarshal(got.Messages[1].Content, &parts); err != nil {
		t.Fatalf("unmarshal user content: %v", err)
	}
	if len(parts) != 2 {
		t.Fatalf("len(parts) = %d, want 2", len(parts))
	}
	if parts[0].Type != "text" || parts[0].Text == nil || *parts[0].Text != "Describe " {
		t.Errorf("parts[0] = %#v, want text part", parts[0])
	}
	if parts[1].Type != "image_url" || parts[1].ImageURL == nil || parts[1].ImageURL.URL != "data:image/png;base64,AQID" {
		t.Errorf("parts[1] = %#v, want image_url data URL", parts[1])
	}

	if len(got.Tools) != 1 || got.Tools[0].Function.Name != "lookup_weather" {
		t.Fatalf("Tools = %#v, want lookup_weather", got.Tools)
	}
	if got.MaxTokens == nil || *got.MaxTokens != 64 {
		t.Errorf("MaxTokens = %v, want 64", got.MaxTokens)
	}
	if got.PresencePenalty == nil || *got.PresencePenalty != 0.1 {
		t.Errorf("PresencePenalty = %v, want 0.1", got.PresencePenalty)
	}
	if got.FrequencyPenalty == nil || *got.FrequencyPenalty != 0.2 {
		t.Errorf("FrequencyPenalty = %v, want 0.2", got.FrequencyPenalty)
	}
	if got.Seed == nil || *got.Seed != 7 {
		t.Errorf("Seed = %v, want 7", got.Seed)
	}

	var responseFormat map[string]interface{}
	if err := json.Unmarshal(got.ResponseFormat, &responseFormat); err != nil {
		t.Fatalf("unmarshal response_format: %v", err)
	}
	if responseFormat["type"] != "json_schema" {
		t.Errorf("response_format.type = %v, want json_schema", responseFormat["type"])
	}
}

func TestDecodeGeminiGenerateContentRequestEdgeCases(t *testing.T) {
	t.Run("duplicate canonical field via snake case alias is rejected", func(t *testing.T) {
		body := []byte(`{
			"contents": [{"role":"user","parts":[{"text":"Hi"}]}],
			"generationConfig": {"maxOutputTokens": 10},
			"generation_config": {"max_output_tokens": 10}
		}`)

		_, err := decodeGeminiGenerateContentRequest(body)
		if err == nil {
			t.Fatal("decodeGeminiGenerateContentRequest() error = nil, want non-nil")
		}

		var geminiErr *geminiProtocolError
		if !errors.As(err, &geminiErr) {
			t.Fatalf("error type = %T, want *geminiProtocolError", err)
		}
		if geminiErr.statusCode != http.StatusBadRequest {
			t.Fatalf("statusCode = %d, want 400", geminiErr.statusCode)
		}
		if !strings.Contains(geminiErr.message, `request contains duplicate field "generationConfig"`) {
			t.Fatalf("message = %q, want duplicate generationConfig detail", geminiErr.message)
		}
	})

	t.Run("unknown nested snake case field is rejected with full path", func(t *testing.T) {
		body := []byte(`{
			"contents": [{"role":"user","parts":[{"text":"Hi"}]}],
			"generation_config": {"unexpected_option": true}
		}`)

		_, err := decodeGeminiGenerateContentRequest(body)
		if err == nil {
			t.Fatal("decodeGeminiGenerateContentRequest() error = nil, want non-nil")
		}

		var geminiErr *geminiProtocolError
		if !errors.As(err, &geminiErr) {
			t.Fatalf("error type = %T, want *geminiProtocolError", err)
		}
		if geminiErr.statusCode != http.StatusBadRequest {
			t.Fatalf("statusCode = %d, want 400", geminiErr.statusCode)
		}
		if !strings.Contains(geminiErr.message, "request.generationConfig.unexpected_option is not supported or unknown") {
			t.Fatalf("message = %q, want nested unknown-field detail", geminiErr.message)
		}
	})

	t.Run("null object aliases decode to nil pointers", func(t *testing.T) {
		body := []byte(`{
			"contents": [{"role":"user","parts":[{"text":"Hi"}]}],
			"generation_config": null,
			"tool_config": null,
			"system_instruction": null
		}`)

		req, err := decodeGeminiGenerateContentRequest(body)
		if err != nil {
			t.Fatalf("decodeGeminiGenerateContentRequest() error = %v", err)
		}
		if req.GenerationConfig != nil {
			t.Fatalf("GenerationConfig = %#v, want nil", req.GenerationConfig)
		}
		if req.ToolConfig != nil {
			t.Fatalf("ToolConfig = %#v, want nil", req.ToolConfig)
		}
		if req.SystemInstruction != nil {
			t.Fatalf("SystemInstruction = %#v, want nil", req.SystemInstruction)
		}
	})
}

func TestDecodeGeminiGenerateContentRequestErrors(t *testing.T) {
	tests := []struct {
		name    string
		body    string
		wantMsg string
	}{
		{
			name: "duplicate camel and snake aliases are rejected",
			body: `{
				"systemInstruction": {"parts":[{"text":"one"}]},
				"system_instruction": {"parts":[{"text":"two"}]},
				"contents": [{"role":"user","parts":[{"text":"hi"}]}]
			}`,
			wantMsg: `request contains duplicate field "systemInstruction"`,
		},
		{
			name: "unknown nested generation config field is rejected",
			body: `{
				"contents": [{"role":"user","parts":[{"text":"hi"}]}],
				"generation_config": {"unexpected_option": true}
			}`,
			wantMsg: "request.generationConfig.unexpected_option is not supported or unknown",
		},
		{
			name: "unknown nested thinking config field is rejected",
			body: `{
				"contents": [{"role":"user","parts":[{"text":"hi"}]}],
				"generation_config": {"thinking_config": {"unexpected_option": true}}
			}`,
			wantMsg: "request.generationConfig.thinkingConfig.unexpected_option is not supported or unknown",
		},
		{
			name: "labels must map to strings",
			body: `{
				"contents": [{"role":"user","parts":[{"text":"hi"}]}],
				"labels": {"step": 1}
			}`,
			wantMsg: "invalid JSON in request body",
		},
		{
			name: "contents must be an array",
			body: `{
				"contents": {"role":"user","parts":[{"text":"hi"}]}
			}`,
			wantMsg: "request.contents must be a JSON array",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := decodeGeminiGenerateContentRequest([]byte(tt.body))
			if err == nil {
				t.Fatal("decodeGeminiGenerateContentRequest() error = nil, want non-nil")
			}
			if !strings.Contains(err.Error(), tt.wantMsg) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tt.wantMsg)
			}
		})
	}
}

func TestNormalizeGeminiModelName(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{
			name:  "strips models prefix",
			input: "models/gemini-3.1-pro-preview",
			want:  "gemini-3.1-pro-preview",
		},
		{
			name:  "normalizes compression pro alias",
			input: "models/chat-compression-3-pro",
			want:  "gemini-3-pro-preview",
		},
		{
			name:  "normalizes compression flash alias",
			input: "chat-compression-3-flash",
			want:  "gemini-3-flash-preview",
		},
		{
			name:  "normalizes compression 2.5 pro alias",
			input: "chat-compression-2.5-pro",
			want:  "gemini-2.5-pro",
		},
		{
			name:  "normalizes compression 2.5 flash alias",
			input: "chat-compression-2.5-flash",
			want:  "gemini-3-flash-preview",
		},
		{
			name:  "normalizes compression 2.5 flash lite alias",
			input: "chat-compression-2.5-flash-lite",
			want:  "gemini-3-flash-preview",
		},
		{
			name:  "normalizes default compression alias",
			input: "chat-compression-default",
			want:  "gemini-3-pro-preview",
		},
		{
			name:  "normalizes customtools preview model",
			input: "models/gemini-3.1-pro-preview-customtools",
			want:  "gemini-3.1-pro-preview",
		},
		{
			name:  "normalizes unsupported 2.5 flash model",
			input: "gemini-2.5-flash",
			want:  "gemini-3-flash-preview",
		},
		{
			name:  "normalizes unsupported 2.5 flash lite model",
			input: "gemini-2.5-flash-lite",
			want:  "gemini-3-flash-preview",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := normalizeGeminiModelName(tt.input)
			if got != tt.want {
				t.Fatalf("normalizeGeminiModelName(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

func TestTranslateGeminiToOpenAIUtilityModelNormalization(t *testing.T) {
	tests := []struct {
		name      string
		pathModel string
		bodyModel string
		wantModel string
	}{
		{
			name:      "customtools preview falls back to standard 3.1 preview",
			pathModel: "gemini-3.1-pro-preview-customtools",
			bodyModel: "models/gemini-3.1-pro-preview-customtools",
			wantModel: "gemini-3.1-pro-preview",
		},
		{
			name:      "2.5 flash falls back to 3 flash preview",
			pathModel: "gemini-2.5-flash",
			bodyModel: "models/gemini-2.5-flash",
			wantModel: "gemini-3-flash-preview",
		},
		{
			name:      "2.5 flash lite falls back to 3 flash preview",
			pathModel: "gemini-2.5-flash-lite",
			bodyModel: "models/gemini-2.5-flash-lite",
			wantModel: "gemini-3-flash-preview",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := &models.GeminiGenerateContentRequest{
				Model: tt.bodyModel,
				Contents: []models.GeminiContent{{
					Role: "user",
					Parts: []models.GeminiPart{{
						Text: stringPtr("hi"),
					}},
				}},
			}

			got, err := TranslateGeminiToOpenAI(req, tt.pathModel, false)
			if err != nil {
				t.Fatalf("TranslateGeminiToOpenAI() error = %v", err)
			}
			if got.Model != tt.wantModel {
				t.Fatalf("TranslateGeminiToOpenAI() model = %q, want %q", got.Model, tt.wantModel)
			}
		})
	}
}

func TestParseGeminiPath(t *testing.T) {
	tests := []struct {
		name       string
		path       string
		wantModel  string
		wantAction string
		wantErr    string
	}{
		{
			name:       "v1beta generate content",
			path:       "/v1beta/models/gemini-2.5-pro:generateContent",
			wantModel:  "gemini-2.5-pro",
			wantAction: "generateContent",
		},
		{
			name:       "v1 count tokens",
			path:       "/v1/models/gemini-2.5-pro:countTokens",
			wantModel:  "gemini-2.5-pro",
			wantAction: "countTokens",
		},
		{
			name:       "bare models stream",
			path:       "/models/gemini-2.5-pro:streamGenerateContent",
			wantModel:  "gemini-2.5-pro",
			wantAction: "streamGenerateContent",
		},
		{
			name:    "missing model and action",
			path:    "/v1/models/",
			wantErr: "missing Gemini model and action in path",
		},
		{
			name:    "missing action separator",
			path:    "/v1/models/gemini-2.5-pro",
			wantErr: "Gemini routes must use /models/{model}:action",
		},
		{
			name:    "unsupported prefix",
			path:    "/v2/models/gemini-2.5-pro:generateContent",
			wantErr: "unsupported Gemini route",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotModel, gotAction, err := parseGeminiPath(tt.path)
			if tt.wantErr != "" {
				if err == nil {
					t.Fatalf("parseGeminiPath(%q) error = nil, want %q", tt.path, tt.wantErr)
				}
				if err.Error() != tt.wantErr {
					t.Fatalf("parseGeminiPath(%q) error = %q, want %q", tt.path, err.Error(), tt.wantErr)
				}
				return
			}

			if err != nil {
				t.Fatalf("parseGeminiPath(%q) error = %v", tt.path, err)
			}
			if gotModel != tt.wantModel {
				t.Fatalf("parseGeminiPath(%q) model = %q, want %q", tt.path, gotModel, tt.wantModel)
			}
			if gotAction != tt.wantAction {
				t.Fatalf("parseGeminiPath(%q) action = %q, want %q", tt.path, gotAction, tt.wantAction)
			}
		})
	}
}

func TestTranslateGeminiToOpenAIErrors(t *testing.T) {
	tests := []struct {
		name       string
		req        *models.GeminiGenerateContentRequest
		pathModel  string
		wantCode   int
		wantStatus string
		wantMsg    string
	}{
		{
			name: "invalid explicit content role",
			req: &models.GeminiGenerateContentRequest{
				Contents: []models.GeminiContent{{Role: "assistant", Parts: []models.GeminiPart{{Text: stringPtr("hi")}}}},
			},
			pathModel:  "gemini-2.5-pro",
			wantCode:   http.StatusBadRequest,
			wantStatus: "INVALID_ARGUMENT",
			wantMsg:    `contents[0].role must be "user" or "model"`,
		},
		{
			name: "candidate count unsupported",
			req: &models.GeminiGenerateContentRequest{
				Contents: []models.GeminiContent{{Role: "user", Parts: []models.GeminiPart{{Text: stringPtr("hi")}}}},
				GenerationConfig: &models.GeminiGenerationConfig{
					CandidateCount: intPtr(2),
				},
			},
			pathModel:  "gemini-2.5-pro",
			wantCode:   http.StatusNotImplemented,
			wantStatus: "UNIMPLEMENTED",
		},
		{
			name: "response modalities unsupported",
			req: &models.GeminiGenerateContentRequest{
				Contents: []models.GeminiContent{{Role: "user", Parts: []models.GeminiPart{{Text: stringPtr("hi")}}}},
				GenerationConfig: &models.GeminiGenerationConfig{
					ResponseModalities: json.RawMessage(`["AUDIO"]`),
				},
			},
			pathModel:  "gemini-2.5-pro",
			wantCode:   http.StatusNotImplemented,
			wantStatus: "UNIMPLEMENTED",
			wantMsg:    "generationConfig.responseModalities is not supported",
		},
		{
			name: "conflicting response schema aliases rejected",
			req: &models.GeminiGenerateContentRequest{
				Contents: []models.GeminiContent{{Role: "user", Parts: []models.GeminiPart{{Text: stringPtr("hi")}}}},
				GenerationConfig: &models.GeminiGenerationConfig{
					ResponseSchema:     json.RawMessage(`{"type":"object","properties":{"a":{"type":"string"}}}`),
					ResponseJSONSchema: json.RawMessage(`{"type":"object","properties":{"b":{"type":"string"}}}`),
				},
			},
			pathModel:  "gemini-2.5-pro",
			wantCode:   http.StatusBadRequest,
			wantStatus: "INVALID_ARGUMENT",
			wantMsg:    "generationConfig.responseSchema and generationConfig.responseJsonSchema cannot differ",
		},
		{
			name: "google search unsupported",
			req: &models.GeminiGenerateContentRequest{
				Contents: []models.GeminiContent{{Role: "user", Parts: []models.GeminiPart{{Text: stringPtr("hi")}}}},
				Tools: []models.GeminiTool{{
					GoogleSearch: json.RawMessage(`{}`),
				}},
			},
			pathModel:  "gemini-2.5-pro",
			wantCode:   http.StatusNotImplemented,
			wantStatus: "UNIMPLEMENTED",
			wantMsg:    "Gemini native web tools cannot be translated to Copilot function calls",
		},
		{
			name: "unmatched function response",
			req: &models.GeminiGenerateContentRequest{
				Contents: []models.GeminiContent{{
					Role: "user",
					Parts: []models.GeminiPart{{
						FunctionResponse: &models.GeminiFunctionResponse{Name: "search", Response: json.RawMessage(`{"ok":true}`)},
					}},
				}},
			},
			pathModel:  "gemini-2.5-pro",
			wantCode:   http.StatusBadRequest,
			wantStatus: "INVALID_ARGUMENT",
		},
		{
			name: "unmatched model role function response",
			req: &models.GeminiGenerateContentRequest{
				Contents: []models.GeminiContent{{
					Role: "model",
					Parts: []models.GeminiPart{{
						FunctionResponse: &models.GeminiFunctionResponse{Name: "search", Response: json.RawMessage(`{"ok":true}`)},
					}},
				}},
			},
			pathModel:  "gemini-2.5-pro",
			wantCode:   http.StatusBadRequest,
			wantStatus: "INVALID_ARGUMENT",
			wantMsg:    `contents[0].parts[0].functionResponse: functionResponse for "search" does not match any prior functionCall`,
		},
		{
			name: "overlapping tool-call batches in one model content",
			req: &models.GeminiGenerateContentRequest{
				Contents: []models.GeminiContent{{
					Role: "model",
					Parts: []models.GeminiPart{
						{FunctionCall: &models.GeminiFunctionCall{ID: "a", Name: "read_file", Args: json.RawMessage(`{}`)}},
						{FunctionCall: &models.GeminiFunctionCall{ID: "b", Name: "list_dir", Args: json.RawMessage(`{}`)}},
						{FunctionResponse: &models.GeminiFunctionResponse{ID: "a", Name: "read_file", Response: json.RawMessage(`{"ok":1}`)}},
						{FunctionCall: &models.GeminiFunctionCall{ID: "c", Name: "search", Args: json.RawMessage(`{}`)}},
						{FunctionResponse: &models.GeminiFunctionResponse{ID: "b", Name: "list_dir", Response: json.RawMessage(`{"ok":2}`)}},
						{FunctionResponse: &models.GeminiFunctionResponse{ID: "c", Name: "search", Response: json.RawMessage(`{"ok":3}`)}},
					},
				}},
			},
			pathModel:  "gemini-2.5-pro",
			wantCode:   http.StatusBadRequest,
			wantStatus: "INVALID_ARGUMENT",
			wantMsg:    `contents[0].parts[4].functionResponse: functionResponse for "list_dir" answers a functionCall issued before a later functionCall`,
		},
		{
			name: "overlapping tool-call batches across contents without ids",
			req: &models.GeminiGenerateContentRequest{
				Contents: []models.GeminiContent{
					{Role: "model", Parts: []models.GeminiPart{
						{FunctionCall: &models.GeminiFunctionCall{Name: "search", Args: json.RawMessage(`{"q":"a"}`)}},
						{FunctionCall: &models.GeminiFunctionCall{Name: "search", Args: json.RawMessage(`{"q":"b"}`)}},
					}},
					{Role: "user", Parts: []models.GeminiPart{
						{FunctionResponse: &models.GeminiFunctionResponse{Name: "search", Response: json.RawMessage(`{"ok":1}`)}},
					}},
					{Role: "model", Parts: []models.GeminiPart{
						{FunctionCall: &models.GeminiFunctionCall{Name: "search", Args: json.RawMessage(`{"q":"c"}`)}},
					}},
					{Role: "user", Parts: []models.GeminiPart{
						{FunctionResponse: &models.GeminiFunctionResponse{Name: "search", Response: json.RawMessage(`{"ok":2}`)}},
					}},
				},
			},
			pathModel:  "gemini-2.5-pro",
			wantCode:   http.StatusBadRequest,
			wantStatus: "INVALID_ARGUMENT",
			wantMsg:    `contents[3].parts[0].functionResponse: functionResponse for "search" answers a functionCall issued before a later functionCall`,
		},
		{
			name: "unknown function response id with explicit history",
			req: &models.GeminiGenerateContentRequest{
				Contents: []models.GeminiContent{
					{
						Role: "model",
						Parts: []models.GeminiPart{{
							FunctionCall: &models.GeminiFunctionCall{ID: "call-1", Name: "search", Args: json.RawMessage(`{"q":"hi"}`)},
						}},
					},
					{
						Role: "user",
						Parts: []models.GeminiPart{{
							FunctionResponse: &models.GeminiFunctionResponse{ID: "call-2", Name: "search", Response: json.RawMessage(`{"ok":true}`)},
						}},
					},
				},
			},
			pathModel:  "gemini-2.5-pro",
			wantCode:   http.StatusBadRequest,
			wantStatus: "INVALID_ARGUMENT",
		},
		{
			name: "inlineData missing mimeType rejected",
			req: &models.GeminiGenerateContentRequest{
				Contents: []models.GeminiContent{{
					Role: "user",
					Parts: []models.GeminiPart{{
						InlineData: json.RawMessage(`{"data":"AA=="}`),
					}},
				}},
			},
			pathModel:  "gemini-2.5-pro",
			wantCode:   http.StatusBadRequest,
			wantStatus: "INVALID_ARGUMENT",
			wantMsg:    "inlineData.mimeType is required",
		},
		{
			name: "invalid inlineData base64",
			req: &models.GeminiGenerateContentRequest{
				Contents: []models.GeminiContent{{
					Role: "user",
					Parts: []models.GeminiPart{{
						InlineData: json.RawMessage(`{"mimeType":"image/png","data":"***"}`),
					}},
				}},
			},
			pathModel:  "gemini-2.5-pro",
			wantCode:   http.StatusBadRequest,
			wantStatus: "INVALID_ARGUMENT",
		},
		{
			name: "function response parts fileData missing fileUri rejected",
			req: &models.GeminiGenerateContentRequest{
				Contents: []models.GeminiContent{
					{
						Role: "model",
						Parts: []models.GeminiPart{{
							FunctionCall: &models.GeminiFunctionCall{Name: "search", Args: json.RawMessage(`{"q":"hi"}`)},
						}},
					},
					{
						Role: "user",
						Parts: []models.GeminiPart{{
							FunctionResponse: &models.GeminiFunctionResponse{
								Name:     "search",
								Response: json.RawMessage(`{"ok":true}`),
								Parts:    []models.GeminiFunctionResponsePart{{FileData: json.RawMessage(`{"mimeType":"image/png"}`)}},
							},
						}},
					},
				},
			},
			pathModel:  "gemini-2.5-pro",
			wantCode:   http.StatusBadRequest,
			wantStatus: "INVALID_ARGUMENT",
			wantMsg:    "contents[1].parts[0].functionResponse: parts[0].fileData: fileData.fileUri is required",
		},
		{
			name: "function response parts non-image inlineData missing data rejected",
			req: &models.GeminiGenerateContentRequest{
				Contents: []models.GeminiContent{
					{
						Role: "model",
						Parts: []models.GeminiPart{{
							FunctionCall: &models.GeminiFunctionCall{Name: "read_video", Args: json.RawMessage(`{}`)},
						}},
					},
					{
						Role: "user",
						Parts: []models.GeminiPart{{
							FunctionResponse: &models.GeminiFunctionResponse{
								Name:     "read_video",
								Response: json.RawMessage(`{"ok":true}`),
								Parts:    []models.GeminiFunctionResponsePart{{InlineData: json.RawMessage(`{"mimeType":"video/mp4","data":""}`)}},
							},
						}},
					},
				},
			},
			pathModel:  "gemini-2.5-pro",
			wantCode:   http.StatusBadRequest,
			wantStatus: "INVALID_ARGUMENT",
			wantMsg:    "inlineData.data is required",
		},
		{
			name: "function response parts mixed fileData and text rejected",
			req: &models.GeminiGenerateContentRequest{
				Contents: []models.GeminiContent{
					{
						Role: "model",
						Parts: []models.GeminiPart{{
							FunctionCall: &models.GeminiFunctionCall{Name: "search", Args: json.RawMessage(`{}`)},
						}},
					},
					{
						Role: "user",
						Parts: []models.GeminiPart{{
							FunctionResponse: &models.GeminiFunctionResponse{
								Name: "search",
								Parts: []models.GeminiFunctionResponsePart{{
									Text:     stringPtr("caption"),
									FileData: json.RawMessage(`{"fileUri":"gs://bucket/a.png"}`),
								}},
							},
						}},
					},
				},
			},
			pathModel:  "gemini-2.5-pro",
			wantCode:   http.StatusBadRequest,
			wantStatus: "INVALID_ARGUMENT",
			wantMsg:    "parts[0] must contain exactly one supported field",
		},
		{
			name: "function response parts empty part rejected",
			req: &models.GeminiGenerateContentRequest{
				Contents: []models.GeminiContent{
					{
						Role: "model",
						Parts: []models.GeminiPart{{
							FunctionCall: &models.GeminiFunctionCall{Name: "search", Args: json.RawMessage(`{}`)},
						}},
					},
					{
						Role: "user",
						Parts: []models.GeminiPart{{
							FunctionResponse: &models.GeminiFunctionResponse{
								Name:  "search",
								Parts: []models.GeminiFunctionResponsePart{{}},
							},
						}},
					},
				},
			},
			pathModel:  "gemini-2.5-pro",
			wantCode:   http.StatusBadRequest,
			wantStatus: "INVALID_ARGUMENT",
			wantMsg:    "parts[0] must contain text, inlineData, or fileData",
		},
		{
			name: "invalid mediaResolution rejected",
			req: &models.GeminiGenerateContentRequest{
				Contents: []models.GeminiContent{{Role: "user", Parts: []models.GeminiPart{{Text: stringPtr("hi")}}}},
				GenerationConfig: &models.GeminiGenerationConfig{
					MediaResolution: json.RawMessage(`"MEDIA_RESOLUTION_ULTRA"`),
				},
			},
			pathModel:  "gemini-2.5-pro",
			wantCode:   http.StatusBadRequest,
			wantStatus: "INVALID_ARGUMENT",
			wantMsg:    "generationConfig.mediaResolution",
		},
		{
			name: "invalid thinkingLevel rejected",
			req: &models.GeminiGenerateContentRequest{
				Contents: []models.GeminiContent{{Role: "user", Parts: []models.GeminiPart{{Text: stringPtr("hi")}}}},
				GenerationConfig: &models.GeminiGenerationConfig{
					ThinkingConfig: json.RawMessage(`{"thinkingLevel":"EXTREME"}`),
				},
			},
			pathModel:  "gemini-2.5-pro",
			wantCode:   http.StatusBadRequest,
			wantStatus: "INVALID_ARGUMENT",
			wantMsg:    "generationConfig.thinkingConfig.thinkingLevel",
		},
		{
			name: "body model mismatch",
			req: &models.GeminiGenerateContentRequest{
				Model:    "gemini-1.5-pro",
				Contents: []models.GeminiContent{{Role: "user", Parts: []models.GeminiPart{{Text: stringPtr("hi")}}}},
			},
			pathModel:  "gemini-2.5-pro",
			wantCode:   http.StatusBadRequest,
			wantStatus: "INVALID_ARGUMENT",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := TranslateGeminiToOpenAI(tt.req, tt.pathModel, false)
			if err == nil {
				t.Fatal("TranslateGeminiToOpenAI() error = nil, want non-nil")
			}

			var geminiErr *geminiProtocolError
			if !errors.As(err, &geminiErr) {
				t.Fatalf("error type = %T, want *geminiProtocolError", err)
			}
			if geminiErr.statusCode != tt.wantCode {
				t.Errorf("statusCode = %d, want %d", geminiErr.statusCode, tt.wantCode)
			}
			if geminiErr.status != tt.wantStatus {
				t.Errorf("status = %q, want %q", geminiErr.status, tt.wantStatus)
			}
			if tt.wantMsg != "" && !strings.Contains(geminiErr.message, tt.wantMsg) {
				t.Errorf("message = %q, want substring %q", geminiErr.message, tt.wantMsg)
			}
		})
	}
}

func TestTranslateGeminiToOpenAIAdditionalUnsupportedCases(t *testing.T) {
	configCases := []struct {
		name    string
		config  *models.GeminiGenerationConfig
		wantMsg string
	}{
		{
			name:    "speech config unsupported",
			config:  &models.GeminiGenerationConfig{SpeechConfig: json.RawMessage(`{"voiceConfig":{"prebuiltVoiceConfig":{"voiceName":"Aoede"}}}`)},
			wantMsg: "generationConfig.speechConfig is not supported",
		},
		{
			name:    "image config unsupported",
			config:  &models.GeminiGenerationConfig{ImageConfig: json.RawMessage(`{"aspectRatio":"1:1"}`)},
			wantMsg: "generationConfig.imageConfig is not supported",
		},
		{
			name:    "response logprobs unsupported",
			config:  &models.GeminiGenerationConfig{ResponseLogprobs: json.RawMessage(`true`)},
			wantMsg: "generationConfig.responseLogprobs is not supported",
		},
		{
			name:    "logprobs unsupported",
			config:  &models.GeminiGenerationConfig{Logprobs: json.RawMessage(`3`)},
			wantMsg: "generationConfig.logprobs is not supported",
		},
	}

	for _, tt := range configCases {
		t.Run(tt.name, func(t *testing.T) {
			req := &models.GeminiGenerateContentRequest{
				Contents:         []models.GeminiContent{{Role: "user", Parts: []models.GeminiPart{{Text: stringPtr("hi")}}}},
				GenerationConfig: tt.config,
			}

			_, err := TranslateGeminiToOpenAI(req, "gemini-2.5-pro", false)
			if err == nil {
				t.Fatal("TranslateGeminiToOpenAI() error = nil, want non-nil")
			}
			if !strings.Contains(err.Error(), tt.wantMsg) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tt.wantMsg)
			}
		})
	}

}

func TestTranslateGeminiToOpenAIDropsNativeTools(t *testing.T) {
	allNative := models.GeminiTool{
		CodeExecution:       json.RawMessage(`{}`),
		GoogleMaps:          json.RawMessage(`{}`),
		ComputerUse:         json.RawMessage(`{"environment":"ENVIRONMENT_BROWSER"}`),
		EnterpriseWebSearch: json.RawMessage(`{}`),
	}
	readFile := models.GeminiFunctionDeclaration{
		Name:       "read_file",
		Parameters: json.RawMessage(`{"type":"OBJECT","properties":{"path":{"type":"STRING"}}}`),
	}

	tests := []struct {
		name      string
		tools     []models.GeminiTool
		wantTools []string
		wantPaths []string
	}{
		{
			name:      "only native tools forward no tools",
			tools:     []models.GeminiTool{allNative},
			wantPaths: []string{"tools[0].codeExecution", "tools[0].googleMaps", "tools[0].computerUse", "tools[0].enterpriseWebSearch"},
		},
		{
			name: "native tool entry beside function declarations keeps the declarations",
			tools: []models.GeminiTool{
				{CodeExecution: json.RawMessage(`{}`)},
				{FunctionDeclarations: []models.GeminiFunctionDeclaration{readFile}},
			},
			wantTools: []string{"read_file"},
			wantPaths: []string{"tools[0].codeExecution"},
		},
		{
			name: "native tool in the same entry as function declarations keeps the declarations",
			tools: []models.GeminiTool{
				{FunctionDeclarations: []models.GeminiFunctionDeclaration{readFile}, GoogleMaps: json.RawMessage(`{}`)},
			},
			wantTools: []string{"read_file"},
			wantPaths: []string{"tools[0].googleMaps"},
		},
		{
			name: "function declarations without native tools are unchanged",
			tools: []models.GeminiTool{
				{FunctionDeclarations: []models.GeminiFunctionDeclaration{readFile}},
			},
			wantTools: []string{"read_file"},
		},
		{
			name: "null native tool values are not counted",
			tools: []models.GeminiTool{
				{CodeExecution: json.RawMessage(`null`), FunctionDeclarations: []models.GeminiFunctionDeclaration{readFile}},
			},
			wantTools: []string{"read_file"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := &models.GeminiGenerateContentRequest{
				Contents: []models.GeminiContent{{Role: "user", Parts: []models.GeminiPart{{Text: stringPtr("hi")}}}},
				Tools:    tt.tools,
			}

			got, err := TranslateGeminiToOpenAI(req, "gemini-2.5-pro", false)
			if err != nil {
				t.Fatalf("TranslateGeminiToOpenAI() error = %v", err)
			}

			var gotTools []string
			for _, tool := range got.Tools {
				if tool.Type != "function" {
					t.Errorf("tool type = %q, want function", tool.Type)
				}
				gotTools = append(gotTools, tool.Function.Name)
			}
			if !reflect.DeepEqual(gotTools, tt.wantTools) {
				t.Errorf("forwarded tools = %v, want %v", gotTools, tt.wantTools)
			}
			wantParallel := len(tt.wantTools) > 0
			if gotParallel := got.ParallelToolCalls != nil && *got.ParallelToolCalls; gotParallel != wantParallel {
				t.Errorf("ParallelToolCalls = %v, want %v", got.ParallelToolCalls, wantParallel)
			}
			if got.ToolChoice != nil {
				t.Errorf("ToolChoice = %s, want nil", got.ToolChoice)
			}

			if gotPaths := geminiDroppedNativeToolPaths(tt.tools); !reflect.DeepEqual(gotPaths, tt.wantPaths) {
				t.Errorf("geminiDroppedNativeToolPaths() = %v, want %v", gotPaths, tt.wantPaths)
			}
		})
	}
}

func TestDecodeGeminiGenerateContentRequestAcceptsParametersJSONSchema(t *testing.T) {
	req, err := decodeGeminiGenerateContentRequest([]byte(`{
		"contents": [{"role":"user","parts":[{"text":"Use the tool"}]}],
		"tools": [{
			"functionDeclarations": [{
				"name": "lookup_weather",
				"parametersJsonSchema": {
					"type": "object",
					"properties": {"city": {"type": "string"}},
					"required": ["city"]
				}
			}]
		}]
	}`))
	if err != nil {
		t.Fatalf("decodeGeminiGenerateContentRequest() error = %v", err)
	}

	if len(req.Tools) != 1 || len(req.Tools[0].FunctionDeclarations) != 1 {
		t.Fatalf("decoded tools = %#v, want one function declaration", req.Tools)
	}
	if !hasRawJSON(req.Tools[0].FunctionDeclarations[0].ParametersJSONSchema) {
		t.Fatalf("ParametersJSONSchema = %s, want non-empty schema", string(req.Tools[0].FunctionDeclarations[0].ParametersJSONSchema))
	}
}

func TestDecodeGeminiGenerateContentRequestAcceptsThoughtMetadata(t *testing.T) {
	req, err := decodeGeminiGenerateContentRequest([]byte(`{
		"contents": [
			{
				"role": "model",
				"parts": [
					{
						"text": "reasoning",
						"thought": true,
						"thought_signature": "c2ln"
					},
					{
						"function_call": {
							"id": "call-1",
							"name": "read_file",
							"args": {"path": "README.md"}
						}
					}
				]
			},
			{
				"role": "user",
				"parts": [
					{
						"function_response": {
							"id": "call-1",
							"name": "read_file",
							"response": {"output": "ok"}
						}
					}
				]
			}
		]
	}`))
	if err != nil {
		t.Fatalf("decodeGeminiGenerateContentRequest() error = %v", err)
	}

	if len(req.Contents) != 2 || len(req.Contents[0].Parts) != 2 {
		t.Fatalf("decoded contents = %#v, want 2 content entries with 2 model parts", req.Contents)
	}
	if req.Contents[0].Parts[0].Thought == nil || !*req.Contents[0].Parts[0].Thought {
		t.Fatalf("Thought = %v, want true", req.Contents[0].Parts[0].Thought)
	}
	if req.Contents[0].Parts[0].ThoughtSignature != "c2ln" {
		t.Fatalf("ThoughtSignature = %q, want %q", req.Contents[0].Parts[0].ThoughtSignature, "c2ln")
	}

	got, err := TranslateGeminiToOpenAI(req, "models/gemini-3.1-pro-preview-customtools", false)
	if err != nil {
		t.Fatalf("TranslateGeminiToOpenAI() error = %v", err)
	}

	if got.Model != "gemini-3.1-pro-preview" {
		t.Fatalf("Model = %q, want gemini-3.1-pro-preview", got.Model)
	}
	if len(got.Messages) != 2 {
		t.Fatalf("len(Messages) = %d, want 2", len(got.Messages))
	}
	if len(got.Messages[0].ToolCalls) != 1 || got.Messages[0].ToolCalls[0].Function.Name != "read_file" {
		t.Fatalf("assistant tool calls = %#v, want read_file call", got.Messages[0].ToolCalls)
	}
	if got.Messages[0].Content != nil {
		t.Fatalf("assistant content = %s, want nil because thought text should be ignored", string(got.Messages[0].Content))
	}

	var toolResult string
	if err := json.Unmarshal(got.Messages[1].Content, &toolResult); err != nil {
		t.Fatalf("unmarshal tool result: %v", err)
	}
	if toolResult != `{"output":"ok"}` {
		t.Fatalf("tool result = %q, want preserved structured output %q", toolResult, `{"output":"ok"}`)
	}
}

func TestTranslateOpenAIToGemini(t *testing.T) {
	finishReason := "tool_calls"
	resp := &models.OpenAIResponse{
		ID:      "chatcmpl-123",
		Created: 1234,
		Choices: []models.OpenAIChoice{{
			Index: 0,
			Message: models.OpenAIMessage{
				Role:    "assistant",
				Content: json.RawMessage(`"Hello"`),
				ToolCalls: []models.OpenAIToolCall{{
					ID:   "call_1",
					Type: "function",
					Function: models.OpenAIFunctionCall{
						Name:      "lookup_weather",
						Arguments: `{"city":"Paris"}`,
					},
				}},
			},
			FinishReason: &finishReason,
		}},
		Usage: &models.OpenAIUsage{PromptTokens: 11, CompletionTokens: 7, TotalTokens: 18},
	}

	got := TranslateOpenAIToGemini(resp)
	if got.UsageMetadata == nil {
		t.Fatal("UsageMetadata = nil, want non-nil")
	}
	if got.UsageMetadata.PromptTokenCount != 11 {
		t.Errorf("PromptTokenCount = %d, want 11", got.UsageMetadata.PromptTokenCount)
	}
	if len(got.Candidates) != 1 {
		t.Fatalf("len(Candidates) = %d, want 1", len(got.Candidates))
	}
	if got.Candidates[0].FinishReason != "STOP" {
		t.Errorf("FinishReason = %q, want STOP", got.Candidates[0].FinishReason)
	}
	if got.Candidates[0].Content == nil {
		t.Fatal("Content = nil, want non-nil")
	}
	if got.Candidates[0].Content.Role != "model" {
		t.Errorf("Role = %q, want model", got.Candidates[0].Content.Role)
	}
	if len(got.Candidates[0].Content.Parts) != 2 {
		t.Fatalf("len(Parts) = %d, want 2", len(got.Candidates[0].Content.Parts))
	}
	if got.Candidates[0].Content.Parts[0].Text == nil || *got.Candidates[0].Content.Parts[0].Text != "Hello" {
		t.Errorf("text part = %v, want Hello", got.Candidates[0].Content.Parts[0].Text)
	}
	if got.Candidates[0].Content.Parts[1].FunctionCall == nil {
		t.Fatal("functionCall part = nil, want non-nil")
	}
	if got.Candidates[0].Content.Parts[1].FunctionCall.ID != "call_1" {
		t.Errorf("functionCall.id = %q, want call_1", got.Candidates[0].Content.Parts[1].FunctionCall.ID)
	}
	if got.Candidates[0].Content.Parts[1].FunctionCall.Name != "lookup_weather" {
		t.Errorf("functionCall.name = %q, want lookup_weather", got.Candidates[0].Content.Parts[1].FunctionCall.Name)
	}

	var args map[string]string
	if err := json.Unmarshal(got.Candidates[0].Content.Parts[1].FunctionCall.Args, &args); err != nil {
		t.Fatalf("unmarshal functionCall.args: %v", err)
	}
	if args["city"] != "Paris" {
		t.Errorf("functionCall.args.city = %q, want Paris", args["city"])
	}
}

func TestHandleGeminiModelsGenerateContent(t *testing.T) {
	handler := newTestProxyHandler(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			t.Errorf("path = %q, want /chat/completions", r.URL.Path)
		}

		var oaiReq models.OpenAIRequest
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &oaiReq); err != nil {
			t.Fatalf("unmarshal upstream request: %v", err)
		}

		if oaiReq.Model != "gemini-2.5-pro" {
			t.Errorf("Model = %q, want gemini-2.5-pro", oaiReq.Model)
		}
		if oaiReq.Stream == nil || !*oaiReq.Stream {
			t.Fatalf("Stream = %v, want true", oaiReq.Stream)
		}
		if len(oaiReq.Tools) != 1 {
			t.Fatalf("len(Tools) = %d, want 1", len(oaiReq.Tools))
		}

		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: {\"id\":\"chatcmpl-123\",\"model\":\"gemini-2.5-pro\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Hello from Gemini\"},\"finish_reason\":null}]}\n\n"))
		_, _ = w.Write([]byte("data: {\"id\":\"chatcmpl-123\",\"model\":\"gemini-2.5-pro\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":9,\"completion_tokens\":4,\"total_tokens\":13}}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	})

	reqBody := `{
		"model": "models/gemini-2.5-pro",
		"contents": [{"role":"user","parts":[{"text":"Hi"}]}],
		"tools": [{"functionDeclarations":[{"name":"lookup_weather","parameters":{"type":"object"}}]}]
	}`
	req := httptest.NewRequest(http.MethodPost, "/models/models/gemini-2.5-pro:generateContent", strings.NewReader(reqBody))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	handler.HandleGeminiModels(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("StatusCode = %d, want 200: %s", resp.StatusCode, string(body))
	}

	var geminiResp models.GeminiGenerateContentResponse
	if err := json.NewDecoder(resp.Body).Decode(&geminiResp); err != nil {
		t.Fatalf("decode response: %v", err)
	}

	if len(geminiResp.Candidates) != 1 {
		t.Fatalf("len(Candidates) = %d, want 1", len(geminiResp.Candidates))
	}
	if geminiResp.Candidates[0].Content == nil || len(geminiResp.Candidates[0].Content.Parts) != 1 {
		t.Fatalf("Content = %#v, want one text part", geminiResp.Candidates[0].Content)
	}
	if geminiResp.Candidates[0].Content.Parts[0].Text == nil || *geminiResp.Candidates[0].Content.Parts[0].Text != "Hello from Gemini" {
		t.Errorf("text = %v, want Hello from Gemini", geminiResp.Candidates[0].Content.Parts[0].Text)
	}
	if geminiResp.Candidates[0].FinishReason != "STOP" {
		t.Errorf("FinishReason = %q, want STOP", geminiResp.Candidates[0].FinishReason)
	}
	if geminiResp.UsageMetadata == nil || geminiResp.UsageMetadata.TotalTokenCount != 13 {
		t.Errorf("UsageMetadata = %#v, want totalTokenCount=13", geminiResp.UsageMetadata)
	}
}

func TestHandleGeminiModelsDropsRequestLabels(t *testing.T) {
	handler := newTestProxyHandler(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var upstream map[string]json.RawMessage
		if err := json.Unmarshal(body, &upstream); err != nil {
			t.Fatalf("unmarshal upstream request: %v", err)
		}
		if _, ok := upstream["labels"]; ok {
			t.Errorf("upstream request carried labels: %s", body)
		}
		if strings.Contains(string(body), "antigravity-cli") {
			t.Errorf("upstream request leaked label values: %s", body)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: {\"id\":\"chatcmpl-1\",\"model\":\"gemini-2.5-pro\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	})

	reqBody := `{
		"contents": [{"role":"user","parts":[{"text":"Hi"}]}],
		"labels": {"client": "antigravity-cli", "request_id": "r-1"}
	}`
	req := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-2.5-pro:streamGenerateContent?alt=sse", strings.NewReader(reqBody))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	handler.HandleGeminiModels(w, req)

	if resp := w.Result(); resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("StatusCode = %d, want 200: %s", resp.StatusCode, body)
	}
}

func TestHandleGeminiModelsDropsNativeTools(t *testing.T) {
	const dropMessage = "dropped Gemini native tools that cannot be translated to function calls"
	readFileTool := `{"functionDeclarations":[{"name":"read_file","parameters":{"type":"OBJECT","properties":{"path":{"type":"STRING"}}}}]}`

	tests := []struct {
		name          string
		action        string
		tools         string
		wantUpstream  []string
		wantStream    bool
		wantDropped   []interface{}
		wantForwarded float64
	}{
		{
			name:         "dropped only streams without tools",
			action:       "streamGenerateContent?alt=sse",
			tools:        `[{"computerUse":{}}]`,
			wantUpstream: nil,
			wantStream:   true,
			wantDropped:  []interface{}{"tools[0].computerUse"},
		},
		{
			name:          "mixed keeps function declarations",
			action:        "generateContent",
			tools:         `[{"googleMaps":{}},` + readFileTool + `]`,
			wantUpstream:  []string{"read_file"},
			wantStream:    true,
			wantDropped:   []interface{}{"tools[0].googleMaps"},
			wantForwarded: 1,
		},
		{
			name:         "snake case alias is dropped without forcing a stream",
			action:       "generateContent",
			tools:        `[{"code_execution":{},"enterprise_web_search":{}}]`,
			wantUpstream: nil,
			wantStream:   false,
			wantDropped:  []interface{}{"tools[0].codeExecution", "tools[0].enterpriseWebSearch"},
		},
		{
			name:          "none leaves function declarations and logs nothing",
			action:        "streamGenerateContent?alt=sse",
			tools:         `[` + readFileTool + `]`,
			wantUpstream:  []string{"read_file"},
			wantStream:    true,
			wantForwarded: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var gotUpstream []string
			var gotStream bool
			var calls int
			handler := newTestProxyHandler(t, func(w http.ResponseWriter, r *http.Request) {
				calls++
				var oaiReq models.OpenAIRequest
				body, _ := io.ReadAll(r.Body)
				if err := json.Unmarshal(body, &oaiReq); err != nil {
					t.Fatalf("unmarshal upstream request: %v", err)
				}
				for _, tool := range oaiReq.Tools {
					gotUpstream = append(gotUpstream, tool.Function.Name)
				}
				gotStream = oaiReq.Stream != nil && *oaiReq.Stream
				if gotStream {
					w.Header().Set("Content-Type", "text/event-stream")
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte("data: {\"id\":\"chatcmpl-1\",\"model\":\"gemini-2.5-pro\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\n"))
					_, _ = w.Write([]byte("data: [DONE]\n\n"))
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"id":"chatcmpl-1","object":"chat.completion","model":"gemini-2.5-pro","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))
			})
			var logs strings.Builder
			handler.log = logger.NewWithWriter(logger.LevelWarn, &logs)

			reqBody := `{"contents":[{"role":"user","parts":[{"text":"Hi"}]}],"tools":` + tt.tools + `}`
			req := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-2.5-pro:"+tt.action, strings.NewReader(reqBody))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()

			handler.HandleGeminiModels(w, req)

			resp := w.Result()
			body, _ := io.ReadAll(resp.Body)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("StatusCode = %d, want 200: %s", resp.StatusCode, body)
			}
			if !strings.Contains(string(body), `"text":"ok"`) {
				t.Errorf("response body = %s, want translated text", body)
			}
			if calls != 1 {
				t.Fatalf("upstream calls = %d, want 1", calls)
			}
			if !reflect.DeepEqual(gotUpstream, tt.wantUpstream) {
				t.Errorf("upstream tools = %v, want %v", gotUpstream, tt.wantUpstream)
			}
			if gotStream != tt.wantStream {
				t.Errorf("upstream stream = %v, want %v", gotStream, tt.wantStream)
			}

			var dropEntries []map[string]interface{}
			for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
				if line == "" {
					continue
				}
				var entry map[string]interface{}
				if err := json.Unmarshal([]byte(line), &entry); err != nil {
					t.Fatalf("unmarshal log line %q: %v", line, err)
				}
				if entry["msg"] == dropMessage {
					dropEntries = append(dropEntries, entry)
				}
			}
			if tt.wantDropped == nil {
				if len(dropEntries) != 0 {
					t.Fatalf("drop warnings = %v, want none", dropEntries)
				}
				return
			}
			if len(dropEntries) != 1 {
				t.Fatalf("drop warnings = %v, want exactly one\nlogs:\n%s", dropEntries, logs.String())
			}
			entry := dropEntries[0]
			if entry["level"] != "warn" {
				t.Errorf("level = %v, want warn", entry["level"])
			}
			if !reflect.DeepEqual(entry["dropped_tools"], tt.wantDropped) {
				t.Errorf("dropped_tools = %v, want %v", entry["dropped_tools"], tt.wantDropped)
			}
			if entry["forwarded_tools"] != tt.wantForwarded {
				t.Errorf("forwarded_tools = %v, want %v", entry["forwarded_tools"], tt.wantForwarded)
			}
			if entry["model"] != "gemini-2.5-pro" {
				t.Errorf("model = %v, want gemini-2.5-pro", entry["model"])
			}
		})
	}
}

func TestHandleGeminiModelsOmittedRoleDefaultsToUser(t *testing.T) {
	tests := []struct {
		name   string
		action string
	}{
		{name: "generateContent", action: "generateContent"},
		{name: "streamGenerateContent", action: "streamGenerateContent"},
		{name: "countTokens", action: "countTokens"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			upstreamCalls := 0
			handler := newTestProxyHandler(t, func(w http.ResponseWriter, r *http.Request) {
				upstreamCalls++
				var oaiReq models.OpenAIRequest
				body, _ := io.ReadAll(r.Body)
				if err := json.Unmarshal(body, &oaiReq); err != nil {
					t.Fatalf("unmarshal upstream request: %v", err)
				}
				if len(oaiReq.Messages) != 1 {
					t.Fatalf("len(Messages) = %d, want 1", len(oaiReq.Messages))
				}
				if oaiReq.Messages[0].Role != "user" {
					t.Fatalf("Messages[0].Role = %q, want user", oaiReq.Messages[0].Role)
				}

				if tt.action == "streamGenerateContent" {
					if oaiReq.Stream == nil || !*oaiReq.Stream {
						t.Fatalf("Stream = %v, want true", oaiReq.Stream)
					}
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = w.Write([]byte("data: {\"id\":\"chatcmpl-role\",\"model\":\"gemini-2.5-pro\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
					return
				}

				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(models.OpenAIResponse{
					ID:      "chatcmpl-role",
					Object:  "chat.completion",
					Model:   "gemini-2.5-pro",
					Choices: []models.OpenAIChoice{{Index: 0, Message: models.OpenAIMessage{Role: "assistant", Content: json.RawMessage(`"ok"`)}, FinishReason: strPtr("stop")}},
					Usage:   &models.OpenAIUsage{PromptTokens: 7, CompletionTokens: 1, TotalTokens: 8},
				})
			})

			reqBody := `{"contents":[{"parts":[{"text":"Hi"}]}]}`
			req := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-2.5-pro:"+tt.action, strings.NewReader(reqBody))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()

			handler.HandleGeminiModels(w, req)

			resp := w.Result()
			if resp.StatusCode != http.StatusOK {
				body, _ := io.ReadAll(resp.Body)
				t.Fatalf("StatusCode = %d, want 200: %s", resp.StatusCode, string(body))
			}
			if upstreamCalls != 1 {
				t.Fatalf("upstreamCalls = %d, want 1", upstreamCalls)
			}

			switch tt.action {
			case "streamGenerateContent":
				frames := parseGeminiSSEFrames(w.Body.String())
				if len(frames) == 0 {
					t.Fatalf("stream response has no Gemini frames: %q", w.Body.String())
				}
			case "countTokens":
				var countResp models.GeminiCountTokensResponse
				if err := json.NewDecoder(resp.Body).Decode(&countResp); err != nil {
					t.Fatalf("decode countTokens response: %v", err)
				}
				if countResp.TotalTokens != 7 {
					t.Fatalf("TotalTokens = %d, want 7", countResp.TotalTokens)
				}
			default:
				var generateResp models.GeminiGenerateContentResponse
				if err := json.NewDecoder(resp.Body).Decode(&generateResp); err != nil {
					t.Fatalf("decode generateContent response: %v", err)
				}
			}
		})
	}
}

func TestHandleGeminiModelsInvalidExplicitRole(t *testing.T) {
	for _, action := range []string{"generateContent", "streamGenerateContent", "countTokens"} {
		t.Run(action, func(t *testing.T) {
			handler := newTestProxyHandler(t, func(w http.ResponseWriter, r *http.Request) {
				t.Fatal("backend should not be called")
			})

			reqBody := `{"contents":[{"role":"assistant","parts":[{"text":"Hi"}]}]}`
			req := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-2.5-pro:"+action, strings.NewReader(reqBody))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()

			handler.HandleGeminiModels(w, req)

			resp := w.Result()
			if resp.StatusCode != http.StatusBadRequest {
				body, _ := io.ReadAll(resp.Body)
				t.Fatalf("StatusCode = %d, want 400: %s", resp.StatusCode, string(body))
			}

			var errResp models.GeminiErrorResponse
			if err := json.NewDecoder(resp.Body).Decode(&errResp); err != nil {
				t.Fatalf("decode error response: %v", err)
			}
			if errResp.Error.Status != "INVALID_ARGUMENT" {
				t.Fatalf("Error.Status = %q, want INVALID_ARGUMENT", errResp.Error.Status)
			}
			if !strings.Contains(errResp.Error.Message, `contents[0].role must be "user" or "model"`) {
				t.Fatalf("Error.Message = %q, want invalid role detail", errResp.Error.Message)
			}
		})
	}
}

func TestHandleGeminiModelsGenerateContent_ForcedStreamingUsesStreamingUpstreamTimeout(t *testing.T) {
	deadlineCh := make(chan time.Duration, 1)
	handler := newRoundTripTestProxyHandler(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		deadline, ok := r.Context().Deadline()
		if !ok {
			t.Fatal("expected upstream request deadline")
		}
		deadlineCh <- time.Until(deadline)

		var oaiReq models.OpenAIRequest
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &oaiReq); err != nil {
			t.Fatalf("unmarshal upstream request: %v", err)
		}
		if oaiReq.Stream == nil || !*oaiReq.Stream {
			t.Fatal("expected proxy to force upstream stream=true for Gemini tool calls")
		}

		return sseHTTPResponse("data: {\"id\":\"chatcmpl-gemini-deadline\",\"model\":\"gemini-2.5-pro\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Hello from Gemini\"},\"finish_reason\":null}]}\n\ndata: {\"id\":\"chatcmpl-gemini-deadline\",\"model\":\"gemini-2.5-pro\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":9,\"completion_tokens\":4,\"total_tokens\":13}}\n\ndata: [DONE]\n\n"), nil
	}))

	reqBody := `{
		"model": "models/gemini-2.5-pro",
		"contents": [{"role":"user","parts":[{"text":"Hi"}]}],
		"tools": [{"functionDeclarations":[{"name":"lookup_weather","parameters":{"type":"object"}}]}]
	}`
	req := httptest.NewRequest(http.MethodPost, "/models/models/gemini-2.5-pro:generateContent", strings.NewReader(reqBody))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	handler.HandleGeminiModels(w, req)

	if resp := w.Result(); resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("StatusCode = %d, want 200: %s", resp.StatusCode, string(body))
	}

	assertDeadlineApprox(t, <-deadlineCh, streamingUpstreamTimeout)
}

func TestHandleGeminiModelsGenerateContentDoesNotForceStreamWhenToolChoiceNone(t *testing.T) {
	handler := newRoundTripTestProxyHandler(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		var oaiReq models.OpenAIRequest
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &oaiReq); err != nil {
			t.Fatalf("unmarshal upstream request: %v", err)
		}

		if oaiReq.Stream != nil && *oaiReq.Stream {
			t.Fatal("Stream = true, want unset or false when Gemini tool_choice translates to none")
		}
		if oaiReq.StreamOptions != nil {
			t.Fatalf("StreamOptions = %#v, want nil when upstream stream is not forced", oaiReq.StreamOptions)
		}
		if len(oaiReq.Tools) != 1 {
			t.Fatalf("len(Tools) = %d, want 1", len(oaiReq.Tools))
		}
		if !openAIToolChoiceIsNone(oaiReq.ToolChoice) {
			t.Fatalf("ToolChoice = %s, want none", string(oaiReq.ToolChoice))
		}

		return jsonHTTPResponse(`{
			"id":"chatcmpl-gemini-tool-none",
			"model":"gemini-2.5-pro",
			"choices":[{"index":0,"message":{"role":"assistant","content":"Tool use disabled"},"finish_reason":"stop"}],
			"usage":{"prompt_tokens":5,"completion_tokens":3,"total_tokens":8}
		}`), nil
	}))

	reqBody := `{
		"model": "models/gemini-2.5-pro",
		"contents": [{"role":"user","parts":[{"text":"Hi"}]}],
		"tools": [{"functionDeclarations":[{"name":"lookup_weather","parameters":{"type":"object"}}]}],
		"toolConfig": {"functionCallingConfig": {"mode": "NONE"}}
	}`
	req := httptest.NewRequest(http.MethodPost, "/models/models/gemini-2.5-pro:generateContent", strings.NewReader(reqBody))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	handler.HandleGeminiModels(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("StatusCode = %d, want 200: %s", resp.StatusCode, string(body))
	}

	var geminiResp models.GeminiGenerateContentResponse
	if err := json.NewDecoder(resp.Body).Decode(&geminiResp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if geminiResp.UsageMetadata == nil || geminiResp.UsageMetadata.TotalTokenCount != 8 {
		t.Fatalf("UsageMetadata = %#v, want totalTokenCount=8", geminiResp.UsageMetadata)
	}
	if len(geminiResp.Candidates) != 1 || geminiResp.Candidates[0].Content == nil || len(geminiResp.Candidates[0].Content.Parts) != 1 {
		t.Fatalf("Candidates = %#v, want one text candidate", geminiResp.Candidates)
	}
	if got := geminiResp.Candidates[0].Content.Parts[0].Text; got == nil || *got != "Tool use disabled" {
		t.Fatalf("text = %v, want Tool use disabled", got)
	}
}

func TestRunGeminiCountTokensProbeDoesNotMutateBaseRequest(t *testing.T) {
	var calls atomic.Int32
	handler := newRoundTripTestProxyHandler(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		call := calls.Add(1)
		var oaiReq models.OpenAIRequest
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &oaiReq); err != nil {
			t.Fatalf("unmarshal upstream request %d: %v", call, err)
		}

		if oaiReq.Stream == nil || *oaiReq.Stream {
			t.Fatalf("request %d Stream = %v, want false", call, oaiReq.Stream)
		}
		if oaiReq.StreamOptions != nil {
			t.Fatalf("request %d StreamOptions = %#v, want nil", call, oaiReq.StreamOptions)
		}
		if oaiReq.Temperature == nil || *oaiReq.Temperature != 0 {
			t.Fatalf("request %d Temperature = %v, want 0", call, oaiReq.Temperature)
		}

		if call == 1 {
			if oaiReq.MaxCompletionTokens == nil || *oaiReq.MaxCompletionTokens != 1 {
				t.Fatalf("first request MaxCompletionTokens = %v, want 1", oaiReq.MaxCompletionTokens)
			}
			if oaiReq.MaxTokens != nil {
				t.Fatalf("first request MaxTokens = %v, want nil", oaiReq.MaxTokens)
			}
			return &http.Response{
				StatusCode: http.StatusBadRequest,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"max_completion_tokens unsupported"}}`)),
			}, nil
		}

		if call != 2 {
			t.Fatalf("unexpected request %d", call)
		}
		if oaiReq.MaxCompletionTokens != nil {
			t.Fatalf("fallback request MaxCompletionTokens = %v, want nil", oaiReq.MaxCompletionTokens)
		}
		if oaiReq.MaxTokens == nil || *oaiReq.MaxTokens != 1 {
			t.Fatalf("fallback request MaxTokens = %v, want 1", oaiReq.MaxTokens)
		}
		return jsonHTTPResponse(`{
			"id":"chatcmpl-gemini-counttokens",
			"model":"gemini-2.5-pro",
			"choices":[{"index":0,"message":{"role":"assistant","content":"x"},"finish_reason":"length"}],
			"usage":{"prompt_tokens":21,"completion_tokens":1,"total_tokens":22}
		}`), nil
	}))

	originalMaxTokens := 42
	originalTemperature := 0.8
	originalStreamOptions := &models.StreamOptions{IncludeUsage: true}
	baseReq := &models.OpenAIRequest{
		Model: "gemini-2.5-pro",
		Messages: []models.OpenAIMessage{{
			Role:    "user",
			Content: json.RawMessage(`"count these tokens"`),
		}},
		MaxTokens:     &originalMaxTokens,
		Temperature:   &originalTemperature,
		StreamOptions: originalStreamOptions,
	}

	oaiResp, err := handler.runGeminiCountTokensProbe(baseReq)
	if err != nil {
		t.Fatalf("runGeminiCountTokensProbe() error = %v", err)
	}
	if oaiResp == nil || oaiResp.Usage == nil || oaiResp.Usage.TotalTokens != 22 {
		t.Fatalf("probe response = %#v, want totalTokens=22", oaiResp)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("upstream calls = %d, want 2", got)
	}

	if baseReq.Stream != nil {
		t.Fatalf("base Stream = %v, want nil", baseReq.Stream)
	}
	if baseReq.StreamOptions != originalStreamOptions {
		t.Fatalf("base StreamOptions pointer changed: %#v", baseReq.StreamOptions)
	}
	if baseReq.MaxTokens != &originalMaxTokens || *baseReq.MaxTokens != 42 {
		t.Fatalf("base MaxTokens = %v, want original 42", baseReq.MaxTokens)
	}
	if baseReq.MaxCompletionTokens != nil {
		t.Fatalf("base MaxCompletionTokens = %v, want nil", baseReq.MaxCompletionTokens)
	}
	if baseReq.Temperature != &originalTemperature || *baseReq.Temperature != 0.8 {
		t.Fatalf("base Temperature = %v, want original 0.8", baseReq.Temperature)
	}
}

func TestHandleGeminiModelsGenerateContentIgnoresTopKAndThinkingConfig(t *testing.T) {
	handler := newTestProxyHandler(t, func(w http.ResponseWriter, r *http.Request) {
		var oaiReq models.OpenAIRequest
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &oaiReq); err != nil {
			t.Fatalf("unmarshal upstream request: %v", err)
		}

		if oaiReq.Model != "gemini-2.5-pro" {
			t.Errorf("Model = %q, want gemini-2.5-pro", oaiReq.Model)
		}
		if oaiReq.ReasoningEffort != "high" {
			t.Errorf("ReasoningEffort = %q, want high", oaiReq.ReasoningEffort)
		}

		_ = json.NewEncoder(w).Encode(models.OpenAIResponse{
			ID:      "chatcmpl-topk",
			Model:   "gemini-2.5-pro",
			Created: 1234,
			Choices: []models.OpenAIChoice{{
				Index: 0,
				Message: models.OpenAIMessage{
					Role:    "assistant",
					Content: json.RawMessage(`"Ignored topK"`),
				},
				FinishReason: strPtr("stop"),
			}},
			Usage: &models.OpenAIUsage{PromptTokens: 3, CompletionTokens: 2, TotalTokens: 5},
		})
	})

	reqBody := `{
		"contents": [{"role":"user","parts":[{"text":"Reply briefly"}]}],
		"generationConfig": {
			"topK": 64,
			"thinkingConfig": {
				"includeThoughts": true,
				"thinkingBudget": 8192,
				"thinkingLevel": "HIGH"
			}
		}
	}`
	req := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-2.5-pro:generateContent", strings.NewReader(reqBody))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	handler.HandleGeminiModels(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("StatusCode = %d, want 200: %s", resp.StatusCode, string(body))
	}

	var geminiResp models.GeminiGenerateContentResponse
	if err := json.NewDecoder(resp.Body).Decode(&geminiResp); err != nil {
		t.Fatalf("decode response: %v", err)
	}

	if len(geminiResp.Candidates) != 1 || geminiResp.Candidates[0].Content == nil || len(geminiResp.Candidates[0].Content.Parts) != 1 {
		t.Fatalf("unexpected response: %#v", geminiResp)
	}
	text := geminiResp.Candidates[0].Content.Parts[0].Text
	if text == nil || *text != "Ignored topK" {
		t.Errorf("text = %v, want Ignored topK", text)
	}
}

func TestHandleGeminiModelsGenerateContentGeminiCLIDefaults(t *testing.T) {
	handler := newTestProxyHandler(t, func(w http.ResponseWriter, r *http.Request) {
		var oaiReq models.OpenAIRequest
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &oaiReq); err != nil {
			t.Fatalf("unmarshal upstream request: %v", err)
		}

		if oaiReq.Model != "gemini-2.5-pro" {
			t.Errorf("Model = %q, want gemini-2.5-pro", oaiReq.Model)
		}
		if oaiReq.ReasoningEffort != "high" {
			t.Errorf("ReasoningEffort = %q, want high", oaiReq.ReasoningEffort)
		}
		if oaiReq.Stream == nil || !*oaiReq.Stream {
			t.Fatalf("Stream = %v, want true", oaiReq.Stream)
		}
		if oaiReq.StreamOptions == nil || !oaiReq.StreamOptions.IncludeUsage {
			t.Fatalf("StreamOptions = %#v, want include_usage", oaiReq.StreamOptions)
		}
		if len(oaiReq.Tools) != 1 {
			t.Fatalf("len(Tools) = %d, want 1", len(oaiReq.Tools))
		}
		if oaiReq.Tools[0].Function.Name != "lookup_weather" {
			t.Fatalf("tools[0].function.name = %q, want lookup_weather", oaiReq.Tools[0].Function.Name)
		}

		var parameters map[string]interface{}
		if err := json.Unmarshal(oaiReq.Tools[0].Function.Parameters, &parameters); err != nil {
			t.Fatalf("unmarshal tool parameters: %v", err)
		}
		if parameters["type"] != "object" {
			t.Fatalf("tool parameters type = %v, want object", parameters["type"])
		}

		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: {\"id\":\"chatcmpl-cli\",\"model\":\"gemini-2.5-pro\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"CLI defaults accepted\"},\"finish_reason\":null}]}\n\n"))
		_, _ = w.Write([]byte("data: {\"id\":\"chatcmpl-cli\",\"model\":\"gemini-2.5-pro\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":6,\"completion_tokens\":3,\"total_tokens\":9}}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	})

	reqBody := `{
		"contents": [{"role":"user","parts":[{"text":"Look up the weather"}]}],
		"tools": [{
			"functionDeclarations": [{
				"name": "lookup_weather",
				"parametersJsonSchema": {
					"type": "object",
					"properties": {"city": {"type": "string"}},
					"required": ["city"]
				}
			}]
		}],
		"generationConfig": {
			"topK": 64,
			"thinkingConfig": {
				"includeThoughts": true,
				"thinkingBudget": 8192,
				"thinkingLevel": "HIGH"
			}
		}
	}`
	req := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-2.5-pro:generateContent", strings.NewReader(reqBody))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	handler.HandleGeminiModels(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("StatusCode = %d, want 200: %s", resp.StatusCode, string(body))
	}

	var geminiResp models.GeminiGenerateContentResponse
	if err := json.NewDecoder(resp.Body).Decode(&geminiResp); err != nil {
		t.Fatalf("decode response: %v", err)
	}

	if len(geminiResp.Candidates) != 1 || geminiResp.Candidates[0].Content == nil || len(geminiResp.Candidates[0].Content.Parts) != 1 {
		t.Fatalf("unexpected response: %#v", geminiResp)
	}
	text := geminiResp.Candidates[0].Content.Parts[0].Text
	if text == nil || *text != "CLI defaults accepted" {
		t.Errorf("text = %v, want CLI defaults accepted", text)
	}
	if geminiResp.UsageMetadata == nil || geminiResp.UsageMetadata.TotalTokenCount != 9 {
		t.Errorf("UsageMetadata = %#v, want totalTokenCount=9", geminiResp.UsageMetadata)
	}
}

func TestHandleGeminiModelsGenerateContentGemini31Preview(t *testing.T) {
	const model = "gemini-3.1-pro-preview"

	handler := newTestProxyHandler(t, func(w http.ResponseWriter, r *http.Request) {
		var oaiReq models.OpenAIRequest
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &oaiReq); err != nil {
			t.Fatalf("unmarshal upstream request: %v", err)
		}

		if oaiReq.Model != model {
			t.Errorf("Model = %q, want %q", oaiReq.Model, model)
		}
		if len(oaiReq.Messages) != 1 {
			t.Fatalf("len(Messages) = %d, want 1", len(oaiReq.Messages))
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(models.OpenAIResponse{
			ID:      "chatcmpl-g31",
			Object:  "chat.completion",
			Created: 123,
			Model:   model,
			Choices: []models.OpenAIChoice{{
				Index:        0,
				Message:      models.OpenAIMessage{Role: "assistant", Content: json.RawMessage(`"Hi from Gemini 3.1"`)},
				FinishReason: strPtr("stop"),
			}},
			Usage: &models.OpenAIUsage{PromptTokens: 4, CompletionTokens: 6, TotalTokens: 10},
		})
	})

	reqBody := `{
		"model": "models/gemini-3.1-pro-preview",
		"contents": [{"role":"user","parts":[{"text":"Hi"}]}]
	}`
	req := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-3.1-pro-preview:generateContent", strings.NewReader(reqBody))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	handler.HandleGeminiModels(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("StatusCode = %d, want 200: %s", resp.StatusCode, string(body))
	}

	var geminiResp models.GeminiGenerateContentResponse
	if err := json.NewDecoder(resp.Body).Decode(&geminiResp); err != nil {
		t.Fatalf("decode response: %v", err)
	}

	if len(geminiResp.Candidates) != 1 || geminiResp.Candidates[0].Content == nil {
		t.Fatalf("Candidates = %#v, want one candidate with content", geminiResp.Candidates)
	}
	if len(geminiResp.Candidates[0].Content.Parts) != 1 {
		t.Fatalf("len(Parts) = %d, want 1", len(geminiResp.Candidates[0].Content.Parts))
	}
	if geminiResp.Candidates[0].Content.Parts[0].Text == nil || *geminiResp.Candidates[0].Content.Parts[0].Text != "Hi from Gemini 3.1" {
		t.Errorf("text = %v, want Gemini 3.1 assistant text", geminiResp.Candidates[0].Content.Parts[0].Text)
	}
}

func TestHandleGeminiModelsGenerateContentCompressionAlias(t *testing.T) {
	const upstreamModel = "gemini-3-pro-preview"

	handler := newTestProxyHandler(t, func(w http.ResponseWriter, r *http.Request) {
		var oaiReq models.OpenAIRequest
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &oaiReq); err != nil {
			t.Fatalf("unmarshal upstream request: %v", err)
		}

		if oaiReq.Model != upstreamModel {
			t.Errorf("Model = %q, want %q", oaiReq.Model, upstreamModel)
		}
		if len(oaiReq.Messages) != 1 {
			t.Fatalf("len(Messages) = %d, want 1", len(oaiReq.Messages))
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(models.OpenAIResponse{
			ID:      "chatcmpl-compress",
			Object:  "chat.completion",
			Created: 123,
			Model:   upstreamModel,
			Choices: []models.OpenAIChoice{{
				Index:        0,
				Message:      models.OpenAIMessage{Role: "assistant", Content: json.RawMessage(`"Compressed ok"`)},
				FinishReason: strPtr("stop"),
			}},
			Usage: &models.OpenAIUsage{PromptTokens: 4, CompletionTokens: 6, TotalTokens: 10},
		})
	})

	reqBody := `{
		"model": "models/chat-compression-3-pro",
		"contents": [{"role":"user","parts":[{"text":"Hi"}]}]
	}`
	req := httptest.NewRequest(http.MethodPost, "/v1beta/models/chat-compression-3-pro:generateContent", strings.NewReader(reqBody))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	handler.HandleGeminiModels(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("StatusCode = %d, want 200: %s", resp.StatusCode, string(body))
	}

	var geminiResp models.GeminiGenerateContentResponse
	if err := json.NewDecoder(resp.Body).Decode(&geminiResp); err != nil {
		t.Fatalf("decode response: %v", err)
	}

	if len(geminiResp.Candidates) != 1 || geminiResp.Candidates[0].Content == nil {
		t.Fatalf("Candidates = %#v, want one candidate with content", geminiResp.Candidates)
	}
	if len(geminiResp.Candidates[0].Content.Parts) != 1 {
		t.Fatalf("len(Parts) = %d, want 1", len(geminiResp.Candidates[0].Content.Parts))
	}
	if geminiResp.Candidates[0].Content.Parts[0].Text == nil || *geminiResp.Candidates[0].Content.Parts[0].Text != "Compressed ok" {
		t.Errorf("text = %v, want alias-mapped assistant text", geminiResp.Candidates[0].Content.Parts[0].Text)
	}
}

func TestHandleGeminiModelsGenerateContentWithInlineImage(t *testing.T) {
	handler := newTestProxyHandler(t, func(w http.ResponseWriter, r *http.Request) {
		var oaiReq models.OpenAIRequest
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &oaiReq); err != nil {
			t.Fatalf("unmarshal upstream request: %v", err)
		}

		if len(oaiReq.Messages) != 1 {
			t.Fatalf("len(Messages) = %d, want 1", len(oaiReq.Messages))
		}
		if oaiReq.Stream != nil && *oaiReq.Stream {
			t.Fatalf("Stream = %v, want false or nil", oaiReq.Stream)
		}

		var parts []models.OpenAIContentPart
		if err := json.Unmarshal(oaiReq.Messages[0].Content, &parts); err != nil {
			t.Fatalf("unmarshal forwarded content: %v", err)
		}
		if len(parts) != 2 {
			t.Fatalf("len(parts) = %d, want 2", len(parts))
		}
		if parts[0].Type != "text" || parts[0].Text == nil || *parts[0].Text != "Describe this image." {
			t.Errorf("parts[0] = %#v, want text part", parts[0])
		}
		if parts[1].Type != "image_url" || parts[1].ImageURL == nil {
			t.Fatalf("parts[1] = %#v, want image_url part", parts[1])
		}
		if parts[1].ImageURL.URL != "data:image/png;base64,AQID" {
			t.Errorf("parts[1].ImageURL.URL = %q, want data URL", parts[1].ImageURL.URL)
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(models.OpenAIResponse{
			ID:      "chatcmpl-img",
			Object:  "chat.completion",
			Created: 123,
			Model:   "gemini-2.5-pro",
			Choices: []models.OpenAIChoice{{
				Index:        0,
				Message:      models.OpenAIMessage{Role: "assistant", Content: json.RawMessage(`"Looks like a tiny sample image."`)},
				FinishReason: strPtr("stop"),
			}},
			Usage: &models.OpenAIUsage{PromptTokens: 14, CompletionTokens: 7, TotalTokens: 21},
		})
	})

	reqBody := `{
		"contents": [{
			"role": "user",
			"parts": [
				{"text":"Describe this image."},
				{"inlineData":{"mimeType":"image/png","data":"AQID"}}
			]
		}]
	}`
	req := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-2.5-pro:generateContent", strings.NewReader(reqBody))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	handler.HandleGeminiModels(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("StatusCode = %d, want 200: %s", resp.StatusCode, string(body))
	}

	var geminiResp models.GeminiGenerateContentResponse
	if err := json.NewDecoder(resp.Body).Decode(&geminiResp); err != nil {
		t.Fatalf("decode response: %v", err)
	}

	if len(geminiResp.Candidates) != 1 || geminiResp.Candidates[0].Content == nil {
		t.Fatalf("Candidates = %#v, want one candidate with content", geminiResp.Candidates)
	}
	if len(geminiResp.Candidates[0].Content.Parts) != 1 {
		t.Fatalf("len(Parts) = %d, want 1", len(geminiResp.Candidates[0].Content.Parts))
	}
	if geminiResp.Candidates[0].Content.Parts[0].Text == nil || *geminiResp.Candidates[0].Content.Parts[0].Text != "Looks like a tiny sample image." {
		t.Errorf("text = %v, want translated assistant text", geminiResp.Candidates[0].Content.Parts[0].Text)
	}
}

func TestHandleGeminiModelsGenerateContentAggregatesMultipleToolCalls(t *testing.T) {
	handler := newTestProxyHandler(t, func(w http.ResponseWriter, r *http.Request) {
		var oaiReq models.OpenAIRequest
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &oaiReq); err != nil {
			t.Fatalf("unmarshal upstream request: %v", err)
		}

		if oaiReq.Stream == nil || !*oaiReq.Stream {
			t.Fatalf("Stream = %v, want true", oaiReq.Stream)
		}
		if oaiReq.StreamOptions == nil || !oaiReq.StreamOptions.IncludeUsage {
			t.Fatalf("StreamOptions = %#v, want include_usage", oaiReq.StreamOptions)
		}
		if len(oaiReq.Tools) != 1 {
			t.Fatalf("len(Tools) = %d, want 1", len(oaiReq.Tools))
		}

		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: {\"id\":\"chatcmpl-agg\",\"model\":\"gemini-2.5-pro\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"I'll check both.\"},\"finish_reason\":null}]}\n\n"))
		_, _ = w.Write([]byte("data: {\"id\":\"chatcmpl-agg\",\"model\":\"gemini-2.5-pro\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"id\":\"call_left\",\"index\":0,\"type\":\"function\",\"function\":{\"name\":\"read_file\",\"arguments\":\"\"}}]},\"finish_reason\":null}]}\n\n"))
		_, _ = w.Write([]byte("data: {\"id\":\"chatcmpl-agg\",\"model\":\"gemini-2.5-pro\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"{\\\"file_path\\\":\\\"left.txt\\\"}\"}}]},\"finish_reason\":null}]}\n\n"))
		_, _ = w.Write([]byte("data: {\"id\":\"chatcmpl-agg\",\"model\":\"gemini-2.5-pro\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"id\":\"call_right\",\"index\":1,\"type\":\"function\",\"function\":{\"name\":\"read_file\",\"arguments\":\"\"}}]},\"finish_reason\":null}]}\n\n"))
		_, _ = w.Write([]byte("data: {\"id\":\"chatcmpl-agg\",\"model\":\"gemini-2.5-pro\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":1,\"function\":{\"arguments\":\"{\\\"file_path\\\":\\\"right.txt\\\"}\"}}]},\"finish_reason\":null}]}\n\n"))
		_, _ = w.Write([]byte("data: {\"id\":\"chatcmpl-agg\",\"model\":\"gemini-2.5-pro\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}],\"usage\":{\"prompt_tokens\":21,\"completion_tokens\":9,\"total_tokens\":30}}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	})

	reqBody := `{
		"contents": [{"role":"user","parts":[{"text":"Read left.txt and right.txt"}]}],
		"tools": [{"functionDeclarations":[{"name":"read_file","parameters":{"type":"object","properties":{"file_path":{"type":"string"}},"required":["file_path"]}}]}]
	}`
	req := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-2.5-pro:generateContent", strings.NewReader(reqBody))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	handler.HandleGeminiModels(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("StatusCode = %d, want 200: %s", resp.StatusCode, string(body))
	}

	var geminiResp models.GeminiGenerateContentResponse
	if err := json.NewDecoder(resp.Body).Decode(&geminiResp); err != nil {
		t.Fatalf("decode response: %v", err)
	}

	if len(geminiResp.Candidates) != 1 {
		t.Fatalf("len(Candidates) = %d, want 1", len(geminiResp.Candidates))
	}
	candidate := geminiResp.Candidates[0]
	if candidate.Content == nil {
		t.Fatal("Content = nil, want non-nil")
	}
	if candidate.Content.Role != "model" {
		t.Fatalf("Role = %q, want model", candidate.Content.Role)
	}
	if len(candidate.Content.Parts) != 3 {
		t.Fatalf("len(Parts) = %d, want 3", len(candidate.Content.Parts))
	}
	if candidate.Content.Parts[0].Text == nil || *candidate.Content.Parts[0].Text != "I'll check both." {
		t.Fatalf("text part = %v, want I'll check both.", candidate.Content.Parts[0].Text)
	}
	if candidate.Content.Parts[1].FunctionCall == nil || candidate.Content.Parts[1].FunctionCall.Name != "read_file" {
		t.Fatalf("first functionCall = %#v, want read_file", candidate.Content.Parts[1].FunctionCall)
	}
	if candidate.Content.Parts[1].FunctionCall.ID != "call_left" {
		t.Fatalf("first functionCall.id = %q, want call_left", candidate.Content.Parts[1].FunctionCall.ID)
	}
	if candidate.Content.Parts[2].FunctionCall == nil || candidate.Content.Parts[2].FunctionCall.Name != "read_file" {
		t.Fatalf("second functionCall = %#v, want read_file", candidate.Content.Parts[2].FunctionCall)
	}
	if candidate.Content.Parts[2].FunctionCall.ID != "call_right" {
		t.Fatalf("second functionCall.id = %q, want call_right", candidate.Content.Parts[2].FunctionCall.ID)
	}

	var leftArgs map[string]string
	if err := json.Unmarshal(candidate.Content.Parts[1].FunctionCall.Args, &leftArgs); err != nil {
		t.Fatalf("unmarshal first functionCall args: %v", err)
	}
	if leftArgs["file_path"] != "left.txt" {
		t.Errorf("left file_path = %q, want left.txt", leftArgs["file_path"])
	}

	var rightArgs map[string]string
	if err := json.Unmarshal(candidate.Content.Parts[2].FunctionCall.Args, &rightArgs); err != nil {
		t.Fatalf("unmarshal second functionCall args: %v", err)
	}
	if rightArgs["file_path"] != "right.txt" {
		t.Errorf("right file_path = %q, want right.txt", rightArgs["file_path"])
	}

	if candidate.FinishReason != "STOP" {
		t.Errorf("FinishReason = %q, want STOP", candidate.FinishReason)
	}
	if geminiResp.UsageMetadata == nil || geminiResp.UsageMetadata.TotalTokenCount != 30 {
		t.Errorf("UsageMetadata = %#v, want totalTokenCount=30", geminiResp.UsageMetadata)
	}
}

func TestHandleGeminiModelsStreamGenerateContent(t *testing.T) {
	handler := newTestProxyHandler(t, func(w http.ResponseWriter, r *http.Request) {
		var oaiReq models.OpenAIRequest
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &oaiReq); err != nil {
			t.Fatalf("unmarshal upstream request: %v", err)
		}

		if oaiReq.Stream == nil || !*oaiReq.Stream {
			t.Fatalf("Stream = %v, want true", oaiReq.Stream)
		}
		if oaiReq.StreamOptions == nil || !oaiReq.StreamOptions.IncludeUsage {
			t.Fatalf("StreamOptions = %#v, want include_usage", oaiReq.StreamOptions)
		}
		if len(oaiReq.Tools) != 1 {
			t.Fatalf("len(Tools) = %d, want 1", len(oaiReq.Tools))
		}

		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: {\"id\":\"chatcmpl-stream\",\"model\":\"gemini-2.5-pro\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"id\":\"call_secret\",\"index\":0,\"type\":\"function\",\"function\":{\"name\":\"read_file\",\"arguments\":\"\"}}]},\"finish_reason\":null}]}\n\n"))
		_, _ = w.Write([]byte("data: {\"id\":\"chatcmpl-stream\",\"model\":\"gemini-2.5-pro\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"{\\\"file_path\\\":\\\"secret.txt\\\"}\"}}]},\"finish_reason\":null}]}\n\n"))
		_, _ = w.Write([]byte("data: {\"id\":\"chatcmpl-stream\",\"model\":\"gemini-2.5-pro\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}],\"usage\":{\"prompt_tokens\":12,\"completion_tokens\":4,\"total_tokens\":16}}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	})

	reqBody := `{
		"contents": [{"role":"user","parts":[{"text":"Read secret.txt"}]}],
		"tools": [{"functionDeclarations":[{"name":"read_file","parameters":{"type":"object","properties":{"file_path":{"type":"string"}},"required":["file_path"]}}]}]
	}`
	req := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-2.5-pro:streamGenerateContent", strings.NewReader(reqBody))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	handler.HandleGeminiModels(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("StatusCode = %d, want 200: %s", resp.StatusCode, string(body))
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("Content-Type = %q, want text/event-stream", ct)
	}

	body, _ := io.ReadAll(resp.Body)
	frames := parseGeminiSSEFrames(string(body))
	if len(frames) != 2 {
		t.Fatalf("len(frames) = %d, want 2\nraw:\n%s", len(frames), string(body))
	}

	var functionFrame models.GeminiGenerateContentResponse
	if err := json.Unmarshal([]byte(frames[0]), &functionFrame); err != nil {
		t.Fatalf("unmarshal function frame: %v", err)
	}
	if len(functionFrame.Candidates) != 1 || functionFrame.Candidates[0].Content == nil {
		t.Fatalf("function frame = %#v, want one candidate with content", functionFrame)
	}
	if len(functionFrame.Candidates[0].Content.Parts) != 1 {
		t.Fatalf("len(functionFrame parts) = %d, want 1", len(functionFrame.Candidates[0].Content.Parts))
	}
	if functionFrame.Candidates[0].Content.Parts[0].FunctionCall == nil {
		t.Fatalf("function part = %#v, want functionCall", functionFrame.Candidates[0].Content.Parts[0])
	}
	if functionFrame.Candidates[0].Content.Parts[0].FunctionCall.ID != "call_secret" {
		t.Errorf("functionCall.ID = %q, want call_secret", functionFrame.Candidates[0].Content.Parts[0].FunctionCall.ID)
	}
	if functionFrame.Candidates[0].Content.Parts[0].FunctionCall.Name != "read_file" {
		t.Errorf("functionCall.Name = %q, want read_file", functionFrame.Candidates[0].Content.Parts[0].FunctionCall.Name)
	}

	var args map[string]string
	if err := json.Unmarshal(functionFrame.Candidates[0].Content.Parts[0].FunctionCall.Args, &args); err != nil {
		t.Fatalf("unmarshal functionCall args: %v", err)
	}
	if args["file_path"] != "secret.txt" {
		t.Errorf("file_path = %q, want secret.txt", args["file_path"])
	}

	var tail models.GeminiGenerateContentResponse
	if err := json.Unmarshal([]byte(frames[1]), &tail); err != nil {
		t.Fatalf("unmarshal tail frame: %v", err)
	}
	if tail.Candidates[0].FinishReason != "STOP" {
		t.Errorf("FinishReason = %q, want STOP", tail.Candidates[0].FinishReason)
	}
	if tail.UsageMetadata == nil || tail.UsageMetadata.TotalTokenCount != 16 {
		t.Errorf("UsageMetadata = %#v, want totalTokenCount=16", tail.UsageMetadata)
	}
}

func TestHandleGeminiModelsPost200StreamErrorMatrix(t *testing.T) {
	failures := []struct {
		name        string
		upstreamSSE string
		wantCode    int
		wantStatus  string
		wantMessage string
	}{
		{
			name:        "rate limit",
			upstreamSSE: "data: {\"error\":{\"type\":\"rate_limit_error\",\"code\":\"too_many_requests\",\"message\":\"slow down\"}}\n\n",
			wantCode:    http.StatusTooManyRequests,
			wantStatus:  "RESOURCE_EXHAUSTED",
			wantMessage: "slow down",
		},
		{
			name:        "overload",
			upstreamSSE: "event: error\ndata: {\"error\":{\"type\":\"overloaded_error\",\"code\":\"model_overloaded\",\"message\":\"capacity exhausted\"}}\n\n",
			wantCode:    http.StatusServiceUnavailable,
			wantStatus:  "UNAVAILABLE",
			wantMessage: "capacity exhausted",
		},
		{
			name:        "missing done",
			upstreamSSE: "data: {\"id\":\"chatcmpl-truncated\",\"model\":\"gemini-2.5-pro\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"partial\"},\"finish_reason\":null}]}\n\n",
			wantCode:    http.StatusBadGateway,
			wantStatus:  "UNAVAILABLE",
			wantMessage: "before [DONE]",
		},
		{
			name:        "negative tool call index",
			upstreamSSE: "data: {\"id\":\"chatcmpl-negative\",\"model\":\"gemini-2.5-pro\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"id\":\"call_negative\",\"index\":-1,\"type\":\"function\",\"function\":{\"name\":\"bad_call\",\"arguments\":\"{}\"}}]},\"finish_reason\":null}]}\n\ndata: [DONE]\n\n",
			wantCode:    http.StatusBadGateway,
			wantStatus:  "UNAVAILABLE",
			wantMessage: "tool call index -1",
		},
	}

	modes := []struct {
		name             string
		action           string
		requestBody      string
		wantHTTPStatusFn func(int) int
		streamedResponse bool
	}{
		{
			name:             "streamGenerateContent",
			action:           "streamGenerateContent",
			requestBody:      `{"contents":[{"role":"user","parts":[{"text":"Hi"}]}]}`,
			wantHTTPStatusFn: func(int) int { return http.StatusOK },
			streamedResponse: true,
		},
		{
			name:        "forced streaming generateContent",
			action:      "generateContent",
			requestBody: `{"contents":[{"role":"user","parts":[{"text":"Hi"}]}],"tools":[{"functionDeclarations":[{"name":"lookup_weather","parameters":{"type":"object"}}]}]}`,
			wantHTTPStatusFn: func(semanticStatus int) int {
				return semanticStatus
			},
		},
	}

	for _, mode := range modes {
		for _, failure := range failures {
			t.Run(mode.name+"/"+failure.name, func(t *testing.T) {
				handler := newTestProxyHandler(t, func(w http.ResponseWriter, r *http.Request) {
					var oaiReq models.OpenAIRequest
					body, _ := io.ReadAll(r.Body)
					if err := json.Unmarshal(body, &oaiReq); err != nil {
						t.Fatalf("unmarshal upstream request: %v", err)
					}
					if oaiReq.Stream == nil || !*oaiReq.Stream {
						t.Fatalf("Stream = %v, want true", oaiReq.Stream)
					}

					w.Header().Set("Content-Type", "text/event-stream")
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(failure.upstreamSSE))
				})

				req := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-2.5-pro:"+mode.action, strings.NewReader(mode.requestBody))
				req.Header.Set("Content-Type", "application/json")
				w := httptest.NewRecorder()

				handler.HandleGeminiModels(w, req)

				resp := w.Result()
				wantHTTPStatus := mode.wantHTTPStatusFn(failure.wantCode)
				if resp.StatusCode != wantHTTPStatus {
					t.Errorf("StatusCode = %d, want %d; body=%s", resp.StatusCode, wantHTTPStatus, w.Body.String())
				}

				var errResp models.GeminiErrorResponse
				if mode.streamedResponse {
					frames := parseGeminiSSEFrames(w.Body.String())
					if len(frames) == 0 {
						t.Fatalf("stream response has no frames: %q", w.Body.String())
					}
					if err := json.Unmarshal([]byte(frames[len(frames)-1]), &errResp); err != nil {
						t.Fatalf("decode final SSE error frame: %v", err)
					}
				} else if err := json.NewDecoder(resp.Body).Decode(&errResp); err != nil {
					t.Fatalf("decode JSON error response: %v", err)
				}

				if errResp.Error.Code != failure.wantCode {
					t.Errorf("Error.Code = %d, want %d", errResp.Error.Code, failure.wantCode)
				}
				if errResp.Error.Status != failure.wantStatus {
					t.Errorf("Error.Status = %q, want %q", errResp.Error.Status, failure.wantStatus)
				}
				if !strings.Contains(errResp.Error.Message, failure.wantMessage) {
					t.Errorf("Error.Message = %q, want substring %q", errResp.Error.Message, failure.wantMessage)
				}
			})
		}
	}
}

func TestHandleGeminiModelsCountTokensRejectsIneligibleExplicitRoute(t *testing.T) {
	var upstreamCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		upstreamCalls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(upstream.Close)

	handler, err := NewProxyHandler(
		auth.NewTestAuthenticator("test-token"),
		logger.NewWithWriter(logger.LevelError, io.Discard),
		WithProvidersConfig(ProvidersConfig{
			SchemaVersion: ProvidersConfigSchemaVersion2,
			StateBindings: &StateBindingsConfig{Mode: "memory"},
			Providers: []ProviderConfig{{
				ID:       "anthropic",
				Type:     string(providerTypeAnthropicCompatible),
				Default:  true,
				BaseURL:  upstream.URL,
				AuthType: string(providerAuthTypeNone),
			}},
			ModelRoutes: []ModelRouteConfig{{
				ID:        "messages-route",
				PublicID:  "public-model",
				Endpoints: []string{providerEndpointMessages},
				Targets: []ModelRouteTargetConfig{{
					ID:            "primary",
					Provider:      "anthropic",
					UpstreamModel: "physical-model",
				}},
			}},
		}),
	)
	if err != nil {
		t.Fatalf("NewProxyHandler() error = %v", err)
	}
	t.Cleanup(handler.BeginShutdown)

	ctx, summary := WithRequestSummary(context.Background())
	req := httptest.NewRequest(http.MethodPost, "/v1beta/models/public-model:countTokens", strings.NewReader(`{
		"contents": [{"role":"user","parts":[{"text":"Count this"}]}]
	}`)).WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	handler.HandleGeminiModels(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("StatusCode = %d, want 400; body=%s", resp.StatusCode, w.Body.String())
	}

	var errResp models.GeminiErrorResponse
	if err := json.NewDecoder(resp.Body).Decode(&errResp); err != nil {
		t.Fatalf("decode Gemini error response: %v", err)
	}
	if errResp.Error.Code != http.StatusBadRequest {
		t.Errorf("Error.Code = %d, want 400", errResp.Error.Code)
	}
	if errResp.Error.Status != "INVALID_ARGUMENT" {
		t.Errorf("Error.Status = %q, want INVALID_ARGUMENT", errResp.Error.Status)
	}
	if !strings.Contains(errResp.Error.Message, `model "public-model" does not support /chat/completions`) {
		t.Errorf("Error.Message = %q, want unsupported endpoint detail", errResp.Error.Message)
	}
	if got := upstreamCalls.Load(); got != 0 {
		t.Fatalf("upstream calls = %d, want 0", got)
	}
	assertExplicitAdmissionOperationID(t, w, summary, "messages-route")
}

func newGeminiCountTokensRouteTestHandler(t testing.TB, providers []ProviderConfig, targets []ModelRouteTargetConfig, routing ModelRouteRoutingConfig) *ProxyHandler {
	t.Helper()
	h, err := NewProxyHandler(
		auth.NewTestAuthenticator("test-token"),
		logger.NewWithWriter(logger.LevelError, io.Discard),
		WithProvidersConfig(ProvidersConfig{
			SchemaVersion: ProvidersConfigSchemaVersion2,
			StateBindings: &StateBindingsConfig{Mode: "memory"},
			Providers:     providers,
			ModelRoutes: []ModelRouteConfig{{
				ID:        "gemini-count-route",
				PublicID:  "public-model",
				Endpoints: []string{providerEndpointChatCompletions},
				Targets:   targets,
				Routing:   routing,
			}},
		}),
	)
	if err != nil {
		t.Fatalf("NewProxyHandler() error = %v", err)
	}
	t.Cleanup(h.BeginShutdown)
	return h
}

func TestHandleGeminiModelsCountTokensRouteCacheTracksFailoverTargetAndPrimaryRecovery(t *testing.T) {
	var primaryCalls, secondaryCalls atomic.Int32
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		call := primaryCalls.Add(1)
		var request models.OpenAIRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode primary request: %v", err)
		} else if request.Model != "physical-primary" {
			t.Errorf("primary model = %q, want physical-primary", request.Model)
		}
		if call == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"message":"primary quota","type":"rate_limit_error","code":"rate_limit_exceeded"}}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(models.OpenAIResponse{
			ID:      "chatcmpl-primary",
			Object:  "chat.completion",
			Model:   "physical-primary",
			Choices: []models.OpenAIChoice{{Index: 0, Message: models.OpenAIMessage{Role: "assistant", Content: json.RawMessage(`"ok"`)}}},
			Usage:   &models.OpenAIUsage{PromptTokens: 11, CompletionTokens: 1, TotalTokens: 12},
		})
	}))
	t.Cleanup(primary.Close)

	secondary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secondaryCalls.Add(1)
		var request models.OpenAIRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode secondary request: %v", err)
		} else if request.Model != "physical-secondary" {
			t.Errorf("secondary model = %q, want physical-secondary", request.Model)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(models.OpenAIResponse{
			ID:      "chatcmpl-secondary",
			Object:  "chat.completion",
			Model:   "physical-secondary",
			Choices: []models.OpenAIChoice{{Index: 0, Message: models.OpenAIMessage{Role: "assistant", Content: json.RawMessage(`"ok"`)}}},
			Usage:   &models.OpenAIUsage{PromptTokens: 29, CompletionTokens: 1, TotalTokens: 30},
		})
	}))
	t.Cleanup(secondary.Close)

	handler := newGeminiCountTokensRouteTestHandler(t,
		[]ProviderConfig{
			{ID: "primary", Type: string(providerTypeOpenAICompatible), Default: true, BaseURL: primary.URL, AuthType: "none"},
			{ID: "secondary", Type: string(providerTypeOpenAICompatible), BaseURL: secondary.URL, AuthType: "none"},
		},
		[]ModelRouteTargetConfig{
			{ID: "target-primary", Provider: "primary", UpstreamModel: "physical-primary"},
			{ID: "target-secondary", Provider: "secondary", UpstreamModel: "physical-secondary"},
		},
		ModelRouteRoutingConfig{Mode: string(routeModePriorityFailover), MaxTargetAttempts: 2, MaxUpstreamSends: 2},
	)

	requestBody := `{"contents":[{"role":"user","parts":[{"text":"count the recovered route"}]}]}`
	countTokens := func() int {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/v1beta/models/public-model:countTokens", strings.NewReader(requestBody))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		handler.HandleGeminiModels(w, req)
		resp := w.Result()
		if resp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(resp.Body)
			t.Fatalf("StatusCode = %d, want 200: %s", resp.StatusCode, body)
		}
		var result models.GeminiCountTokensResponse
		if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
			t.Fatalf("decode countTokens response: %v", err)
		}
		return result.TotalTokens
	}

	if got := countTokens(); got != 29 {
		t.Fatalf("failover TotalTokens = %d, want secondary count 29", got)
	}
	if got := countTokens(); got != 11 {
		t.Fatalf("recovered TotalTokens = %d, want primary count 11", got)
	}

	handler.geminiCounts.mu.RLock()
	cacheEntries := len(handler.geminiCounts.entries)
	handler.geminiCounts.mu.RUnlock()
	if cacheEntries != 2 {
		t.Fatalf("countTokens cache entries = %d, want distinct primary and secondary entries", cacheEntries)
	}

	if got := countTokens(); got != 11 {
		t.Fatalf("primary cache hit TotalTokens = %d, want 11", got)
	}
	if primaryCalls.Load() != 2 || secondaryCalls.Load() != 1 {
		t.Fatalf("upstream calls primary=%d secondary=%d, want 2/1", primaryCalls.Load(), secondaryCalls.Load())
	}
}

func TestGeminiCountTokensRouteCacheKeySeparatesTargets(t *testing.T) {
	route := &modelRoute{
		public: publicModelContract{id: "public-model", routeID: "route-id"},
		targets: []targetBinding{
			{id: "primary", provider: &providerRuntime{id: "provider-a"}, upstreamModel: "model-a"},
			{id: "secondary", provider: &providerRuntime{id: "provider-b"}, upstreamModel: "model-b"},
		},
	}
	primaryKey, ok := geminiCountTokensRouteCacheKey("request-key", route, "primary")
	if !ok {
		t.Fatal("primary cache key was not generated")
	}
	secondaryKey, ok := geminiCountTokensRouteCacheKey("request-key", route, "secondary")
	if !ok {
		t.Fatal("secondary cache key was not generated")
	}
	if primaryKey == secondaryKey {
		t.Fatalf("explicit route target cache keys collided: %q", primaryKey)
	}
	repeatedPrimaryKey, ok := geminiCountTokensRouteCacheKey("request-key", route, "primary")
	if !ok || repeatedPrimaryKey != primaryKey {
		t.Fatalf("primary cache key = %q, %v; want stable %q", repeatedPrimaryKey, ok, primaryKey)
	}
	otherRoute := *route
	otherRoute.public.routeID = "other-route-id"
	otherRouteKey, ok := geminiCountTokensRouteCacheKey("request-key", &otherRoute, "primary")
	if !ok {
		t.Fatal("other route cache key was not generated")
	}
	if otherRouteKey == primaryKey {
		t.Fatalf("explicit route cache keys collided across routes: %q", primaryKey)
	}
}

func TestHandleGeminiModelsCountTokensExplicitRouteCacheHitHasOperationIDAndSuppressesStats(t *testing.T) {
	var upstreamCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		var request models.OpenAIRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode upstream request: %v", err)
		} else if request.Model != "physical-model" {
			t.Errorf("upstream model = %q, want physical-model", request.Model)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(models.OpenAIResponse{
			ID:      "chatcmpl-count",
			Object:  "chat.completion",
			Model:   "physical-model",
			Choices: []models.OpenAIChoice{{Index: 0, Message: models.OpenAIMessage{Role: "assistant", Content: json.RawMessage(`"ok"`)}}},
			Usage:   &models.OpenAIUsage{PromptTokens: 7, CompletionTokens: 1, TotalTokens: 8},
		})
	}))
	t.Cleanup(upstream.Close)

	handler := newGeminiCountTokensRouteTestHandler(t,
		[]ProviderConfig{{ID: "upstream", Type: string(providerTypeOpenAICompatible), Default: true, BaseURL: upstream.URL, AuthType: "none"}},
		[]ModelRouteTargetConfig{{ID: "target-upstream", Provider: "upstream", UpstreamModel: "physical-model"}},
		ModelRouteRoutingConfig{Mode: string(routeModePrimaryOnly), MaxTargetAttempts: 1, MaxUpstreamSends: 1},
	)

	requestBody := `{"contents":[{"role":"user","parts":[{"text":"count cached route"}]}]}`
	operationIDs := make([]string, 0, 2)
	for i := 0; i < 2; i++ {
		ctx, summary := WithRequestSummary(context.Background())
		req := httptest.NewRequest(http.MethodPost, "/v1beta/models/public-model:countTokens", strings.NewReader(requestBody)).WithContext(ctx)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		handler.HandleGeminiModels(w, req)

		if w.Code != http.StatusOK {
			t.Fatalf("iteration %d status = %d, want 200; body=%s", i, w.Code, w.Body.String())
		}
		operationID := w.Header().Get("X-Vekil-Request-ID")
		if operationID == "" || operationID != summary.OperationID() {
			t.Fatalf("iteration %d request ID = %q, summary operation = %q", i, operationID, summary.OperationID())
		}
		operationIDs = append(operationIDs, operationID)
		if summary.RouteID() != "gemini-count-route" || summary.UpstreamSendCount() != 0 || summary.TargetSwitchCount() != 0 || summary.RouteExhausted() {
			t.Fatalf("iteration %d summary route=%q sends=%d switches=%d exhausted=%v, want suppressed route stats",
				i, summary.RouteID(), summary.UpstreamSendCount(), summary.TargetSwitchCount(), summary.RouteExhausted())
		}
	}
	if operationIDs[0] == operationIDs[1] {
		t.Fatalf("cache hit reused operation ID %q", operationIDs[0])
	}
	if upstreamCalls.Load() != 1 {
		t.Fatalf("upstream calls = %d, want 1 after cache hit", upstreamCalls.Load())
	}
	assertNoRouteAttemptStats(t, handler)
}

func TestHandleGeminiModelsCountTokensLegacyCacheBehavior(t *testing.T) {
	var upstreamCalls atomic.Int32
	handler := newTestProxyHandler(t, func(w http.ResponseWriter, _ *http.Request) {
		upstreamCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(models.OpenAIResponse{
			ID:      "chatcmpl-legacy-count",
			Object:  "chat.completion",
			Model:   "gemini-2.5-pro",
			Choices: []models.OpenAIChoice{{Index: 0, Message: models.OpenAIMessage{Role: "assistant", Content: json.RawMessage(`"ok"`)}}},
			Usage:   &models.OpenAIUsage{PromptTokens: 13, CompletionTokens: 1, TotalTokens: 14},
		})
	})

	requestBody := `{"contents":[{"role":"user","parts":[{"text":"count legacy cache"}]}]}`
	for i := 0; i < 2; i++ {
		req := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-2.5-pro:countTokens", strings.NewReader(requestBody))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		handler.HandleGeminiModels(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("iteration %d status = %d, want 200; body=%s", i, w.Code, w.Body.String())
		}
		if got := w.Header().Get("X-Vekil-Request-ID"); got != "" {
			t.Fatalf("iteration %d legacy request ID = %q, want empty", i, got)
		}
		var result models.GeminiCountTokensResponse
		if err := json.NewDecoder(w.Body).Decode(&result); err != nil {
			t.Fatalf("iteration %d decode countTokens response: %v", i, err)
		}
		if result.TotalTokens != 13 {
			t.Fatalf("iteration %d TotalTokens = %d, want 13", i, result.TotalTokens)
		}
	}
	if upstreamCalls.Load() != 1 {
		t.Fatalf("upstream calls = %d, want 1 after legacy cache hit", upstreamCalls.Load())
	}
}

func TestHandleGeminiModelsCountTokensFallbackAndCache(t *testing.T) {
	callCount := 0
	handler := newTestProxyHandler(t, func(w http.ResponseWriter, r *http.Request) {
		callCount++

		var oaiReq models.OpenAIRequest
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &oaiReq); err != nil {
			t.Fatalf("unmarshal upstream request: %v", err)
		}

		if oaiReq.Stream == nil || *oaiReq.Stream {
			t.Fatalf("Stream = %v, want false", oaiReq.Stream)
		}
		if oaiReq.Temperature == nil || *oaiReq.Temperature != 0 {
			t.Fatalf("Temperature = %v, want 0", oaiReq.Temperature)
		}
		if len(oaiReq.Tools) != 1 {
			t.Fatalf("len(Tools) = %d, want 1", len(oaiReq.Tools))
		}

		switch callCount {
		case 1:
			if oaiReq.MaxCompletionTokens == nil || *oaiReq.MaxCompletionTokens != 1 {
				t.Fatalf("MaxCompletionTokens = %v, want 1", oaiReq.MaxCompletionTokens)
			}
			if oaiReq.MaxTokens != nil {
				t.Fatalf("MaxTokens = %v, want nil", oaiReq.MaxTokens)
			}
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"max_completion_tokens unsupported"}`))
		case 2:
			if oaiReq.MaxCompletionTokens != nil {
				t.Fatalf("MaxCompletionTokens = %v, want nil", oaiReq.MaxCompletionTokens)
			}
			if oaiReq.MaxTokens == nil || *oaiReq.MaxTokens != 1 {
				t.Fatalf("MaxTokens = %v, want 1", oaiReq.MaxTokens)
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(models.OpenAIResponse{
				ID:      "chatcmpl-456",
				Object:  "chat.completion",
				Created: 123,
				Model:   "gemini-2.5-pro",
				Choices: []models.OpenAIChoice{{
					Index:        0,
					Message:      models.OpenAIMessage{Role: "assistant", Content: json.RawMessage(`"ok"`)},
					FinishReason: strPtr("stop"),
				}},
				Usage: &models.OpenAIUsage{PromptTokens: 17, CompletionTokens: 1, TotalTokens: 18},
			})
		default:
			t.Fatalf("unexpected upstream call %d", callCount)
		}
	})

	reqBody := `{
		"contents": [{"role":"user","parts":[{"text":"Count this"}]}],
		"tools": [{"functionDeclarations":[{"name":"lookup_weather","parameters":{"type":"object","properties":{"city":{"type":"string"}}}}]}]
	}`

	for i := 0; i < 2; i++ {
		req := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-2.5-pro:countTokens", strings.NewReader(reqBody))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()

		handler.HandleGeminiModels(w, req)

		resp := w.Result()
		if resp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(resp.Body)
			t.Fatalf("iteration %d StatusCode = %d, want 200: %s", i, resp.StatusCode, string(body))
		}

		var countResp models.GeminiCountTokensResponse
		if err := json.NewDecoder(resp.Body).Decode(&countResp); err != nil {
			t.Fatalf("decode countTokens response: %v", err)
		}
		if countResp.TotalTokens != 17 {
			t.Errorf("iteration %d TotalTokens = %d, want 17", i, countResp.TotalTokens)
		}
		if len(countResp.PromptTokensDetails) != 1 || countResp.PromptTokensDetails[0].Modality != "TEXT" {
			t.Errorf("iteration %d PromptTokensDetails = %#v, want TEXT detail", i, countResp.PromptTokensDetails)
		}
	}

	if callCount != 2 {
		t.Fatalf("upstream callCount = %d, want 2", callCount)
	}
}

func TestHandleGeminiModelsCountTokensWithInlineImageOmitsPromptDetails(t *testing.T) {
	handler := newTestProxyHandler(t, func(w http.ResponseWriter, r *http.Request) {
		var oaiReq models.OpenAIRequest
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &oaiReq); err != nil {
			t.Fatalf("unmarshal upstream request: %v", err)
		}

		if len(oaiReq.Messages) != 1 {
			t.Fatalf("len(Messages) = %d, want 1", len(oaiReq.Messages))
		}
		var parts []models.OpenAIContentPart
		if err := json.Unmarshal(oaiReq.Messages[0].Content, &parts); err != nil {
			t.Fatalf("unmarshal forwarded content: %v", err)
		}
		if len(parts) != 2 {
			t.Fatalf("len(parts) = %d, want 2", len(parts))
		}
		if parts[1].Type != "image_url" || parts[1].ImageURL == nil {
			t.Fatalf("parts[1] = %#v, want image_url part", parts[1])
		}
		if oaiReq.Stream == nil || *oaiReq.Stream {
			t.Fatalf("Stream = %v, want false", oaiReq.Stream)
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(models.OpenAIResponse{
			ID:      "chatcmpl-789",
			Object:  "chat.completion",
			Created: 123,
			Model:   "gemini-2.5-pro",
			Choices: []models.OpenAIChoice{{
				Index:        0,
				Message:      models.OpenAIMessage{Role: "assistant", Content: json.RawMessage(`"ok"`)},
				FinishReason: strPtr("stop"),
			}},
			Usage: &models.OpenAIUsage{PromptTokens: 23, CompletionTokens: 1, TotalTokens: 24},
		})
	})

	reqBody := `{
		"contents": [{
			"role": "user",
			"parts": [
				{"text":"Count this image."},
				{"inlineData":{"mimeType":"image/png","data":"AQID"}}
			]
		}]
	}`
	req := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-2.5-pro:countTokens", strings.NewReader(reqBody))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	handler.HandleGeminiModels(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("StatusCode = %d, want 200: %s", resp.StatusCode, string(body))
	}

	var countResp models.GeminiCountTokensResponse
	if err := json.NewDecoder(resp.Body).Decode(&countResp); err != nil {
		t.Fatalf("decode countTokens response: %v", err)
	}
	if countResp.TotalTokens != 23 {
		t.Errorf("TotalTokens = %d, want 23", countResp.TotalTokens)
	}
	if len(countResp.PromptTokensDetails) != 0 {
		t.Errorf("PromptTokensDetails = %#v, want omitted details for multimodal prompt", countResp.PromptTokensDetails)
	}
}

func TestHandleGeminiModelsCountTokensOmitsTextDetailsForFileDataImage(t *testing.T) {
	reqBody := `{
		"contents": [{
			"role": "user",
			"parts": [
				{"text": "Count this remote image."},
				{"fileData": {"mimeType": "image/png", "fileUri": "https://example.com/chart.png"}}
			]
		}]
	}`

	t.Run("probe response", func(t *testing.T) {
		handler := newTestProxyHandler(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(models.OpenAIResponse{
				ID:      "chatcmpl-file-image-count",
				Object:  "chat.completion",
				Created: 123,
				Model:   "gemini-2.5-pro",
				Choices: []models.OpenAIChoice{{
					Index:        0,
					Message:      models.OpenAIMessage{Role: "assistant", Content: json.RawMessage(`"ok"`)},
					FinishReason: strPtr("stop"),
				}},
				Usage: &models.OpenAIUsage{PromptTokens: 29, CompletionTokens: 1, TotalTokens: 30},
			})
		})

		req := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-2.5-pro:countTokens", strings.NewReader(reqBody))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()

		handler.HandleGeminiModels(w, req)

		resp := w.Result()
		if resp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(resp.Body)
			t.Fatalf("StatusCode = %d, want 200: %s", resp.StatusCode, string(body))
		}

		var countResp models.GeminiCountTokensResponse
		if err := json.NewDecoder(resp.Body).Decode(&countResp); err != nil {
			t.Fatalf("decode countTokens response: %v", err)
		}
		if countResp.TotalTokens != 29 {
			t.Errorf("TotalTokens = %d, want 29", countResp.TotalTokens)
		}
		if len(countResp.PromptTokensDetails) != 0 {
			t.Errorf("PromptTokensDetails = %#v, want omitted details for fileData image prompt", countResp.PromptTokensDetails)
		}
	})

	t.Run("fallback estimate", func(t *testing.T) {
		handler := newTestProxyHandler(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(models.OpenAIResponse{
				ID:      "chatcmpl-file-image-no-usage",
				Object:  "chat.completion",
				Created: 123,
				Model:   "gemini-2.5-pro",
				Choices: []models.OpenAIChoice{{
					Index:        0,
					Message:      models.OpenAIMessage{Role: "assistant", Content: json.RawMessage(`"ok"`)},
					FinishReason: strPtr("stop"),
				}},
			})
		})

		req := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-2.5-pro:countTokens", strings.NewReader(reqBody))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()

		handler.HandleGeminiModels(w, req)

		resp := w.Result()
		if resp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(resp.Body)
			t.Fatalf("StatusCode = %d, want 200: %s", resp.StatusCode, string(body))
		}

		var countResp models.GeminiCountTokensResponse
		if err := json.NewDecoder(resp.Body).Decode(&countResp); err != nil {
			t.Fatalf("decode countTokens response: %v", err)
		}
		if countResp.TotalTokens <= 0 {
			t.Errorf("TotalTokens = %d, want > 0", countResp.TotalTokens)
		}
		if len(countResp.PromptTokensDetails) != 0 {
			t.Errorf("PromptTokensDetails = %#v, want omitted details for fileData image fallback estimate", countResp.PromptTokensDetails)
		}
	})
}

func TestHandleGeminiModelsCountTokensCacheNormalizesSnakeCase(t *testing.T) {
	callCount := 0
	handler := newTestProxyHandler(t, func(w http.ResponseWriter, r *http.Request) {
		callCount++

		var oaiReq models.OpenAIRequest
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &oaiReq); err != nil {
			t.Fatalf("unmarshal upstream request: %v", err)
		}

		switch callCount {
		case 1:
			if oaiReq.MaxCompletionTokens == nil || *oaiReq.MaxCompletionTokens != 1 {
				t.Fatalf("MaxCompletionTokens = %v, want 1", oaiReq.MaxCompletionTokens)
			}
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"max_completion_tokens unsupported"}`))
		case 2:
			if oaiReq.MaxTokens == nil || *oaiReq.MaxTokens != 1 {
				t.Fatalf("MaxTokens = %v, want 1", oaiReq.MaxTokens)
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(models.OpenAIResponse{
				ID:      "chatcmpl-cache",
				Object:  "chat.completion",
				Created: 123,
				Model:   "gemini-2.5-pro",
				Choices: []models.OpenAIChoice{{
					Index:        0,
					Message:      models.OpenAIMessage{Role: "assistant", Content: json.RawMessage(`"ok"`)},
					FinishReason: strPtr("stop"),
				}},
				Usage: &models.OpenAIUsage{PromptTokens: 19, CompletionTokens: 1, TotalTokens: 20},
			})
		default:
			t.Fatalf("unexpected upstream call %d", callCount)
		}
	})

	bodies := []string{
		`{
			"contents": [{"role":"user","parts":[{"text":"Count this"}]}],
			"tools": [{"functionDeclarations":[{"name":"lookup_weather","parameters":{"type":"object","properties":{"city":{"type":"string"}}}}]}]
		}`,
		`{
			"contents": [{"role":"user","parts":[{"text":"Count this"}]}],
			"tools": [{"function_declarations":[{"name":"lookup_weather","parameters":{"type":"object","properties":{"city":{"type":"string"}}}}]}]
		}`,
	}

	for i, reqBody := range bodies {
		req := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-2.5-pro:countTokens", strings.NewReader(reqBody))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()

		handler.HandleGeminiModels(w, req)

		resp := w.Result()
		if resp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(resp.Body)
			t.Fatalf("iteration %d StatusCode = %d, want 200: %s", i, resp.StatusCode, string(body))
		}

		var countResp models.GeminiCountTokensResponse
		if err := json.NewDecoder(resp.Body).Decode(&countResp); err != nil {
			t.Fatalf("decode countTokens response: %v", err)
		}
		if countResp.TotalTokens != 19 {
			t.Errorf("iteration %d TotalTokens = %d, want 19", i, countResp.TotalTokens)
		}
	}

	if callCount != 2 {
		t.Fatalf("upstream callCount = %d, want 2", callCount)
	}
}

func TestGeminiCountTokensCacheBoundsCardinalityAndEvictsOldest(t *testing.T) {
	handler := &ProxyHandler{}
	now := time.Date(2026, time.July, 11, 12, 0, 0, 0, time.UTC)
	handler.geminiCounts.now = func() time.Time { return now }

	const expectedMaxEntries = geminiCountTokensCacheMaxEntries
	for i := 0; i <= expectedMaxEntries; i++ {
		handler.setGeminiCountTokensCache(fmt.Sprintf("key-%04d", i), models.GeminiCountTokensResponse{TotalTokens: i + 1})
	}

	handler.geminiCounts.mu.RLock()
	cacheEntries := len(handler.geminiCounts.entries)
	_, keptOldest := handler.geminiCounts.entries["key-0000"]
	_, keptNewest := handler.geminiCounts.entries[fmt.Sprintf("key-%04d", expectedMaxEntries)]
	handler.geminiCounts.mu.RUnlock()

	if cacheEntries != expectedMaxEntries {
		t.Fatalf("countTokens cache entries = %d, want bounded at %d", cacheEntries, expectedMaxEntries)
	}
	if keptOldest {
		t.Fatal("countTokens cache retained the oldest entry after reaching its bound")
	}
	if !keptNewest {
		t.Fatal("countTokens cache evicted the newest entry instead of the oldest")
	}
}

func TestGeminiCountTokensCachePrunesAllExpiredEntriesOnAccessAndInsert(t *testing.T) {
	now := time.Date(2026, time.July, 11, 12, 0, 0, 0, time.UTC)

	t.Run("access", func(t *testing.T) {
		handler := &ProxyHandler{}
		handler.geminiCounts.now = func() time.Time { return now }
		handler.geminiCounts.entries = map[string]geminiCountTokensCacheEntry{
			"expired-a": {
				response: models.GeminiCountTokensResponse{TotalTokens: 1},
				expiry:   now.Add(-time.Minute),
			},
			"expired-b": {
				response: models.GeminiCountTokensResponse{TotalTokens: 2},
				expiry:   now.Add(-time.Second),
			},
			"live": {
				response: models.GeminiCountTokensResponse{TotalTokens: 3},
				expiry:   now.Add(time.Minute),
			},
		}

		got, ok := handler.getGeminiCountTokensCache("live")
		if !ok || got.TotalTokens != 3 {
			t.Fatalf("live cache lookup = %+v, %v; want TotalTokens 3", got, ok)
		}

		handler.geminiCounts.mu.RLock()
		cacheEntries := len(handler.geminiCounts.entries)
		_, keptExpiredA := handler.geminiCounts.entries["expired-a"]
		_, keptExpiredB := handler.geminiCounts.entries["expired-b"]
		handler.geminiCounts.mu.RUnlock()

		if cacheEntries != 1 || keptExpiredA || keptExpiredB {
			t.Fatalf("countTokens cache after access = len %d, expired-a %v, expired-b %v; want only live entry", cacheEntries, keptExpiredA, keptExpiredB)
		}
	})

	t.Run("insert", func(t *testing.T) {
		handler := &ProxyHandler{}
		handler.geminiCounts.now = func() time.Time { return now }
		handler.geminiCounts.entries = map[string]geminiCountTokensCacheEntry{
			"expired-a": {expiry: now.Add(-time.Minute)},
			"expired-b": {expiry: now.Add(-time.Second)},
		}

		handler.setGeminiCountTokensCache("live", models.GeminiCountTokensResponse{TotalTokens: 4})

		handler.geminiCounts.mu.RLock()
		cacheEntries := len(handler.geminiCounts.entries)
		_, keptLive := handler.geminiCounts.entries["live"]
		handler.geminiCounts.mu.RUnlock()
		if cacheEntries != 1 || !keptLive {
			t.Fatalf("countTokens cache after insert = len %d, live %v; want only live entry", cacheEntries, keptLive)
		}
	})
}

func TestGeminiCountTokensCacheUsesInjectedTimeForTTL(t *testing.T) {
	now := time.Date(2026, time.July, 11, 12, 0, 0, 0, time.UTC)
	handler := &ProxyHandler{}
	handler.geminiCounts.now = func() time.Time { return now }
	handler.setGeminiCountTokensCache("key", models.GeminiCountTokensResponse{TotalTokens: 7})

	now = now.Add(geminiCountTokensCacheTTL - time.Nanosecond)
	if got, ok := handler.getGeminiCountTokensCache("key"); !ok || got.TotalTokens != 7 {
		t.Fatalf("cache lookup before TTL = %+v, %v; want hit", got, ok)
	}

	now = now.Add(2 * time.Nanosecond)
	if got, ok := handler.getGeminiCountTokensCache("key"); ok {
		t.Fatalf("cache lookup after TTL = %+v, %v; want miss", got, ok)
	}
}

func TestHandleGeminiModelsErrors(t *testing.T) {
	t.Run("invalid action", func(t *testing.T) {
		handler := newTestProxyHandler(t, func(w http.ResponseWriter, r *http.Request) {
			t.Fatal("backend should not be called")
		})

		req := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-2.5-pro", strings.NewReader(`{}`))
		w := httptest.NewRecorder()
		handler.HandleGeminiModels(w, req)

		resp := w.Result()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("StatusCode = %d, want 400", resp.StatusCode)
		}

		var errResp models.GeminiErrorResponse
		if err := json.NewDecoder(resp.Body).Decode(&errResp); err != nil {
			t.Fatalf("decode error response: %v", err)
		}
		if errResp.Error.Status != "INVALID_ARGUMENT" {
			t.Errorf("status = %q, want INVALID_ARGUMENT", errResp.Error.Status)
		}
	})

	t.Run("upstream bad request maps to invalid argument", func(t *testing.T) {
		handler := newTestProxyHandler(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"bad upstream request","type":"invalid_request_error","param":"messages","code":"context_length_exceeded"}}`))
		})

		reqBody := `{
			"contents": [{"role":"user","parts":[{"text":"hi"}]}]
		}`
		req := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-2.5-pro:generateContent", strings.NewReader(reqBody))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()

		handler.HandleGeminiModels(w, req)

		resp := w.Result()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("StatusCode = %d, want 400", resp.StatusCode)
		}

		var errResp models.GeminiErrorResponse
		if err := json.NewDecoder(resp.Body).Decode(&errResp); err != nil {
			t.Fatalf("decode error response: %v", err)
		}
		if errResp.Error.Status != "INVALID_ARGUMENT" {
			t.Errorf("status = %q, want INVALID_ARGUMENT", errResp.Error.Status)
		}
		for _, want := range []string{"upstream error (400)", "bad upstream request", "type=invalid_request_error", "param=messages", "code=context_length_exceeded"} {
			if !strings.Contains(errResp.Error.Message, want) {
				t.Errorf("message = %q, want %q", errResp.Error.Message, want)
			}
		}
	})

	t.Run("unsupported feature returns Google error envelope", func(t *testing.T) {
		handler := newTestProxyHandler(t, func(w http.ResponseWriter, r *http.Request) {
			t.Fatal("backend should not be called")
		})

		reqBody := `{
			"contents": [{"role":"user","parts":[{"text":"hi"}]}],
			"generationConfig": {"candidateCount": 2}
		}`
		req := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-2.5-pro:generateContent", strings.NewReader(reqBody))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()

		handler.HandleGeminiModels(w, req)

		resp := w.Result()
		if resp.StatusCode != http.StatusNotImplemented {
			t.Fatalf("StatusCode = %d, want 501", resp.StatusCode)
		}

		var errResp models.GeminiErrorResponse
		if err := json.NewDecoder(resp.Body).Decode(&errResp); err != nil {
			t.Fatalf("decode error response: %v", err)
		}
		if errResp.Error.Status != "UNIMPLEMENTED" {
			t.Errorf("status = %q, want UNIMPLEMENTED", errResp.Error.Status)
		}
	})

	t.Run("snake case response modalities returns unimplemented", func(t *testing.T) {
		handler := newTestProxyHandler(t, func(w http.ResponseWriter, r *http.Request) {
			t.Fatal("backend should not be called")
		})

		reqBody := `{
			"contents": [{"role":"user","parts":[{"text":"hi"}]}],
			"generation_config": {"response_modalities": ["AUDIO"]}
		}`
		req := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-2.5-pro:generateContent", strings.NewReader(reqBody))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()

		handler.HandleGeminiModels(w, req)

		resp := w.Result()
		if resp.StatusCode != http.StatusNotImplemented {
			t.Fatalf("StatusCode = %d, want 501", resp.StatusCode)
		}

		var errResp models.GeminiErrorResponse
		if err := json.NewDecoder(resp.Body).Decode(&errResp); err != nil {
			t.Fatalf("decode error response: %v", err)
		}
		if errResp.Error.Status != "UNIMPLEMENTED" {
			t.Errorf("status = %q, want UNIMPLEMENTED", errResp.Error.Status)
		}
		if !strings.Contains(errResp.Error.Message, "generationConfig.responseModalities is not supported") {
			t.Errorf("message = %q, want responseModalities unsupported detail", errResp.Error.Message)
		}
	})

	t.Run("duplicate snake case alias returns invalid argument", func(t *testing.T) {
		handler := newTestProxyHandler(t, func(w http.ResponseWriter, r *http.Request) {
			t.Fatal("backend should not be called")
		})

		reqBody := `{
			"contents": [{"role":"user","parts":[{"text":"hi"}]}],
			"generationConfig": {"maxOutputTokens": 1},
			"generation_config": {"max_output_tokens": 1}
		}`
		req := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-2.5-pro:generateContent", strings.NewReader(reqBody))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()

		handler.HandleGeminiModels(w, req)

		resp := w.Result()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("StatusCode = %d, want 400", resp.StatusCode)
		}

		var errResp models.GeminiErrorResponse
		if err := json.NewDecoder(resp.Body).Decode(&errResp); err != nil {
			t.Fatalf("decode error response: %v", err)
		}
		if errResp.Error.Status != "INVALID_ARGUMENT" {
			t.Errorf("status = %q, want INVALID_ARGUMENT", errResp.Error.Status)
		}
		if !strings.Contains(errResp.Error.Message, `request contains duplicate field "generationConfig"`) {
			t.Errorf("message = %q, want duplicate generationConfig detail", errResp.Error.Message)
		}
	})

	t.Run("unknown snake case field returns invalid argument", func(t *testing.T) {
		handler := newTestProxyHandler(t, func(w http.ResponseWriter, r *http.Request) {
			t.Fatal("backend should not be called")
		})

		reqBody := `{
			"contents": [{"role":"user","parts":[{"text":"hi"}]}],
			"unexpected_field": true
		}`
		req := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-2.5-pro:generateContent", strings.NewReader(reqBody))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()

		handler.HandleGeminiModels(w, req)

		resp := w.Result()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("StatusCode = %d, want 400", resp.StatusCode)
		}

		var errResp models.GeminiErrorResponse
		if err := json.NewDecoder(resp.Body).Decode(&errResp); err != nil {
			t.Fatalf("decode error response: %v", err)
		}
		if errResp.Error.Status != "INVALID_ARGUMENT" {
			t.Errorf("status = %q, want INVALID_ARGUMENT", errResp.Error.Status)
		}
		if !strings.Contains(errResp.Error.Message, "request.unexpected_field is not supported or unknown") {
			t.Errorf("message = %q, want unexpected_field detail", errResp.Error.Message)
		}
	})

	t.Run("unknown nested snake case field returns invalid argument", func(t *testing.T) {
		handler := newTestProxyHandler(t, func(w http.ResponseWriter, r *http.Request) {
			t.Fatal("backend should not be called")
		})

		reqBody := `{
			"contents": [{"role":"user","parts":[{"text":"hi"}]}],
			"generation_config": {"unexpected_option": true}
		}`
		req := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-2.5-pro:generateContent", strings.NewReader(reqBody))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()

		handler.HandleGeminiModels(w, req)

		resp := w.Result()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("StatusCode = %d, want 400", resp.StatusCode)
		}

		var errResp models.GeminiErrorResponse
		if err := json.NewDecoder(resp.Body).Decode(&errResp); err != nil {
			t.Fatalf("decode error response: %v", err)
		}
		if errResp.Error.Status != "INVALID_ARGUMENT" {
			t.Errorf("status = %q, want INVALID_ARGUMENT", errResp.Error.Status)
		}
		if !strings.Contains(errResp.Error.Message, "request.generationConfig.unexpected_option is not supported or unknown") {
			t.Errorf("message = %q, want nested unexpected_option detail", errResp.Error.Message)
		}
	})
}

func floatPtr(v float64) *float64 {
	return &v
}

func TestHandleGeminiModelsCountTokensEstimatesOnTransientFailures(t *testing.T) {
	tests := []struct {
		name   string
		status int
	}{
		{name: "rate limit", status: http.StatusTooManyRequests},
		{name: "server error", status: http.StatusServiceUnavailable},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls atomic.Int32
			handler := newTestProxyHandler(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(`{"error":{"message":"temporary"}}`))
			})

			req := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-2.5-pro:countTokens", strings.NewReader(`{"contents":[{"role":"user","parts":[{"text":"Count this transient fallback request"}]}]}`))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()

			handler.HandleGeminiModels(w, req)

			resp := w.Result()
			if resp.StatusCode != http.StatusOK {
				body, _ := io.ReadAll(resp.Body)
				t.Fatalf("StatusCode = %d, want 200 estimate: %s", resp.StatusCode, string(body))
			}
			var countResp models.GeminiCountTokensResponse
			if err := json.NewDecoder(resp.Body).Decode(&countResp); err != nil {
				t.Fatalf("decode response: %v", err)
			}
			if countResp.TotalTokens <= 0 {
				t.Fatalf("TotalTokens = %d, want positive estimate", countResp.TotalTokens)
			}
			if calls.Load() == 0 {
				t.Fatal("upstream was not called")
			}
		})
	}
}

func TestHandleGeminiModelsCountTokensEstimatesOnTransportError(t *testing.T) {
	var calls atomic.Int32
	handler := newRoundTripTestProxyHandler(t, func(req *http.Request) (*http.Response, error) {
		calls.Add(1)
		return nil, io.ErrUnexpectedEOF
	})

	req := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-2.5-pro:countTokens", strings.NewReader(`{"contents":[{"role":"user","parts":[{"text":"Count this after a transport failure"}]}]}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	handler.HandleGeminiModels(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("StatusCode = %d, want 200 estimate: %s", resp.StatusCode, string(body))
	}
	var countResp models.GeminiCountTokensResponse
	if err := json.NewDecoder(resp.Body).Decode(&countResp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if countResp.TotalTokens <= 0 {
		t.Fatalf("TotalTokens = %d, want positive estimate", countResp.TotalTokens)
	}
	if calls.Load() == 0 {
		t.Fatal("transport was not called")
	}
}

func TestHandleGeminiModelsCountTokensDoesNotEstimatePermanentUpstreamErrors(t *testing.T) {
	tests := []struct {
		name   string
		status int
	}{
		{name: "bad request", status: http.StatusBadRequest},
		{name: "unauthorized", status: http.StatusUnauthorized},
		{name: "forbidden", status: http.StatusForbidden},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls atomic.Int32
			handler := newTestProxyHandler(t, func(w http.ResponseWriter, r *http.Request) {
				call := calls.Add(1)
				_ = call
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(`{"error":{"message":"permanent"}}`))
			})

			req := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-2.5-pro:countTokens", strings.NewReader(`{"contents":[{"role":"user","parts":[{"text":"Count this permanent failure"}]}]}`))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()

			handler.HandleGeminiModels(w, req)

			resp := w.Result()
			if resp.StatusCode != tt.status {
				body, _ := io.ReadAll(resp.Body)
				t.Fatalf("StatusCode = %d, want %d: %s", resp.StatusCode, tt.status, string(body))
			}
			var errResp models.GeminiErrorResponse
			if err := json.NewDecoder(resp.Body).Decode(&errResp); err != nil {
				t.Fatalf("decode error response: %v", err)
			}
			if errResp.Error.Message == "" {
				t.Fatalf("expected real error response, got %#v", errResp)
			}
		})
	}
}

func BenchmarkRunGeminiCountTokensProbe(b *testing.B) {
	handler := newRoundTripTestProxyHandler(b, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		_, _ = io.Copy(io.Discard, r.Body)
		_ = r.Body.Close()
		return jsonHTTPResponse(`{
			"id":"chatcmpl-gemini-counttokens-bench",
			"model":"gemini-2.5-pro",
			"choices":[{"index":0,"message":{"role":"assistant","content":"x"},"finish_reason":"length"}],
			"usage":{"prompt_tokens":256,"completion_tokens":1,"total_tokens":257}
		}`), nil
	}))
	baseReq := benchmarkGeminiCountTokensOpenAIRequest()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := handler.runGeminiCountTokensProbe(baseReq); err != nil {
			b.Fatal(err)
		}
	}
}

func benchmarkGeminiCountTokensOpenAIRequest() *models.OpenAIRequest {
	content := json.RawMessage(`"Count these benchmark tokens while preserving the translated Gemini payload."`)
	messages := make([]models.OpenAIMessage, 0, 64)
	for i := 0; i < cap(messages); i++ {
		messages = append(messages, models.OpenAIMessage{
			Role:    "user",
			Content: content,
		})
	}

	maxTokens := 1024
	temperature := 0.7
	topP := 0.95
	parallelToolCalls := true
	return &models.OpenAIRequest{
		Model:    "gemini-2.5-pro",
		Messages: messages,
		Tools: []models.OpenAITool{{
			Type: "function",
			Function: models.OpenAIFunction{
				Name:        "lookup_weather",
				Description: "Returns weather for a city.",
				Parameters:  json.RawMessage(`{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}`),
			},
		}},
		ToolChoice:        json.RawMessage(`"auto"`),
		MaxTokens:         &maxTokens,
		Temperature:       &temperature,
		TopP:              &topP,
		ParallelToolCalls: &parallelToolCalls,
	}
}

func TestNormalizeGeminiFunctionResponse(t *testing.T) {
	tests := []struct {
		name      string
		raw       string
		unwrapCLI bool
		want      string
	}{
		{name: "string", raw: `"plain"`, want: "plain"},
		{name: "generic output object stays structured", raw: `{"output":"ZX_LEFT"}`, want: `{"output":"ZX_LEFT"}`},
		{name: "Gemini CLI output string unwraps", raw: `{"output":"ZX_LEFT"}`, unwrapCLI: true, want: "ZX_LEFT"},
		{name: "CLI output with metadata stays structured", raw: `{"output":"ZX_LEFT","status":"ok"}`, unwrapCLI: true, want: `{"output":"ZX_LEFT","status":"ok"}`},
		{name: "CLI non-string output stays structured", raw: `{"output":{"value":1}}`, unwrapCLI: true, want: `{"output":{"value":1}}`},
		{name: "CLI null output stays structured", raw: `{"output":null}`, unwrapCLI: true, want: `{"output":null}`},
		{name: "CLI number output stays structured", raw: `{"output":7}`, unwrapCLI: true, want: `{"output":7}`},
		{name: "CLI empty string output unwraps", raw: `{"output":""}`, unwrapCLI: true, want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := normalizeGeminiFunctionResponse(json.RawMessage(tt.raw), tt.unwrapCLI)
			if err != nil {
				t.Fatalf("normalizeGeminiFunctionResponse() error = %v", err)
			}
			if got != tt.want {
				t.Fatalf("normalizeGeminiFunctionResponse() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestGeminiCLITranslationUnwrapsTextOutputOnlyForCLIRequests(t *testing.T) {
	req := &models.GeminiGenerateContentRequest{Contents: []models.GeminiContent{
		{Role: "model", Parts: []models.GeminiPart{{FunctionCall: &models.GeminiFunctionCall{ID: "call-1", Name: "read_file", Args: json.RawMessage(`{"file_path":"left.txt"}`)}}}},
		{Role: "user", Parts: []models.GeminiPart{{FunctionResponse: &models.GeminiFunctionResponse{ID: "call-1", Name: "read_file", Response: json.RawMessage(`{"output":"ZX_LEFT"}`)}}}},
	}}
	generic, err := TranslateGeminiToOpenAI(req, "gemini-3.1-pro-preview", false)
	if err != nil {
		t.Fatalf("generic translation error = %v", err)
	}
	cli, err := translateGeminiToOpenAIWithOptions(req, "gemini-3.1-pro-preview", false, geminiTranslationOptions{unwrapCLITextOutput: true})
	if err != nil {
		t.Fatalf("CLI translation error = %v", err)
	}
	var genericResult, cliResult string
	if err := json.Unmarshal(generic.Messages[1].Content, &genericResult); err != nil {
		t.Fatalf("decode generic result: %v", err)
	}
	if err := json.Unmarshal(cli.Messages[1].Content, &cliResult); err != nil {
		t.Fatalf("decode CLI result: %v", err)
	}
	if genericResult != `{"output":"ZX_LEFT"}` || cliResult != "ZX_LEFT" {
		t.Fatalf("results = generic:%q CLI:%q", genericResult, cliResult)
	}
	if !isGeminiCLIUserAgent("GeminiCLI/1.0.0/gemini-3.1-pro-preview (linux; x64)") || isGeminiCLIUserAgent("custom-client/1.0") {
		t.Fatal("Gemini CLI user-agent classification mismatch")
	}
}

func TestTranslateOpenAIToGeminiIgnoresNullRefusal(t *testing.T) {
	finish := "stop"
	response := TranslateOpenAIToGemini(&models.OpenAIResponse{Choices: []models.OpenAIChoice{{Index: 0, Message: models.OpenAIMessage{Role: "assistant", Content: json.RawMessage(`"ok"`), Refusal: json.RawMessage(`null`)}, FinishReason: &finish}}})
	if len(response.Candidates) != 1 || response.Candidates[0].Content == nil || len(response.Candidates[0].Content.Parts) != 1 || response.Candidates[0].Content.Parts[0].Text == nil || *response.Candidates[0].Content.Parts[0].Text != "ok" {
		t.Fatalf("response = %#v", response)
	}
}
