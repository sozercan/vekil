package proxy

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/sozercan/vekil/models"
)

func BenchmarkResponsesChatReplay(b *testing.B) {
	for _, size := range []int{1, 64, 512, responsesChatReplayMaxGroups} {
		b.Run(fmt.Sprintf("groups=%d", size), func(b *testing.B) {
			store := newResponsesChatReplayStore()
			defer func() { _ = store.Close() }()
			projections := make([]responsesChatReplayAssistantProjection, size)
			var route responsesChatReplayRoute
			for i := range size {
				tag := fmt.Sprintf("%04d", i)
				request := newResponsesChatReplayTestRequest(tag, replayTestCallSpec{
					upstreamID: "call_" + tag, name: "shell", visible: `{"cmd":"ls -la"}`,
				})
				published, err := store.Publish(request)
				if err != nil {
					b.Fatal(err)
				}
				route = request.Route
				projections[i] = published.Projection
			}
			b.Run("Resolve", func(b *testing.B) {
				i := 0
				for b.Loop() {
					if _, err := store.Resolve(route, projections[i%size]); err != nil {
						b.Fatal(err)
					}
					i++
				}
			})
			b.Run("Stats", func(b *testing.B) {
				for b.Loop() {
					store.Stats()
				}
			})
			if size >= 64 {
				b.Run("Translate64Turns", func(b *testing.B) {
					benchmarkReplayHistory(b, store, route, projections[:64])
				})
			}
		})
	}
}

func benchmarkReplayHistory(b *testing.B, store *responsesChatReplayStore, route responsesChatReplayRoute, history []responsesChatReplayAssistantProjection) {
	request := models.OpenAIRequest{Model: route.PublicModel}
	for _, projection := range history {
		call := projection.Calls[0]
		request.Messages = append(request.Messages,
			models.OpenAIMessage{Role: "assistant", Content: projection.Content, ToolCalls: []models.OpenAIToolCall{{
				ID: call.ID, Type: "function", Function: models.OpenAIFunctionCall{Name: call.Name, Arguments: call.Arguments},
			}}},
			models.OpenAIMessage{Role: "tool", ToolCallID: call.ID, Content: json.RawMessage(`"done"`)},
		)
	}
	body, err := json.Marshal(request)
	if err != nil {
		b.Fatal(err)
	}
	options := responsesChatRequestOptions{ReplayStore: store, ReplayRoute: route, UpstreamModel: route.UpstreamModel}
	for b.Loop() {
		if _, err := translateChatRequestToResponses(body, options); err != nil {
			b.Fatal(err)
		}
	}
}
