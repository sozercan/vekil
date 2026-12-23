package proxy

import (
	"encoding/json"
	"fmt"
	"testing"
)

func TestCompactionKeepsEveryToolCallWithItsOutput(t *testing.T) {
	for _, tc := range []struct{ call, output string }{
		{"function_call", "function_call_output"},
		{"custom_tool_call", "custom_tool_call_output"},
		{"computer_call", "computer_call_output"},
		{"local_shell_call", "local_shell_call_output"},
		{"shell_call", "shell_call_output"},
		{"apply_patch_call", "apply_patch_call_output"},
		{"tool_search_call", "tool_search_output"},
	} {
		t.Run(tc.call, func(t *testing.T) {
			call := json.RawMessage(fmt.Sprintf(`{"type":%q,"call_id":"c1"}`, tc.call))
			output := json.RawMessage(fmt.Sprintf(`{"type":%q,"call_id":"c1"}`, tc.output))
			message := json.RawMessage(`{"type":"message","role":"assistant","content":"note"}`)
			user := json.RawMessage(`{"type":"message","role":"user","content":"go"}`)
			if !responsesInputItemIsToolLikeCall(call) || responsesInputItemIsToolLikeOutput(call) {
				t.Fatal("call is not classified as a call")
			}
			if responsesInputItemIsToolLikeCall(output) || !responsesInputItemIsToolLikeOutput(output) {
				t.Fatal("output is not classified as an output")
			}
			if got := compactedResponsesAlignedPrefixLen([]json.RawMessage{user, call, message, output}, 1); got != 1 {
				t.Fatalf("answered call prefix = %d, want 1", got)
			}
			if got := compactedResponsesAlignedPrefixLen([]json.RawMessage{user, call, message, message}, 1); got != 1 {
				t.Fatalf("open call prefix = %d, want 1", got)
			}
		})
	}
}

func TestCompactionDoesNotWaitForServerExecutedToolSearch(t *testing.T) {
	input := []json.RawMessage{
		json.RawMessage(`{"type":"message","role":"user","content":"go"}`),
		json.RawMessage(`{"type":"tool_search_call","id":"ts1","call_id":null,"execution":"server"}`),
		json.RawMessage(`{"type":"tool_search_output","id":"tso1","call_id":null,"execution":"server"}`),
		json.RawMessage(`{"type":"message","role":"assistant","content":"note"}`),
		json.RawMessage(`{"type":"message","role":"user","content":"next"}`),
	}
	if got := compactedResponsesAlignedPrefixLen(input, 1); got != 4 {
		t.Fatalf("prefix = %d, want 4", got)
	}
}
