package proxy

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func readCompactionOriginTurn(t *testing.T, conn *websocket.Conn) (string, bool) {
	t.Helper()
	compacted := false
	for {
		frame := mustReadWebSocketJSONSkipMetadata(t, conn, 10*time.Second)
		switch frame["type"] {
		case "response.output_item.done":
			item, _ := frame["item"].(map[string]any)
			compacted = compacted || item["type"] == "compaction"
		case "response.completed":
			response, _ := frame["response"].(map[string]any)
			id, _ := response["id"].(string)
			return id, compacted
		case "error", "response.failed":
			t.Fatalf("websocket turn failed: %v", frame)
		}
	}
}

func TestResponsesWebSocketCompactionTriggerIsNotProviderState(t *testing.T) {
	for _, mode := range []string{"durable", "memory"} {
		t.Run(mode, func(t *testing.T) {
			var turns atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				if strings.Contains(string(body), "compaction_trigger") {
					t.Error("compaction_trigger reached the upstream")
				}
				if !strings.Contains(string(body), `"stream":true`) {
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"id":"resp-summary","object":"response","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"short summary"}]}]}`)
					return
				}
				turns.Add(1)
				if !strings.Contains(string(body), "short summary") {
					t.Errorf("continuation lost the checkpoint: %s", body)
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, responsesRouteSSE("response.completed", `{"type":"response.completed","response":{"id":"resp-next","status":"completed","output":[]}}`))
			}))
			defer upstream.Close()
			store, _ := newDurableStoreFixture(t, 32)
			if mode == "memory" {
				closeDurableStoreFixture(t, store)
				var err error
				if store, err = newStateBindingStore(stateBindingStoreConfig{}); err != nil {
					t.Fatal(err)
				}
			}
			h, _ := durableWireHandler(t, store, explicitRouteTestProvider("issuer", upstream.URL, "fixture-key"))
			h.responsesWS = ResponsesWebSocketConfig{Enabled: true}
			conn := mustDialResponsesWebSocket(t, startResponsesWebSocketProxyServer(t, h), nil)
			defer func() { _ = conn.Close() }()

			if err := conn.WriteJSON(map[string]any{"type": "response.create", "model": "public-model", "input": []any{
				map[string]string{"role": "user", "content": "fixture"}, map[string]string{"type": "compaction_trigger"},
			}}); err != nil {
				t.Fatal(err)
			}
			id, compacted := readCompactionOriginTurn(t, conn)
			if !compacted || !strings.HasPrefix(id, syntheticCompactionResponseIDPrefix) {
				t.Fatalf("response id=%q compacted=%v, want a proxy checkpoint", id, compacted)
			}
			if got := store.lookup(stateBindingTypeResponseID, id); got.outcome != stateBindingLookupUnknown {
				t.Fatalf("proxy response id was bound as provider state: %+v", got)
			}

			if err := conn.WriteJSON(map[string]any{"type": "response.create", "model": "public-model", "previous_response_id": id, "input": []any{
				map[string]string{"role": "user", "content": "continue"},
			}}); err != nil {
				t.Fatal(err)
			}
			if next, _ := readCompactionOriginTurn(t, conn); next != "resp-next" || turns.Load() != 1 {
				t.Fatalf("continuation id=%q turns=%d", next, turns.Load())
			}
		})
	}
}

func TestConversationMigrationWebSocketCompactionContinues(t *testing.T) {
	bodies := make(chan string, 8)
	var sends atomic.Int32
	transport := routeExecutorRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/models") {
			return routeExecutorTestResponse(req, http.StatusOK, nil, `{"data":[]}`), nil
		}
		body, _ := io.ReadAll(req.Body)
		bodies <- string(body)
		req.Body = io.NopCloser(strings.NewReader(string(body)))
		text := "original answer"
		if !strings.Contains(string(body), `"stream":true`) {
			text = "checkpoint summary"
		}
		return conversationResponse(t, req, fmt.Sprintf("resp-%d", sends.Add(1)), conversationText(text)), nil
	})
	h, _ := newConversationAPIHandler(t, transport, nil)
	conn := mustDialResponsesWebSocket(t, startResponsesWebSocketProxyServer(t, h), http.Header{"Session_id": {"ws-compact"}})
	defer func() { _ = conn.Close() }()

	previous := ""
	for _, turn := range []struct {
		name       string
		input      map[string]any
		compacts   bool
		want, omit []string
	}{
		{name: "first", input: map[string]any{"role": "user", "content": "first question"}, want: []string{"first question"}},
		{name: "compact", input: map[string]any{"type": "compaction_trigger"}, compacts: true,
			want: []string{"first question", "original answer"}, omit: []string{"compaction_trigger", "previous_response_id"}},
		{name: "continue", input: map[string]any{"role": "user", "content": "second question"},
			want: []string{"checkpoint summary", "second question"}, omit: []string{"first question", "previous_response_id"}},
		{name: "continue again", input: map[string]any{"role": "user", "content": "third question"},
			want: []string{"checkpoint summary", "second question", "third question"}, omit: []string{"previous_response_id"}},
		{name: "compact again", input: map[string]any{"type": "compaction_trigger"}, compacts: true,
			want: []string{"checkpoint summary", "third question"}, omit: []string{"compaction_trigger", "previous_response_id"}},
	} {
		request := map[string]any{"type": "response.create", "model": "coding", "store": false, "input": []any{turn.input}}
		if previous != "" {
			request["previous_response_id"] = previous
		}
		if err := conn.WriteJSON(request); err != nil {
			t.Fatal(err)
		}
		id, compacted := readCompactionOriginTurn(t, conn)
		if compacted != turn.compacts || strings.HasPrefix(id, syntheticCompactionResponseIDPrefix) != turn.compacts {
			t.Fatalf("%s: id=%q compacted=%v", turn.name, id, compacted)
		}
		previous = id
		body := <-bodies
		for _, want := range turn.want {
			if !strings.Contains(body, want) {
				t.Fatalf("%s: upstream request lost %q: %s", turn.name, want, body)
			}
		}
		for _, omit := range turn.omit {
			if strings.Contains(body, omit) {
				t.Fatalf("%s: upstream request carries %q: %s", turn.name, omit, body)
			}
		}
	}
}

func TestResponsesWebSocketAutoCompactionKeepsCopilotRequestMetadata(t *testing.T) {
	compactionHeaders := make(chan http.Header, 1)
	h := newTestProxyHandler(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(body), `"stream":true`) {
			select {
			case compactionHeaders <- r.Header.Clone():
			default:
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"resp-summary","object":"response","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"summary"}]}]}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, responsesRouteSSE("response.completed", `{"type":"response.completed","response":{"id":"resp-1","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hi"}]}]}}`))
	})
	h.responsesWS = ResponsesWebSocketConfig{Enabled: true, AutoCompactMaxItems: 2, AutoCompactMaxBytes: 1 << 20, AutoCompactKeepTail: 1}
	conn := mustDialResponsesWebSocket(t, startResponsesWebSocketProxyServer(t, h), http.Header{"X-Initiator": {"agent"}, "X-Interaction-Id": {"interaction-1"}})
	defer func() { _ = conn.Close() }()
	request := newResponsesWebSocketCreateRequest([]any{
		map[string]string{"type": "message", "role": "user", "content": "one"},
		map[string]string{"type": "message", "role": "user", "content": "two"},
	})
	if err := conn.WriteJSON(request); err != nil {
		t.Fatal(err)
	}
	readCompactionOriginTurn(t, conn)
	select {
	case headers := <-compactionHeaders:
		if headers.Get("X-Initiator") != "agent" || headers.Get("X-Interaction-Id") != "interaction-1" {
			t.Fatalf("auto-compaction headers = %v, want the turn's request metadata", headers)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("auto-compaction was not sent")
	}
}

func TestConversationMigrationWebSocketUnprotectedTurnsKeepSessionTarget(t *testing.T) {
	for _, tc := range []struct {
		name   string
		inputs []any
	}{
		{"compaction and continuation", []any{
			map[string]any{"type": "compaction_trigger"},
			map[string]any{"role": "user", "content": "second question"},
		}},
		{"unsupported content", []any{
			map[string]any{"role": "user", "content": []any{map[string]any{"type": "input_image", "image_url": "data:image/png;base64,AA=="}}},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var eastDown atomic.Bool
			eastDown.Store(true)
			var sends atomic.Int32
			hosts := make(chan string, 8)
			transport := routeExecutorRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				if strings.HasSuffix(req.URL.Path, "/models") {
					return routeExecutorTestResponse(req, http.StatusOK, nil, `{"data":[]}`), nil
				}
				host, _, _ := strings.Cut(req.URL.Host, ".")
				if host == "east" && eastDown.Load() {
					return nil, &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}
				}
				hosts <- host
				return conversationResponse(t, req, fmt.Sprintf("resp-%d", sends.Add(1)), conversationText("answer")), nil
			})
			h, _ := newConversationAPIHandler(t, transport, nil)
			conn := mustDialResponsesWebSocket(t, startResponsesWebSocketProxyServer(t, h), http.Header{"Session_id": {"ws-failover"}})
			defer func() { _ = conn.Close() }()
			send := func(previous string, input any) string {
				t.Helper()
				request := map[string]any{"type": "response.create", "model": "coding", "store": false, "input": []any{input}}
				if previous != "" {
					request["previous_response_id"] = previous
				}
				if err := conn.WriteJSON(request); err != nil {
					t.Fatal(err)
				}
				id, _ := readCompactionOriginTurn(t, conn)
				if host := <-hosts; host != "west" {
					t.Fatalf("turn ran on %s, want the session's target west", host)
				}
				return id
			}
			previous := send("", map[string]any{"role": "user", "content": "first question"})
			eastDown.Store(false)
			if tc.name == "unsupported content" {
				previous = ""
			}
			for _, input := range tc.inputs {
				previous = send(previous, input)
			}
		})
	}
}
