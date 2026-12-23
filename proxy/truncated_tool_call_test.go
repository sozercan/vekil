package proxy

import (
	"encoding/json"
	"io"
	"strings"
	"testing"

	"github.com/sozercan/vekil/models"
)

func TestTruncatedToolCallIsNotReportedAsCallable(t *testing.T) {
	stream := func(arguments, finish string) string {
		encoded, _ := json.Marshal(arguments)
		return `data: {"id":"c","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"remove","arguments":` + string(encoded) + `}}]}}]}` + "\n\n" +
			`data: {"id":"c","choices":[{"index":0,"delta":{},"finish_reason":"` + finish + `"}]}` + "\n\n" + "data: [DONE]\n\n"
	}
	for _, tc := range []struct {
		name, arguments, finish string
		wantArguments           string
		wantInput               string
	}{
		{"cut by output limit", `{"path":"/tm`, "length", `{"path":"/tm`, ""},
		{"cut by content filter", `{"path":`, "content_filter", `{"path":`, ""},
		{"finished before the limit", `{"path":"/tmp"}`, "length", `{"path":"/tmp"}`, `{"path":"/tmp"}`},
		{"completed call without arguments", "", "tool_calls", "{}", "{}"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response, err := aggregateStreamToResponse(io.NopCloser(strings.NewReader(stream(tc.arguments, tc.finish))))
			if err != nil {
				t.Fatal(err)
			}
			if got := response.Choices[0].Message.ToolCalls[0].Function.Arguments; got != tc.wantArguments {
				t.Fatalf("OpenAI arguments = %q, want %q", got, tc.wantArguments)
			}
			var tool *models.ContentBlock
			for _, block := range TranslateOpenAIToAnthropic(response, "m").Content {
				if block.Type == "tool_use" {
					tool = &block
				}
			}
			if tc.wantInput == "" {
				if tool != nil {
					t.Fatalf("truncated call reached the client as %s", tool.Input)
				}
				return
			}
			if tool == nil || string(tool.Input) != tc.wantInput {
				t.Fatalf("tool = %+v, want input %s", tool, tc.wantInput)
			}
		})
	}
}

func TestCarriedTurnCountCountsTurnsNotCalls(t *testing.T) {
	carried := map[string]carriedReplay{"a": {turn: 1}, "b": {turn: 1}, "c": {turn: 3}}
	if got := carriedTurnCount(carried); got != 2 {
		t.Fatalf("carried turns = %d, want 2", got)
	}
}
