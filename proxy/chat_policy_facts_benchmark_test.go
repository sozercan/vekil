package proxy

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func BenchmarkBuildPolicyClassifierFactsBudget(b *testing.B) {
	for _, tc := range []struct{ tools, anchors, budget int }{
		{10, 1, 16000},
		{64, 1, 16000},
		{128, 1, 16000},
		{128, 1, 4096},
		{128, 1, 25046},
		{128, 1, 65536},
		{0, 256, 16000},
		{0, 1000, 16000},
		{0, 1000, 65536},
	} {
		b.Run(fmt.Sprintf("tools=%d/anchors=%d/budget=%d", tc.tools, tc.anchors, tc.budget), func(b *testing.B) {
			var messages []map[string]string
			for range tc.anchors {
				messages = append(messages, map[string]string{"role": "developer", "content": "OK"})
			}
			for i := range 8 {
				messages = append(messages, map[string]string{
					"role":    []string{"user", "assistant"}[i%2],
					"content": strings.Repeat("Check the generated outputs. ", 54),
				})
			}
			messages = append(messages, map[string]string{"role": "user", "content": "Check the rest."})
			body := map[string]any{"messages": messages}
			var tools []map[string]any
			for i := range tc.tools {
				tools = append(tools, map[string]any{"type": "function", "function": map[string]any{
					"name":       fmt.Sprintf("mcp__github__get_pull_request_details_%03d", i),
					"parameters": map[string]any{"type": "object"},
				}})
			}
			if len(tools) > 0 {
				body["tools"] = tools
			}
			data, err := json.Marshal(body)
			if err != nil {
				b.Fatal(err)
			}
			opts := policyFactOptions{RecentTurns: 8, MaxRequestBytes: tc.budget}
			b.ReportAllocs()
			b.SetBytes(int64(len(data)))
			for b.Loop() {
				facts, err := buildPolicyClassifierFacts(data, opts)
				if err != nil {
					b.Fatal(err)
				}
				if facts.Counts.Messages == 0 {
					b.Fatal("no messages")
				}
			}
		})
	}
}
