package proxy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
)

func conversationWebSocketTurn(t *testing.T, conn *websocket.Conn, fields map[string]any) map[string]any {
	t.Helper()
	fields["type"], fields["model"], fields["store"] = "response.create", "coding", false
	if err := conn.WriteJSON(fields); err != nil {
		t.Fatal(err)
	}
	for {
		frame := mustReadWebSocketJSONSkipMetadata(t, conn, 10*time.Second)
		if frame["type"] == "response.created" {
			continue
		}
		if frame["type"] != "response.completed" {
			t.Fatalf("websocket turn failed: %v", frame)
		}
		response, ok := frame["response"].(map[string]any)
		if !ok {
			t.Fatalf("missing response: %v", frame)
		}
		diagnostic, ok := response["vekil"].(map[string]any)
		if !ok || diagnostic["history"] != "saved" {
			t.Fatalf("websocket completion was not saved: %v", frame)
		}
		return response
	}
}

func TestConversationMigrationWebSocketContinuationsAndReconnect(t *testing.T) {
	t.Parallel()
	var outage atomic.Bool
	var eastSends, westSends atomic.Int32
	var mu sync.Mutex
	var westBodies []string
	transport := routeExecutorRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/models") {
			return routeExecutorTestResponse(req, 200, nil, `{"data":[]}`), nil
		}
		if strings.HasPrefix(req.URL.Host, "east.") {
			eastSends.Add(1)
			if outage.Load() {
				return nil, errors.New("east connection refused before write")
			}
			return conversationResponse(t, req, "ws-east-1",
				map[string]any{"type": "reasoning", "id": "ws-reason-east-1", "encrypted_content": "ws-private-east-1", "summary": []any{}},
				conversationText("The original answer.")), nil
		}
		body, _ := io.ReadAll(req.Body)
		req.Body = io.NopCloser(bytes.NewReader(body))
		mu.Lock()
		westBodies = append(westBodies, string(body))
		mu.Unlock()
		if bytes.Contains(body, []byte("ws-private-east")) || bytes.Contains(body, []byte("previous_response_id")) || req.Header.Get("X-Codex-Turn-State") != "" {
			t.Error("websocket sent provider-owned state while reconstructing store:false history")
		}
		id := fmt.Sprintf("ws-west-%d", westSends.Add(1))
		return conversationResponse(t, req, id, conversationText("Answer for "+id)), nil
	})
	h, cfg := newConversationAPIHandler(t, transport, nil)
	server := startResponsesWebSocketProxyServer(t, h)
	conn := mustDialResponsesWebSocket(t, server, http.Header{"Session_id": {"ws-client"}})
	defer func() { _ = conn.Close() }()
	input := func(text string) []any { return []any{map[string]any{"role": "user", "content": text}} }
	first := conversationWebSocketTurn(t, conn, map[string]any{"instructions": "Keep the initial instruction.", "input": input("Original question.")})
	if first["id"] != "ws-east-1" {
		t.Fatalf("first target: %v", first)
	}
	outage.Store(true)
	migrated := conversationWebSocketTurn(t, conn, map[string]any{"previous_response_id": first["id"], "input": input("Continue after outage.")})
	if migrated["id"] != "ws-west-1" || migrated["vekil"].(map[string]any)["migration"] != "completed" {
		t.Fatalf("migration was not completed: %v", migrated)
	}
	conversationWebSocketTurn(t, conn, map[string]any{"previous_response_id": migrated["id"], "input": input("Next west turn.")})
	_ = conn.Close()
	stopConversationAPIHandler(t, h)
	server.Close()
	h, _ = newConversationAPIHandler(t, transport, &cfg)
	server = startResponsesWebSocketProxyServer(t, h)
	conn = mustDialResponsesWebSocket(t, server, nil)
	conversationWebSocketTurn(t, conn, map[string]any{"previous_response_id": "ws-west-2", "input": input("Reconnect after restart.")})
	conversationWebSocketTurn(t, conn, map[string]any{"previous_response_id": "ws-east-1", "input": input("Branch from original east answer.")})
	mu.Lock()
	defer mu.Unlock()
	if eastSends.Load() != 3 || westSends.Load() != 4 || len(westBodies) != 4 {
		t.Fatalf("unexpected physical sends east=%d west=%d", eastSends.Load(), westSends.Load())
	}
	for _, text := range []string{"Keep the initial instruction.", "Original question.", "The original answer.", "Continue after outage."} {
		if !strings.Contains(westBodies[0], text) {
			t.Errorf("migration lost %q", text)
		}
	}
	if !strings.Contains(westBodies[2], "Next west turn.") || !strings.Contains(westBodies[2], "Answer for ws-west-2") {
		t.Fatal("reconnect lost saved west history")
	}
	if strings.Contains(westBodies[3], "Next west turn.") || strings.Contains(westBodies[3], "Answer for ws-west") {
		t.Fatal("older branch acquired future west history")
	}
	route, _ := h.resolveModelRouteForRequest("coding", providerEndpointResponses)
	owner := h.stateBindings.lookup(stateBindingTypeResponseID, "ws-east-1")
	if h.stateBindings.ownerTarget(owner.owner, route) != "east" {
		t.Fatal("old response ownership changed")
	}
}

func TestConversationMigrationWebSocketUnknownReconnect(t *testing.T) {
	var sends atomic.Int32
	h, _ := newConversationAPIHandler(t, routeExecutorRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/models") {
			return routeExecutorTestResponse(req, 200, nil, `{"data":[]}`), nil
		}
		sends.Add(1)
		return nil, errors.New("unexpected send")
	}), nil)
	conn := mustDialResponsesWebSocket(t, startResponsesWebSocketProxyServer(t, h), nil)
	defer func() { _ = conn.Close() }()
	if err := conn.WriteJSON(map[string]any{"type": "response.create", "model": "coding", "previous_response_id": "missing", "input": []any{map[string]any{"role": "user", "content": "continue"}}}); err != nil {
		t.Fatal(err)
	}
	frame := mustReadWebSocketJSONSkipMetadata(t, conn)
	encoded, _ := json.Marshal(frame)
	if frame["type"] != "error" || !bytes.Contains(encoded, []byte("conversation_history_unavailable")) || sends.Load() != 0 {
		t.Fatalf("unknown reconnect: %s sends=%d", encoded, sends.Load())
	}
}

func TestConversationMigrationWebSocketStagingPreservesSavedSource(t *testing.T) {
	var sends atomic.Int32
	h, _ := newConversationAPIHandler(t, routeExecutorRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/models") {
			return routeExecutorTestResponse(req, 200, nil, `{"data":[]}`), nil
		}
		number := sends.Add(1)
		if number == 2 && strings.HasPrefix(req.URL.Host, "east.") {
			return nil, errors.New("prewrite outage")
		}
		if number == 3 {
			body, _ := io.ReadAll(req.Body)
			req.Body = io.NopCloser(bytes.NewReader(body))
			for _, want := range []string{"Original instruction.", "Initial request.", "Initial answer.", "Staged input.", "Generate now.", "current_tool"} {
				if !bytes.Contains(body, []byte(want)) {
					t.Errorf("staging lost %q", want)
				}
			}
			if bytes.Contains(body, []byte("staged_tool")) {
				t.Error("staging retained a replaced tool catalog")
			}
		}
		return conversationResponse(t, req, fmt.Sprintf("staged-%d", number), conversationText("Initial answer.")), nil
	}), nil)
	conn := mustDialResponsesWebSocket(t, startResponsesWebSocketProxyServer(t, h), nil)
	defer func() { _ = conn.Close() }()
	first := conversationWebSocketTurn(t, conn, map[string]any{"instructions": "Original instruction.", "input": "Initial request."})
	if err := conn.WriteJSON(map[string]any{"type": "response.create", "model": "coding", "store": false, "generate": false, "previous_response_id": first["id"], "input": []any{conversationToolCatalog("staged_tool"), map[string]any{"role": "user", "content": "Staged input."}}}); err != nil {
		t.Fatal(err)
	}
	var stagedID string
	for stagedID == "" {
		frame := mustReadWebSocketJSONSkipMetadata(t, conn)
		if frame["type"] == "response.completed" {
			stagedID = frame["response"].(map[string]any)["id"].(string)
		} else if frame["type"] != "response.created" {
			t.Fatalf("staging failed: %v", frame)
		}
	}
	if sends.Load() != 1 {
		t.Fatal("staging dispatched inference")
	}
	completed := conversationWebSocketTurn(t, conn, map[string]any{"previous_response_id": stagedID, "input": []any{conversationToolCatalog("current_tool"), map[string]any{"role": "user", "content": "Generate now."}}})
	if completed["vekil"].(map[string]any)["migration"] != "completed" || sends.Load() != 3 {
		t.Fatalf("staged continuation failed to migrate: %v sends=%d", completed, sends.Load())
	}
}

func TestConversationMigrationWebSocketFreshStaging(t *testing.T) {
	var sends atomic.Int32
	h, _ := newConversationAPIHandler(t, routeExecutorRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/models") {
			return routeExecutorTestResponse(req, 200, nil, `{"data":[]}`), nil
		}
		body, _ := io.ReadAll(req.Body)
		req.Body = io.NopCloser(bytes.NewReader(body))
		for _, text := range []string{"First staged input.", "Second staged input.", "Generate now."} {
			if bytes.Count(body, []byte(text)) != 1 {
				t.Errorf("generated request lost or duplicated %q: %s", text, body)
			}
		}
		if bytes.Contains(body, []byte("vekil-ws-")) {
			t.Error("synthetic staging ID reached the provider")
		}
		return conversationResponse(t, req, fmt.Sprintf("fresh-%d", sends.Add(1)), conversationText("Generated answer.")), nil
	}), nil)
	conn := mustDialResponsesWebSocket(t, startResponsesWebSocketProxyServer(t, h), nil)
	defer func() { _ = conn.Close() }()
	var stagedID string
	for _, input := range []string{"First staged input.", "Second staged input."} {
		request := map[string]any{"type": "response.create", "model": "coding", "store": false, "generate": false, "input": input}
		if stagedID != "" {
			request["previous_response_id"] = stagedID
		}
		if err := conn.WriteJSON(request); err != nil {
			t.Fatal(err)
		}
		if frame := mustReadWebSocketJSONSkipMetadata(t, conn); frame["type"] != "response.created" {
			t.Fatalf("staging did not start: %v", frame)
		}
		frame := mustReadWebSocketJSONSkipMetadata(t, conn)
		if frame["type"] != "response.completed" {
			t.Fatalf("staging did not complete: %v", frame)
		}
		stagedID = websocketResponseID(t, frame)
		if !strings.HasPrefix(stagedID, "vekil-ws-") || sends.Load() != 0 {
			t.Fatalf("staging dispatched inference: id=%q sends=%d", stagedID, sends.Load())
		}
	}
	response := conversationWebSocketTurn(t, conn, map[string]any{"previous_response_id": stagedID, "input": "Generate now."})
	conversationWebSocketTurn(t, conn, map[string]any{"previous_response_id": response["id"], "input": "Continue."})
	if sends.Load() != 2 {
		t.Fatalf("generation and continuation sends = %d", sends.Load())
	}
}

func TestConversationMigrationWebSocketIndependentImport(t *testing.T) {
	var sends atomic.Int32
	h, _ := newConversationAPIHandler(t, routeExecutorRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/models") {
			return routeExecutorTestResponse(req, 200, nil, `{"data":[]}`), nil
		}
		sends.Add(1)
		body, _ := io.ReadAll(req.Body)
		req.Body = io.NopCloser(bytes.NewReader(body))
		if bytes.Contains(body, []byte("previous_response_id")) || !bytes.Contains(body, []byte("Earlier answer.")) {
			t.Error("independent import retained foreign lineage or lost history")
		}
		return conversationResponse(t, req, "imported", conversationText("continued")), nil
	}), nil)
	conn := mustDialResponsesWebSocket(t, startResponsesWebSocketProxyServer(t, h), nil)
	defer func() { _ = conn.Close() }()
	conversationWebSocketTurn(t, conn, map[string]any{
		"previous_response_id": "foreign-response",
		"headers":              map[string]string{"X-Vekil-History-Complete": "true"},
		"input":                []any{map[string]any{"role": "user", "content": "Earlier question."}, conversationText("Earlier answer."), map[string]any{"role": "user", "content": "Continue."}},
	})
	if sends.Load() != 1 {
		t.Fatalf("import sends = %d", sends.Load())
	}
}

func TestConversationMigrationWebSocketStagedIndependentImport(t *testing.T) {
	for _, reset := range []bool{false, true} {
		t.Run(fmt.Sprintf("reset=%t", reset), func(t *testing.T) {
			var sends atomic.Int32
			h, _ := newConversationAPIHandler(t, routeExecutorRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				if strings.HasSuffix(req.URL.Path, "/models") {
					return routeExecutorTestResponse(req, 200, nil, `{"data":[]}`), nil
				}
				body, _ := io.ReadAll(req.Body)
				req.Body = io.NopCloser(bytes.NewReader(body))
				for _, text := range []string{"Earlier question.", "Earlier answer.", "finished once", "Staged request.", "Generate now."} {
					if bytes.Count(body, []byte(text)) != 1 {
						t.Errorf("staged import lost or duplicated %q: %s", text, body)
					}
				}
				if req.Header.Get("X-Vekil-History-Complete") != "" || bytes.Contains(body, []byte("previous_response_id")) {
					t.Error("staged import forwarded its assertion or foreign lineage")
				}
				return conversationResponse(t, req, fmt.Sprintf("imported-%d", sends.Add(1)), conversationText("Generated answer.")), nil
			}), nil)
			conn := mustDialResponsesWebSocket(t, startResponsesWebSocketProxyServer(t, h), nil)
			defer func() { _ = conn.Close() }()
			stage := func(previousID string, input any, headers map[string]string) string {
				t.Helper()
				request := map[string]any{"type": "response.create", "model": "coding", "store": false, "generate": false, "input": input, "headers": headers}
				if previousID != "" {
					request["previous_response_id"] = previousID
				}
				if err := conn.WriteJSON(request); err != nil {
					t.Fatal(err)
				}
				if frame := mustReadWebSocketJSONSkipMetadata(t, conn); frame["type"] != "response.created" {
					t.Fatalf("staging did not start: %v", frame)
				}
				frame := mustReadWebSocketJSONSkipMetadata(t, conn)
				if frame["type"] != "response.completed" || sends.Load() != 0 {
					t.Fatalf("staging failed or dispatched inference: %v, sends=%d", frame, sends.Load())
				}
				return websocketResponseID(t, frame)
			}
			history := []any{
				map[string]any{"role": "user", "content": "Earlier question."}, conversationText("Earlier answer."),
				map[string]any{"type": "function_call", "call_id": "imported-call", "name": "local_tool", "arguments": "{}"},
				map[string]any{"type": "function_call_output", "call_id": "imported-call", "output": "finished once"},
			}
			stagedID := stage("foreign-response", history, map[string]string{"X-Vekil-History-Complete": "true"})
			stagedID = stage(stagedID, "Staged request.", nil)
			if reset {
				stagedID = stage("", history, nil)
				if err := conn.WriteJSON(map[string]any{"type": "response.create", "model": "coding", "store": false, "previous_response_id": stagedID, "input": "Generate now."}); err != nil {
					t.Fatal(err)
				}
				frame := mustReadWebSocketJSONSkipMetadata(t, conn)
				encoded, _ := json.Marshal(frame)
				if frame["type"] != "error" || !bytes.Contains(encoded, []byte("conversation_history_unavailable")) || sends.Load() != 0 {
					t.Fatalf("reset inherited an unrelated completeness assertion: %s, sends=%d", encoded, sends.Load())
				}
				return
			}
			response := conversationWebSocketTurn(t, conn, map[string]any{"previous_response_id": stagedID, "input": "Generate now."})
			conversationWebSocketTurn(t, conn, map[string]any{"previous_response_id": response["id"], "input": "Continue."})
			if sends.Load() != 2 {
				t.Fatalf("import generation and continuation sends = %d", sends.Load())
			}
		})
	}
}

type compactionSend struct {
	headers http.Header
	body    string
}

type compactionSocket struct {
	*testing.T
	conn            *websocket.Conn
	model, previous string
	sends           chan compactionSend
}

func compactionInput(tokens string) []any {
	var input []any
	for _, token := range strings.Fields(tokens) {
		name, isCatalog := strings.CutPrefix(token, "catalog:")
		switch {
		case isCatalog:
			input = append(input, conversationToolCatalog(name))
		case token == "compact":
			input = append(input, map[string]any{"type": "compaction_trigger"})
		case token == "image":
			input = append(input, map[string]any{"role": "user", "content": []any{map[string]any{"type": "input_image", "image_url": "data:image/png;base64,AA=="}}})
		default:
			input = append(input, map[string]any{"role": "user", "content": token})
		}
	}
	return input
}

func (s *compactionSocket) dial(server *httptest.Server, headers http.Header) {
	s.conn = mustDialResponsesWebSocket(s.T, server, headers)
	s.Cleanup(func() { _ = s.conn.Close() })
}

func (s *compactionSocket) turn(input string, fields map[string]any) string {
	s.Helper()
	request := map[string]any{"type": "response.create", "model": s.model, "store": false, "input": compactionInput(input), "previous_response_id": s.previous}
	maps.Copy(request, fields)
	if err := s.conn.WriteJSON(request); err != nil {
		s.Fatal(err)
	}
	frame, compacted := map[string]any{}, false
	for frame["type"] != "response.completed" {
		frame = mustReadWebSocketJSONSkipMetadata(s.T, s.conn, 10*time.Second)
		if frame["type"] == "error" || frame["type"] == "response.failed" {
			s.Fatalf("%q failed: %v", input, frame)
		}
		item, _ := frame["item"].(map[string]any)
		compacted = compacted || item["type"] == "compaction"
	}
	s.previous = frame["response"].(map[string]any)["id"].(string)
	want := strings.HasSuffix(input, "compact")
	if compacted != want || strings.HasPrefix(s.previous, syntheticCompactionResponseIDPrefix) != want {
		s.Fatalf("%q: id=%q compacted=%v", input, s.previous, compacted)
	}
	if fields["generate"] == false {
		return ""
	}
	body := (<-s.sends).body
	if strings.Contains(body, "compaction_trigger") || strings.Contains(body, "previous_response_id") {
		s.Fatalf("%q reached the upstream unresolved: %s", input, body)
	}
	return body
}

func compactionTransport(t *testing.T, sends chan<- compactionSend, eastDown *atomic.Bool) routeExecutorRoundTripFunc {
	return func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/models") {
			return routeExecutorTestResponse(req, http.StatusOK, nil, `{"data":[]}`), nil
		}
		if eastDown.Load() && strings.HasPrefix(req.URL.Host, "east.") {
			return nil, &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}
		}
		body, _ := io.ReadAll(req.Body)
		sends <- compactionSend{req.Header.Clone(), string(body)}
		req.Body = io.NopCloser(strings.NewReader(string(body)))
		text := "original-answer"
		if !strings.Contains(string(body), `"stream":true`) {
			text = "checkpoint-summary"
		}
		return conversationResponse(t, req, "resp-"+uuid.NewString(), conversationText(text)), nil
	}
}

func TestResponsesWebSocketCompactionTriggerIsNotProviderState(t *testing.T) {
	for _, mode := range []string{"durable", "memory"} {
		t.Run(mode, func(t *testing.T) {
			store, _ := newDurableStoreFixture(t, 32)
			if mode == "memory" {
				closeDurableStoreFixture(t, store)
				store, _ = newStateBindingStore(stateBindingStoreConfig{})
			}
			h, _ := durableWireHandler(t, store, explicitRouteTestProvider("issuer", "http://issuer.example", "fixture-key"))
			s := &compactionSocket{T: t, model: "public-model", sends: make(chan compactionSend, 8)}
			h.client = &http.Client{Transport: compactionTransport(t, s.sends, new(atomic.Bool))}
			h.responsesWS = ResponsesWebSocketConfig{Enabled: true}
			s.dial(startResponsesWebSocketProxyServer(t, h), nil)
			s.turn("q1 compact", nil)
			if got := store.lookup(stateBindingTypeResponseID, s.previous); got.outcome != stateBindingLookupUnknown {
				t.Fatalf("proxy response id was bound as provider state: %+v", got)
			}
			if body := s.turn("q2", nil); !strings.Contains(body, "checkpoint-summary") {
				t.Fatalf("continuation lost the checkpoint: %s", body)
			}
		})
	}
}

func TestResponsesWebSocketCompactionKeepsToolsAndRequestMetadata(t *testing.T) {
	h := newTestProxyHandler(t, http.NotFound)
	s := &compactionSocket{T: t, model: "gpt-5.4", sends: make(chan compactionSend, 8)}
	h.client = &http.Client{Transport: compactionTransport(t, s.sends, new(atomic.Bool))}
	h.responsesWS = ResponsesWebSocketConfig{Enabled: true, AutoCompactMaxItems: 4, AutoCompactMaxBytes: 1 << 20, AutoCompactKeepTail: 1}
	s.dial(startResponsesWebSocketProxyServer(t, h), http.Header{"X-Initiator": {"agent"}, "X-Interaction-Id": {"interaction-1"}})
	s.turn("catalog:edit_once q1", nil)
	s.turn("compact", nil)
	if body := s.turn("q2", nil); strings.Count(body, "edit_once") != 1 {
		t.Fatalf("continuation lost or duplicated the tool catalog: %s", body)
	}
	s.turn("q3 q4 q5", nil)
	select {
	case send := <-s.sends:
		if strings.Contains(send.body, `"stream":true`) || send.headers.Get("X-Initiator") != "agent" || send.headers.Get("X-Interaction-Id") != "interaction-1" {
			t.Fatalf("automatic compaction headers = %v body = %s, want the turn's request metadata", send.headers, send.body)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("automatic compaction was not sent")
	}
}

func TestConversationMigrationWebSocketCompaction(t *testing.T) {
	t.Parallel()
	type step struct {
		in         string
		want, omit string
		fields     map[string]any
		before     func(redial func(), eastDown *atomic.Bool)
	}
	context := func(name string) map[string]any {
		return map[string]any{"instructions": name + "-instruction", "tools": []any{map[string]any{"type": "function", "name": name + "-tool", "parameters": map[string]any{"type": "object"}}}}
	}
	const saved, replaced = "saved-instruction saved-tool", "new-instruction new-tool"
	staged := map[string]any{"generate": false}
	down := func(_ func(), eastDown *atomic.Bool) { eastDown.Store(true) }
	up := func(_ func(), eastDown *atomic.Bool) { eastDown.Store(false) }
	scenarios := map[string][]step{
		"continues past the automatic threshold": {
			{in: "q1", want: "q1"}, {in: "compact", want: "q1 original-answer"},
			{in: "q2", want: "checkpoint-summary q2", omit: "q1"}, {in: "q3", want: "checkpoint-summary q2 q3"}, {in: "q4", want: "q2 q3 q4"},
			{in: "compact", want: "checkpoint-summary q4"}, {in: "q5", want: "checkpoint-summary q5", omit: "q4"},
		},
		"accepts resent, omitted, and replaced context": {
			{in: "q1", want: saved, fields: context("saved")}, {in: "compact"},
			{in: "q2", want: saved, fields: context("saved")}, {in: "q3", want: saved},
			{in: "q4", want: replaced, omit: saved, fields: context("new")}, {in: "q5", want: replaced, omit: saved},
			{in: "compact", fields: map[string]any{"instructions": "compact-instruction"}}, {in: "q6", want: "compact-instruction new-tool", omit: "new-instruction saved-tool"},
			{in: "q7 compact", fields: map[string]any{"previous_response_id": nil, "instructions": "supplied-instruction"}}, {in: "q8", want: "supplied-instruction", omit: "compact-instruction new-tool"},
		},
		"stays on the failover target": {
			{in: "q1", want: "deployment-west", before: down}, {in: "compact", want: "deployment-west", before: up}, {in: "q2", want: "deployment-west"},
		},
		"keeps unsupported content on the failover target": {
			{in: "q1", want: "deployment-west", before: down}, {in: "image", want: "deployment-west", before: up, fields: map[string]any{"previous_response_id": nil}},
		},
		"moves to the recovered primary after reconnecting": {
			{in: "q1", want: "deployment-west", before: down},
			{in: "compact", want: "q1 deployment-east", before: func(redial func(), eastDown *atomic.Bool) { eastDown.Store(false); redial() }},
			{in: "q2", want: "q2 deployment-east"},
		},
	}
	for _, catalog := range []string{"saved", "new"} {
		compact, want, omit := "compact", saved+" saved-catalog", "new-catalog"
		if catalog == "new" {
			compact, want, omit = "catalog:new-catalog compact", saved+" new-catalog", "saved-catalog"
		}
		first, follow := step{in: "catalog:saved-catalog q1", fields: context("saved")}, []step{{in: "q2", want: want, omit: omit}, {in: "q3", want: want, omit: omit}}
		scenarios["continues with the "+catalog+" catalog"] = append([]step{first, {in: compact, want: "q1"}}, follow...)
		scenarios["continues a staged turn with the "+catalog+" catalog"] = append([]step{first, {in: "staged", fields: staged}, {in: compact, want: "q1 staged"}}, follow...)
	}
	for name, steps := range scenarios {
		t.Run(name, func(t *testing.T) {
			var eastDown atomic.Bool
			s := &compactionSocket{T: t, model: "coding", sends: make(chan compactionSend, 8)}
			h, _ := newConversationAPIHandler(t, compactionTransport(t, s.sends, &eastDown), nil,
				WithResponsesWebSocketConfig(ResponsesWebSocketConfig{Enabled: true, AutoCompactMaxItems: 3, AutoCompactMaxBytes: 1 << 20, AutoCompactKeepTail: 1}))
			server := startResponsesWebSocketProxyServer(t, h)
			redial := func() { s.dial(server, nil) }
			redial()
			for _, step := range steps {
				if step.before != nil {
					step.before(redial, &eastDown)
				}
				body := s.turn(step.in, step.fields)
				for _, value := range strings.Fields(step.want) {
					if strings.Count(body, value) != 1 {
						t.Fatalf("%q carries %q %d times: %s", step.in, value, strings.Count(body, value), body)
					}
				}
				for _, value := range strings.Fields(step.omit) {
					if strings.Contains(body, value) {
						t.Fatalf("%q still carries %q: %s", step.in, value, body)
					}
				}
			}
		})
	}
}
