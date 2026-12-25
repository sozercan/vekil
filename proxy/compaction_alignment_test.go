package proxy

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func sequentialToolHistory(calls int) []json.RawMessage {
	history := []json.RawMessage{json.RawMessage(`{"type":"message","role":"user","content":"go"}`)}
	output := strings.Repeat("x", 500)
	for i := range calls {
		history = append(history,
			json.RawMessage(fmt.Sprintf(`{"type":"reasoning","id":"rs_%d","summary":[]}`, i)),
			json.RawMessage(fmt.Sprintf(`{"type":"function_call","call_id":"call_%d","name":"shell","arguments":"{}"}`, i)),
			json.RawMessage(fmt.Sprintf(`{"type":"function_call_output","call_id":"call_%d","output":%q}`, i, output)),
		)
	}
	return history
}

func overlappingToolHistory(calls int) []json.RawMessage {
	note := json.RawMessage(`{"type":"message","role":"assistant","content":"note"}`)
	history := []json.RawMessage{note, json.RawMessage(`{"type":"function_call","call_id":"call_0"}`)}
	for i := range calls {
		history = append(history,
			note,
			json.RawMessage(fmt.Sprintf(`{"type":"function_call","call_id":"call_%d"}`, i+1)),
			note,
			json.RawMessage(fmt.Sprintf(`{"type":"function_call_output","call_id":"call_%d"}`, i)),
		)
	}
	return append(history, json.RawMessage(fmt.Sprintf(`{"type":"function_call_output","call_id":"call_%d"}`, calls)))
}

func TestCompactedResponsesAlignedPrefixLenEdgeCases(t *testing.T) {
	const (
		user   = `{"type":"message","role":"user","content":"go"}`
		callA  = `{"type":"function_call","call_id":"a"}`
		outA   = `{"type":"function_call_output","call_id":"a"}`
		callB  = `{"type":"function_call","call_id":"b"}`
		outB   = `{"type":"function_call_output","call_id":"b"}`
		callAB = `{"type":"message","role":"assistant","tool_calls":[{"id":"a"},{"id":"b"}]}`
	)
	tests := []struct {
		name  string
		input []string
		want  int
	}{
		{"empty input", nil, 0},
		{"output before its call leaves the call open", []string{user, outA, user, callA, user, user}, 3},
		{"duplicate ID pairs with the latest call", []string{user, callA, outA, user, callA, user, outA}, 4},
		{"reused ID keeps the reopened call", []string{user, callA, outA, user, callA, user, user}, 4},
		{"repeated open ID keeps the first call", []string{user, callA, user, callA, user, user}, 1},
		{"padded ID matches", []string{user, user, `{"type":"function_call","call_id":" a "}`, user, outA}, 2},
		{"blank IDs do not link", []string{user, `{"type":"function_call","call_id":"  "}`, user, `{"type":"function_call","call_id":null}`, user, user}, 5},
		{"malformed and null items do not link", []string{user, `{"type":"function_call","call_id":"a"`, `null`, `"x"`, user}, 4},
		{"partly answered parallel calls stay open", []string{user, callAB, user, outA, user, user}, 1},
		{"answered parallel calls can be compacted", []string{user, callAB, outA, outB, user, user}, 5},
		{"overlapping calls are followed transitively", []string{user, callA, user, callB, user, outA, user, outB}, 1},
		{"item ID pairs an approval", []string{user, `{"type":"mcp_approval_request","id":"a"}`, user, user, `{"type":"mcp_approval_response","approval_request_id":"a"}`}, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var input []json.RawMessage
			for _, item := range tt.input {
				input = append(input, json.RawMessage(item))
			}
			if got := compactedResponsesAlignedPrefixLen(input, 1); got != tt.want {
				t.Fatalf("prefix = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestCompactedResponsesAlignedPrefixLenAllocationsScaleLinearly(t *testing.T) {
	for name, history := range map[string]func(int) []json.RawMessage{
		"sequential":  sequentialToolHistory,
		"overlapping": overlappingToolHistory,
	} {
		t.Run(name, func(t *testing.T) {
			allocations := func(calls int) float64 {
				input := history(calls)
				return testing.AllocsPerRun(1, func() { compactedResponsesAlignedPrefixLen(input, 4) })
			}
			small, large := allocations(20), allocations(80)
			if large > small*5 {
				t.Fatalf("4 times the calls took %.1f times the allocations: %.0f, then %.0f", large/small, small, large)
			}
		})
	}
}

func BenchmarkCompactedResponsesAlignedPrefixLen(b *testing.B) {
	for name, history := range map[string]func(int) []json.RawMessage{
		"sequential":  sequentialToolHistory,
		"overlapping": overlappingToolHistory,
	} {
		for _, calls := range []int{30, 100, 300} {
			b.Run(fmt.Sprintf("%s/calls=%d", name, calls), func(b *testing.B) {
				input := history(calls)
				b.ReportAllocs()
				for b.Loop() {
					compactedResponsesAlignedPrefixLen(input, 4)
				}
			})
		}
	}
}
