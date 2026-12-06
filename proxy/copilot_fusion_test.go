package proxy

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sozercan/vekil/auth"
	"github.com/sozercan/vekil/logger"
)

const copilotFusionTestCatalog = `{"data":[
{"id":"resp-model","name":"Resp","model_picker_enabled":true,"supported_endpoints":["/responses"],"capabilities":{"type":"chat","supports":{"tool_calls":true}}},
{"id":"chat-model","name":"Chat","model_picker_enabled":true,"supported_endpoints":["/chat/completions"],"capabilities":{"type":"chat","supports":{"tool_calls":true}}},
{"id":"claude-model","name":"Claude","model_picker_enabled":true,"supported_endpoints":["/v1/messages","/chat/completions"],"capabilities":{"type":"chat","supports":{"tool_calls":true}}},
{"id":"messages-model","name":"Messages","model_picker_enabled":true,"supported_endpoints":["/v1/messages"],"capabilities":{"type":"chat","supports":{"tool_calls":true}}}
]}`

type copilotFusionTestSend struct {
	path  string
	model string
	token string
	body  []byte
}

type copilotFusionTestUpstream struct {
	t          *testing.T
	server     *httptest.Server
	selection  atomic.Value
	autoCalls  atomic.Int32
	autoFail   atomic.Bool
	mu         sync.Mutex
	autoBody   []map[string]any
	sends      []copilotFusionTestSend
	plan       atomic.Value
	meta       atomic.Value
	planCalls  atomic.Int32
	metaCalls  atomic.Int32
	planBody   []map[string]any
	versions   map[string]string
	reply      atomic.Value
	catalog304 atomic.Int32
	metaDelay  atomic.Int64
}

type copilotFusionTestReply func(copilotFusionTestSend) (int, string)

func newCopilotFusionTestUpstream(t *testing.T, selected string) *copilotFusionTestUpstream {
	t.Helper()
	fixture, err := os.ReadFile("testdata/chat_over_responses/nonstream_text.json")
	if err != nil {
		t.Fatal(err)
	}
	upstream := &copilotFusionTestUpstream{t: t, versions: map[string]string{}}
	upstream.selection.Store(selected)
	upstream.meta.Store(`{"auto":{"tiers":[{"id":"balance","status":{"enabled":true}},{"id":"hydrafusion","status":{"enabled":true}},{"id":"hydrafusion-max","status":{"enabled":true}}]}}`)
	upstream.plan.Store("")
	upstream.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && r.URL.Path == providerEndpointModels {
			w.Header().Set("ETag", `"catalog-v1"`)
			if r.Header.Get("If-None-Match") == `"catalog-v1"` {
				upstream.catalog304.Add(1)
				w.WriteHeader(http.StatusNotModified)
				return
			}
			_, _ = io.WriteString(w, copilotFusionTestCatalog)
			return
		}
		body, _ := io.ReadAll(r.Body)
		upstream.mu.Lock()
		upstream.versions[r.URL.Path] = r.Header.Get("X-Github-Api-Version")
		upstream.mu.Unlock()
		if r.URL.Path == copilotEndpointMeta {
			upstream.metaCalls.Add(1)
			time.Sleep(time.Duration(upstream.metaDelay.Load()))
			_, _ = io.WriteString(w, upstream.meta.Load().(string))
			return
		}
		if r.URL.Path == copilotEndpointFusionPlan {
			upstream.planCalls.Add(1)
			var payload map[string]any
			_ = json.Unmarshal(body, &payload)
			upstream.mu.Lock()
			upstream.planBody = append(upstream.planBody, payload)
			upstream.mu.Unlock()
			_, _ = io.WriteString(w, upstream.plan.Load().(string))
			return
		}
		if r.URL.Path == copilotEndpointAuto {
			upstream.autoCalls.Add(1)
			var payload map[string]any
			_ = json.Unmarshal(body, &payload)
			upstream.mu.Lock()
			upstream.autoBody = append(upstream.autoBody, payload)
			upstream.mu.Unlock()
			if upstream.autoFail.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = io.WriteString(w, `{"error":"unavailable"}`)
				return
			}
			model := upstream.selection.Load().(string)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"session_token":    "token-" + model,
				"expires_at":       time.Now().Add(24 * time.Hour).Unix(),
				"selected_model":   map[string]any{"id": model},
				"selection_reason": "test",
			})
			return
		}
		send := copilotFusionTestSend{
			path:  r.URL.Path,
			model: extractRequestModel(body),
			token: r.Header.Get(copilotFusionSessionTokenHeader),
			body:  body,
		}
		upstream.mu.Lock()
		upstream.sends = append(upstream.sends, send)
		upstream.mu.Unlock()
		if reply, ok := upstream.reply.Load().(copilotFusionTestReply); ok && reply != nil {
			if status, payload := reply(send); status != 0 {
				w.WriteHeader(status)
				_, _ = io.WriteString(w, payload)
				return
			}
		}
		switch r.URL.Path {
		case providerEndpointResponses:
			_, _ = w.Write(fixture)
		case providerEndpointMessages:
			_, _ = io.WriteString(w, `{"id":"msg_1","type":"message","role":"assistant","model":"claude-model","content":[{"type":"text","text":"hi"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`)
		default:
			_, _ = io.WriteString(w, `{"id":"chatcmpl-1","object":"chat.completion","model":"chat-model","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
		}
	}))
	t.Cleanup(upstream.server.Close)
	return upstream
}

func (u *copilotFusionTestUpstream) recordedSends() []copilotFusionTestSend {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]copilotFusionTestSend(nil), u.sends...)
}

func (u *copilotFusionTestUpstream) recordedAutoBodies() []map[string]any {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]map[string]any(nil), u.autoBody...)
}

func newCopilotFusionTestHandler(t *testing.T, upstream *copilotFusionTestUpstream, opts ...Option) *ProxyHandler {
	t.Helper()
	opts = append([]Option{WithCopilotBaseURL(upstream.server.URL)}, opts...)
	h, err := NewProxyHandler(auth.NewTestAuthenticator("test-token"), logger.NewWithWriter(logger.LevelError, io.Discard), opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.BeginShutdown)
	return h
}

func serveCopilotFusionTestRequest(handler http.HandlerFunc, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	handler(recorder, req)
	return recorder
}

func TestCopilotFusionChatRoutesConversationToSelectedModelWithSessionToken(t *testing.T) {
	upstream := newCopilotFusionTestUpstream(t, "chat-model")
	h := newCopilotFusionTestHandler(t, upstream)

	first := `{"model":"copilot-fusion","messages":[{"role":"system","content":"be brief"},{"role":"user","content":"fix the build"}]}`
	recorder := serveCopilotFusionTestRequest(h.HandleOpenAIChatCompletions, "/v1/chat/completions", first)
	if recorder.Code != http.StatusOK {
		t.Fatalf("first status = %d body=%s", recorder.Code, recorder.Body.String())
	}

	upstream.selection.Store("claude-model")
	second := `{"model":"copilot-fusion","messages":[{"role":"system","content":"be brief"},{"role":"user","content":"fix the build"},{"role":"assistant","content":"done"},{"role":"user","content":"now add a test"}]}`
	recorder = serveCopilotFusionTestRequest(h.HandleOpenAIChatCompletions, "/v1/chat/completions", second)
	if recorder.Code != http.StatusOK {
		t.Fatalf("second status = %d body=%s", recorder.Code, recorder.Body.String())
	}

	if got := upstream.autoCalls.Load(); got != 1 {
		t.Fatalf("auto calls = %d, want one per conversation", got)
	}
	autoBodies := upstream.recordedAutoBodies()
	if autoBodies[0]["prompt"] != "fix the build" || autoBodies[0]["tier"] != "balance" {
		t.Fatalf("auto request = %+v", autoBodies[0])
	}
	if _, present := autoBodies[0]["has_image"]; present {
		t.Fatalf("text-only auto request sent has_image: %+v", autoBodies[0])
	}
	sends := upstream.recordedSends()
	if len(sends) != 2 {
		t.Fatalf("sends = %+v", sends)
	}
	for _, send := range sends {
		if send.path != providerEndpointChatCompletions || send.model != "chat-model" || send.token != "token-chat-model" {
			t.Fatalf("send = %+v, want sticky chat-model with its session token", send)
		}
	}
}

func TestCopilotFusionNewConversationRoutesAgain(t *testing.T) {
	upstream := newCopilotFusionTestUpstream(t, "chat-model")
	h := newCopilotFusionTestHandler(t, upstream)

	for _, prompt := range []string{"first task", "second task"} {
		body := `{"model":"copilot-fusion","messages":[{"role":"user","content":"` + prompt + `"}]}`
		if recorder := serveCopilotFusionTestRequest(h.HandleOpenAIChatCompletions, "/v1/chat/completions", body); recorder.Code != http.StatusOK {
			t.Fatalf("status = %d body=%s", recorder.Code, recorder.Body.String())
		}
	}
	if got := upstream.autoCalls.Load(); got != 2 {
		t.Fatalf("auto calls = %d, want one per distinct conversation", got)
	}
}

func TestCopilotFusionLeavesOtherModelsUntouched(t *testing.T) {
	upstream := newCopilotFusionTestUpstream(t, "chat-model")
	h := newCopilotFusionTestHandler(t, upstream)

	recorder := serveCopilotFusionTestRequest(h.HandleOpenAIChatCompletions, "/v1/chat/completions", `{"model":"chat-model","messages":[{"role":"user","content":"hi"}]}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", recorder.Code, recorder.Body.String())
	}
	if got := upstream.autoCalls.Load(); got != 0 {
		t.Fatalf("auto calls = %d, want none", got)
	}
	sends := upstream.recordedSends()
	if len(sends) != 1 || sends[0].model != "chat-model" || sends[0].token != "" {
		t.Fatalf("sends = %+v, want direct send without a session token", sends)
	}
}

func TestCopilotFusionRespectsAllowedModels(t *testing.T) {
	upstream := newCopilotFusionTestUpstream(t, "chat-model")
	h := newCopilotFusionTestHandler(t, upstream, WithAllowedModels("chat-model"))

	recorder := serveCopilotFusionTestRequest(h.HandleOpenAIChatCompletions, "/v1/chat/completions", `{"model":"copilot-fusion","messages":[{"role":"user","content":"hi"}]}`)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("status = %d body=%s, want the allowlist to reject copilot-fusion", recorder.Code, recorder.Body.String())
	}
	if got := upstream.autoCalls.Load(); got != 0 {
		t.Fatalf("auto calls = %d, want none", got)
	}
	if sends := upstream.recordedSends(); len(sends) != 0 {
		t.Fatalf("sends = %+v, want none", sends)
	}
}

func TestCopilotFusionResponsesUsesNativeResponsesModel(t *testing.T) {
	upstream := newCopilotFusionTestUpstream(t, "resp-model")
	h := newCopilotFusionTestHandler(t, upstream)

	body := `{"model":"copilot-fusion","instructions":"sys","input":[` +
		`{"type":"message","role":"developer","content":[{"type":"input_text","text":"env"}]},` +
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"refactor the parser"}]},` +
		`{"type":"function_call","call_id":"c1","name":"shell","arguments":"{}"},` +
		`{"type":"function_call_output","call_id":"c1","output":"ok"}],"stream":false}`
	recorder := serveCopilotFusionTestRequest(h.HandleResponses, "/v1/responses", body)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", recorder.Code, recorder.Body.String())
	}
	if autoBodies := upstream.recordedAutoBodies(); len(autoBodies) != 1 || autoBodies[0]["prompt"] != "refactor the parser" {
		t.Fatalf("auto requests = %+v", autoBodies)
	}
	sends := upstream.recordedSends()
	if len(sends) != 1 || sends[0].path != providerEndpointResponses || sends[0].model != "resp-model" || sends[0].token != "token-resp-model" {
		t.Fatalf("sends = %+v", sends)
	}
}

func TestCopilotFusionResponsesRejectsChatOnlySelection(t *testing.T) {
	upstream := newCopilotFusionTestUpstream(t, "chat-model")
	h := newCopilotFusionTestHandler(t, upstream)

	recorder := serveCopilotFusionTestRequest(h.HandleResponses, "/v1/responses", `{"model":"copilot-fusion","input":"hello"}`)
	if recorder.Code != http.StatusBadRequest || !strings.Contains(recorder.Body.String(), "--responses-over-chat-models") {
		t.Fatalf("status/body = %d/%s", recorder.Code, recorder.Body.String())
	}
	if sends := upstream.recordedSends(); len(sends) != 0 {
		t.Fatalf("sends = %+v, want none", sends)
	}
}

func TestCopilotFusionChatOverResponsesSelectionKeepsSessionToken(t *testing.T) {
	upstream := newCopilotFusionTestUpstream(t, "resp-model")
	h := newCopilotFusionTestHandler(t, upstream)

	recorder := serveCopilotFusionTestRequest(h.HandleOpenAIChatCompletions, "/v1/chat/completions", `{"model":"copilot-fusion","messages":[{"role":"user","content":"hello"}]}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", recorder.Code, recorder.Body.String())
	}
	sends := upstream.recordedSends()
	if len(sends) != 1 || sends[0].path != providerEndpointResponses || sends[0].model != "resp-model" || sends[0].token != "token-resp-model" {
		t.Fatalf("sends = %+v", sends)
	}
}

func TestCopilotFusionAnthropicMessagesUsesSelectedModel(t *testing.T) {
	upstream := newCopilotFusionTestUpstream(t, "claude-model")
	h := newCopilotFusionTestHandler(t, upstream)

	body := `{"model":"copilot-fusion","max_tokens":64,"system":"sys","messages":[{"role":"user","content":[{"type":"text","text":"explain this"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAAA"}}]}]}`
	recorder := serveCopilotFusionTestRequest(h.HandleAnthropicMessages, "/v1/messages", body)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", recorder.Code, recorder.Body.String())
	}
	autoBodies := upstream.recordedAutoBodies()
	if len(autoBodies) != 1 || autoBodies[0]["prompt"] != "explain this" || autoBodies[0]["has_image"] != true {
		t.Fatalf("auto requests = %+v", autoBodies)
	}
	sends := upstream.recordedSends()
	if len(sends) != 1 || sends[0].model != "claude-model" || sends[0].token != "token-claude-model" {
		t.Fatalf("sends = %+v", sends)
	}
}

func TestCopilotFusionGeminiRewritesPathModel(t *testing.T) {
	upstream := newCopilotFusionTestUpstream(t, "chat-model")
	h := newCopilotFusionTestHandler(t, upstream)

	body := `{"contents":[{"role":"user","parts":[{"text":"summarize the diff"}]}]}`
	recorder := serveCopilotFusionTestRequest(h.HandleGeminiModels, "/v1beta/models/copilot-fusion:generateContent", body)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", recorder.Code, recorder.Body.String())
	}
	sends := upstream.recordedSends()
	if len(sends) != 1 || sends[0].model != "chat-model" || sends[0].token != "token-chat-model" {
		t.Fatalf("sends = %+v", sends)
	}
}

func TestCopilotFusionRejectsUnsupportedSurfaceLocally(t *testing.T) {
	upstream := newCopilotFusionTestUpstream(t, "resp-model")
	h := newCopilotFusionTestHandler(t, upstream)

	recorder := serveCopilotFusionTestRequest(h.HandleMemorySummarize, "/v1/memories/trace_summarize", `{"model":"copilot-fusion","raw_memories":[]}`)
	if recorder.Code != http.StatusBadRequest || !strings.Contains(recorder.Body.String(), "not supported") {
		t.Fatalf("status/body = %d/%s", recorder.Code, recorder.Body.String())
	}
	if upstream.autoCalls.Load() != 0 || len(upstream.recordedSends()) != 0 {
		t.Fatal("unsupported surface reached upstream")
	}
}

func TestCopilotFusionDecisionFailureUsesProtocolError(t *testing.T) {
	upstream := newCopilotFusionTestUpstream(t, "chat-model")
	upstream.autoFail.Store(true)
	h := newCopilotFusionTestHandler(t, upstream)
	h.maxRetries = 1

	recorder := serveCopilotFusionTestRequest(h.HandleAnthropicMessages, "/v1/messages", `{"model":"copilot-fusion","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`)
	if recorder.Code != http.StatusBadGateway {
		t.Fatalf("status = %d body=%s", recorder.Code, recorder.Body.String())
	}
	var envelope struct {
		Type  string `json:"type"`
		Error struct {
			Type string `json:"type"`
		} `json:"error"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &envelope); err != nil || envelope.Type != "error" || envelope.Error.Type != "api_error" {
		t.Fatalf("anthropic error envelope = %s", recorder.Body.String())
	}
	if len(upstream.recordedSends()) != 0 {
		t.Fatal("inference was sent without a model selection")
	}
}

func TestCopilotFusionModelsCatalogListsModel(t *testing.T) {
	upstream := newCopilotFusionTestUpstream(t, "chat-model")
	for _, enabled := range []bool{true, false} {
		var opts []Option
		if !enabled {
			opts = append(opts, WithAllowedModels("chat-model"))
		}
		h := newCopilotFusionTestHandler(t, upstream, opts...)
		recorder := httptest.NewRecorder()
		h.HandleModels(recorder, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
		if recorder.Code != http.StatusOK {
			t.Fatalf("status = %d body=%s", recorder.Code, recorder.Body.String())
		}
		listed := strings.Contains(recorder.Body.String(), `"id":"copilot-fusion"`)
		if listed != enabled {
			t.Fatalf("enabled=%v listed=%v body=%s", enabled, listed, recorder.Body.String())
		}
	}
}

func TestCopilotFusionWebSocketRejectsModel(t *testing.T) {
	upstream := newCopilotFusionTestUpstream(t, "resp-model")
	h := newCopilotFusionTestHandler(t, upstream)
	server := startResponsesWebSocketProxyServer(t, h)
	conn := mustDialResponsesWebSocket(t, server, nil)
	defer func() { _ = conn.Close() }()

	request := newResponsesWebSocketCreateRequest(nil)
	request["model"] = CopilotFusionModelID
	if err := conn.WriteJSON(request); err != nil {
		t.Fatal(err)
	}
	payload := mustReadWebSocketJSON(t, conn)
	encoded, _ := json.Marshal(payload)
	if payload["type"] != "error" || !strings.Contains(string(encoded), "disable websockets") {
		t.Fatalf("websocket response = %s", encoded)
	}
	if upstream.autoCalls.Load() != 0 || len(upstream.recordedSends()) != 0 {
		t.Fatal("websocket fusion request reached upstream")
	}
}

func TestCopilotFusionRequiresCopilotDefaultProvider(t *testing.T) {
	h := &ProxyHandler{copilotFusion: newCopilotFusionRouter(), providersState: &providerSetup{}}
	if h.copilotFusionEnabled(CopilotFusionModelID) || h.copilotFusionEnabled(CopilotFusionMaxModelID) {
		t.Fatal("copilot fusion enabled without a default Copilot provider")
	}
}

func TestCopilotFusionConversationSummary(t *testing.T) {
	first, err := parseCopilotFusionConversation(copilotFusionResponses, []byte(`{"input":[{"role":"developer","content":"env"},{"role":"user","content":"task"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	later, err := parseCopilotFusionConversation(copilotFusionResponses, []byte(`{"input":[{"role":"developer","content":"env"},{"role":"user","content":"task"},{"type":"reasoning","summary":[]},{"role":"assistant","content":[{"type":"output_text","text":"ok"}]},{"role":"user","content":[{"type":"input_text","text":"follow up"},{"type":"input_image","image_url":"data:image/png;base64,AA"}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	other, err := parseCopilotFusionConversation(copilotFusionResponses, []byte(`{"input":[{"role":"developer","content":"env"},{"role":"user","content":"another task"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if first.key == "" || first.key != later.key || first.key == other.key {
		t.Fatalf("keys first=%q later=%q other=%q", first.key, later.key, other.key)
	}
	if first.prompt != "task" || later.prompt != "follow up" || first.hasImage || !later.hasImage {
		t.Fatalf("first=%+v later=%+v", first, later)
	}

	toolOnly, err := parseCopilotFusionConversation(copilotFusionAnthropic, []byte(`{"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"t","content":"x"}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if toolOnly.prompt != "" {
		t.Fatalf("tool-result-only prompt = %q", toolOnly.prompt)
	}
	if _, err := parseCopilotFusionConversation(copilotFusionOpenAIChat, []byte(`{"messages":"bad"}`)); err == nil {
		t.Fatal("invalid chat messages parsed")
	}
}

func TestCopilotFusionRouterSessionLifecycle(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	router := newCopilotFusionRouter()
	router.now = func() time.Time { return now }
	router.maxSessions = 2
	var calls int
	var fail bool
	decide := func(_ context.Context, prompt string, _ bool) (copilotFusionSelection, error) {
		calls++
		if fail {
			return copilotFusionSelection{}, errors.New("unavailable")
		}
		return copilotFusionSelection{model: "m-" + prompt, token: "t", expiresAt: now.Add(time.Hour)}, nil
	}
	resolve := func(key, prompt string, hasImage bool) (copilotFusionSelection, error) {
		selection, _, err := router.resolve(context.Background(), copilotFusionConversation{key: key, prompt: prompt, hasImage: hasImage}, decide)
		return selection, err
	}

	if selection, err := resolve("a", "one", false); err != nil || selection.model != "m-one" {
		t.Fatalf("selection = %+v err=%v", selection, err)
	}
	if selection, _ := resolve("a", "two", false); selection.model != "m-one" || calls != 1 {
		t.Fatalf("sticky selection = %+v calls=%d", selection, calls)
	}
	if _, routed, _ := router.resolve(context.Background(), copilotFusionConversation{key: "a", prompt: "three"}, decide); routed {
		t.Fatal("reused selection reported a fresh routing decision")
	}
	if selection, _ := resolve("a", "vision", true); selection.model != "m-vision" || calls != 2 {
		t.Fatalf("image re-route = %+v calls=%d", selection, calls)
	}

	now = now.Add(56 * time.Minute)
	fail = true
	if selection, err := resolve("a", "late", false); err != nil || selection.model != "m-vision" || calls != 3 {
		t.Fatalf("near-expiry failure fallback = %+v err=%v calls=%d", selection, err, calls)
	}
	now = now.Add(5 * time.Minute)
	if _, err := resolve("a", "expired", false); err == nil {
		t.Fatal("expired session was reused after a failed decision")
	}

	fail = false
	_, _ = resolve("b", "b", false)
	_, _ = resolve("c", "c", false)
	_, _ = resolve("d", "d", false)
	router.mu.Lock()
	sessions := len(router.sessions)
	router.mu.Unlock()
	if sessions != 2 {
		t.Fatalf("sessions = %d, want bounded to 2", sessions)
	}

	if _, err := resolve("", "", false); err == nil {
		t.Fatal("empty prompt routed")
	}
	if selection, _ := resolve("", "keyless", false); selection.model != "m-keyless" {
		t.Fatalf("keyless selection = %+v", selection)
	}
	router.mu.Lock()
	_, cachedKeyless := router.sessions[""]
	router.mu.Unlock()
	if cachedKeyless {
		t.Fatal("keyless conversation was cached")
	}
}

func TestCopilotFusionRouterDecisionSurvivesLeaderCancellation(t *testing.T) {
	router := newCopilotFusionRouter()
	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	cancelLeader()
	decide := func(ctx context.Context, _ string, _ bool) (copilotFusionSelection, error) {
		if err := ctx.Err(); err != nil {
			return copilotFusionSelection{}, err
		}
		return copilotFusionSelection{model: "m", token: "t", expiresAt: time.Now().Add(time.Hour)}, nil
	}
	if selection, _, err := router.resolve(leaderCtx, copilotFusionConversation{key: "k", prompt: "p"}, decide); err != nil || selection.model != "m" {
		t.Fatalf("selection = %+v err=%v, want the shared decision to ignore the leader's cancellation", selection, err)
	}
}

func TestCopilotFusionRouterSharesConcurrentDecision(t *testing.T) {
	router := newCopilotFusionRouter()
	release := make(chan struct{})
	var calls atomic.Int32
	decide := func(context.Context, string, bool) (copilotFusionSelection, error) {
		calls.Add(1)
		<-release
		return copilotFusionSelection{model: "m", token: "t", expiresAt: time.Now().Add(time.Hour)}, nil
	}
	var wg sync.WaitGroup
	results := make(chan string, 4)
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			selection, _, err := router.resolve(context.Background(), copilotFusionConversation{key: "k", prompt: "p"}, decide)
			if err == nil {
				results <- selection.model
			}
		}()
	}
	for {
		router.mu.Lock()
		inflight := len(router.flights)
		router.mu.Unlock()
		if inflight == 1 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	time.Sleep(10 * time.Millisecond)
	close(release)
	wg.Wait()
	close(results)
	count := 0
	for model := range results {
		if model != "m" {
			t.Fatalf("model = %q", model)
		}
		count++
	}
	if count != 4 || calls.Load() != 1 {
		t.Fatalf("results=%d calls=%d, want 4 results from one decision", count, calls.Load())
	}
}

func TestCopilotFusionCompressedBodyIsDecoded(t *testing.T) {
	upstream := newCopilotFusionTestUpstream(t, "chat-model")
	h := newCopilotFusionTestHandler(t, upstream)

	var compressed bytes.Buffer
	writer := gzip.NewWriter(&compressed)
	_, _ = writer.Write([]byte(`{"model":"copilot-fusion","messages":[{"role":"user","content":"hi"}]}`))
	_ = writer.Close()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", &compressed)
	req.Header.Set("Content-Encoding", "gzip")
	recorder := httptest.NewRecorder()
	h.HandleOpenAIChatCompletions(recorder, req)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", recorder.Code, recorder.Body.String())
	}
	if sends := upstream.recordedSends(); len(sends) != 1 || sends[0].model != "chat-model" {
		t.Fatalf("sends = %+v", sends)
	}
}

func TestCopilotFusionRoutesEscapedModelID(t *testing.T) {
	upstream := newCopilotFusionTestUpstream(t, "chat-model")
	h := newCopilotFusionTestHandler(t, upstream)

	recorder := serveCopilotFusionTestRequest(h.HandleOpenAIChatCompletions, "/v1/chat/completions", `{"model":"copilot\u002dfusion","messages":[{"role":"user","content":"hi"}]}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", recorder.Code, recorder.Body.String())
	}
	if sends := upstream.recordedSends(); upstream.autoCalls.Load() != 1 || len(sends) != 1 || sends[0].model != "chat-model" || sends[0].token != "token-chat-model" {
		t.Fatalf("auto calls = %d sends = %+v", upstream.autoCalls.Load(), sends)
	}
}

func TestCopilotFusionRejectsDuplicateModelFieldBeforeRouting(t *testing.T) {
	upstream := newCopilotFusionTestUpstream(t, "chat-model")
	h := newCopilotFusionTestHandler(t, upstream)

	recorder := serveCopilotFusionTestRequest(h.HandleResponses, "/v1/responses", `{"model":"copilot-fusion","model":"copilot-fusion","input":"hi"}`)
	if recorder.Code != http.StatusBadRequest || !strings.Contains(recorder.Body.String(), "exactly one top-level model") {
		t.Fatalf("status/body = %d/%s", recorder.Code, recorder.Body.String())
	}
	if upstream.autoCalls.Load() != 0 || len(upstream.recordedSends()) != 0 {
		t.Fatal("ambiguous request reached upstream")
	}
}

func TestCopilotFusionGeminiRewritesMatchingBodyModel(t *testing.T) {
	upstream := newCopilotFusionTestUpstream(t, "chat-model")
	h := newCopilotFusionTestHandler(t, upstream)

	body := `{"model":"models/copilot-fusion","contents":[{"role":"user","parts":[{"text":"summarize"}]}]}`
	recorder := serveCopilotFusionTestRequest(h.HandleGeminiModels, "/v1beta/models/copilot-fusion:generateContent", body)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", recorder.Code, recorder.Body.String())
	}
	if sends := upstream.recordedSends(); len(sends) != 1 || sends[0].model != "chat-model" {
		t.Fatalf("sends = %+v", sends)
	}
}

func TestCopilotFusionConversationRolesAndCheckpoints(t *testing.T) {
	parse := func(surface copilotFusionSurface, body string) copilotFusionConversation {
		t.Helper()
		conversation, err := parseCopilotFusionConversation(surface, []byte(body))
		if err != nil {
			t.Fatal(err)
		}
		return conversation
	}

	trailingDeveloper := parse(copilotFusionOpenAIChat, `{"messages":[{"role":"user","content":"real task"},{"role":"developer","content":"policy reminder"}]}`)
	if trailingDeveloper.prompt != "real task" {
		t.Fatalf("prompt = %q, want the latest user text", trailingDeveloper.prompt)
	}
	if developerOnly := parse(copilotFusionOpenAIChat, `{"messages":[{"role":"developer","content":"only instructions"}]}`); developerOnly.prompt != "" {
		t.Fatalf("developer-only prompt = %q", developerOnly.prompt)
	}
	asUser := parse(copilotFusionOpenAIChat, `{"messages":[{"role":"user","content":"same"}]}`)
	asDeveloper := parse(copilotFusionOpenAIChat, `{"messages":[{"role":"developer","content":"same"},{"role":"user","content":"x"}]}`)
	if asUser.key == asDeveloper.key {
		t.Fatal("user and developer prefixes share a conversation key")
	}

	liteFirst := parse(copilotFusionResponses, `{"input":[{"type":"additional_tools","role":"developer","tools":[]},{"type":"message","role":"user","content":"task"}]}`)
	liteLater := parse(copilotFusionResponses, `{"input":[{"type":"additional_tools","role":"developer","tools":[]},{"type":"message","role":"user","content":"task"},{"type":"function_call","call_id":"c","name":"n","arguments":"{}"},{"type":"function_call_output","call_id":"c","output":"ok"}]}`)
	if liteFirst.key == "" || liteFirst.key != liteLater.key {
		t.Fatalf("additional_tools keys first=%q later=%q", liteFirst.key, liteLater.key)
	}

	before := parse(copilotFusionResponses, `{"input":[{"type":"message","role":"user","content":"task"}]}`)
	compacted := parse(copilotFusionResponses, `{"input":[{"type":"message","role":"user","content":"task"},{"type":"compaction","encrypted_content":"summary-1"},{"type":"message","role":"user","content":"next"}]}`)
	compactedLater := parse(copilotFusionResponses, `{"input":[{"type":"message","role":"user","content":"task"},{"type":"compaction","encrypted_content":"summary-1"},{"type":"message","role":"user","content":"next"},{"type":"message","role":"assistant","content":"ok"},{"type":"message","role":"user","content":"more"}]}`)
	leadingCheckpoint := parse(copilotFusionResponses, `{"input":[{"type":"compaction","encrypted_content":"summary-2"},{"type":"message","role":"user","content":"next"}]}`)
	if compacted.key == before.key || compacted.key != compactedLater.key || leadingCheckpoint.key == "" {
		t.Fatalf("checkpoint keys before=%q compacted=%q later=%q leading=%q", before.key, compacted.key, compactedLater.key, leadingCheckpoint.key)
	}
}

func TestCopilotFusionDetectsNestedImages(t *testing.T) {
	cases := map[copilotFusionSurface]string{
		copilotFusionAnthropic: `{"messages":[{"role":"user","content":"look"},{"role":"assistant","content":[{"type":"tool_use","id":"t","name":"shot","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"t","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AA"}}]}]}]}`,
		copilotFusionGemini:    `{"contents":[{"role":"user","parts":[{"text":"look"},{"inline_data":{"mime_type":"image/png","data":"AA"}}]}]}`,
	}
	for surface, body := range cases {
		conversation, err := parseCopilotFusionConversation(surface, []byte(body))
		if err != nil {
			t.Fatal(err)
		}
		if !conversation.hasImage || conversation.prompt != "look" {
			t.Fatalf("surface %d conversation = %+v", surface, conversation)
		}
	}
	functionResponse := `{"contents":[{"role":"user","parts":[{"text":"look"}]},{"role":"model","parts":[{"functionCall":{"name":"shot","args":{}}}]},{"role":"user","parts":[{"functionResponse":{"name":"shot","response":{},"parts":[{"inlineData":{"mimeType":"image/png","data":"AA"}}]}}]}]}`
	conversation, err := parseCopilotFusionConversation(copilotFusionGemini, []byte(functionResponse))
	if err != nil {
		t.Fatal(err)
	}
	if !conversation.hasImage || conversation.prompt != "look" {
		t.Fatalf("function response conversation = %+v", conversation)
	}
}

func TestCopilotFusionRouterKeepsImageSelectionOverLaterTextDecision(t *testing.T) {
	router := newCopilotFusionRouter()
	expires := time.Now().Add(time.Hour)
	imageSelection := copilotFusionSelection{model: "vision", token: "t", expiresAt: expires, withImage: true}
	decide := func(context.Context, string, bool) (copilotFusionSelection, error) {
		router.mu.Lock()
		router.sessions["k"] = &imageSelection
		router.mu.Unlock()
		return copilotFusionSelection{model: "text", token: "t2", expiresAt: expires}, nil
	}
	selection, _, err := router.resolve(context.Background(), copilotFusionConversation{key: "k", prompt: "p"}, decide)
	if err != nil {
		t.Fatal(err)
	}
	router.mu.Lock()
	stored := *router.sessions["k"]
	router.mu.Unlock()
	if selection.model != "vision" || stored.model != "vision" || !stored.withImage {
		t.Fatalf("selection=%+v stored=%+v, want the image selection published during the text decision to survive", selection, stored)
	}
}

func TestCopilotFusionGeminiRejectsMismatchedBodyModelBeforeRouting(t *testing.T) {
	upstream := newCopilotFusionTestUpstream(t, "chat-model")
	h := newCopilotFusionTestHandler(t, upstream)

	body := `{"model":"chat-model","contents":[{"role":"user","parts":[{"text":"summarize"}]}]}`
	recorder := serveCopilotFusionTestRequest(h.HandleGeminiModels, "/v1beta/models/copilot-fusion:generateContent", body)
	if recorder.Code != http.StatusBadRequest || !strings.Contains(recorder.Body.String(), "does not match path model") {
		t.Fatalf("status/body = %d/%s", recorder.Code, recorder.Body.String())
	}
	if upstream.autoCalls.Load() != 0 || len(upstream.recordedSends()) != 0 {
		t.Fatal("mismatched Gemini request reached upstream")
	}
}

func TestCopilotFusionCompactRequiresNativeResponsesSelection(t *testing.T) {
	upstream := newCopilotFusionTestUpstream(t, "chat-model")
	h := newCopilotFusionTestHandler(t, upstream, WithResponsesOverChatModels("chat-model"))

	recorder := serveCopilotFusionTestRequest(h.HandleCompact, "/v1/responses/compact", `{"model":"copilot-fusion","input":[{"type":"message","role":"user","content":"task"}]}`)
	if recorder.Code != http.StatusBadRequest || !strings.Contains(recorder.Body.String(), "for compaction") {
		t.Fatalf("status/body = %d/%s", recorder.Code, recorder.Body.String())
	}
	if sends := upstream.recordedSends(); len(sends) != 0 {
		t.Fatalf("sends = %+v, want none", sends)
	}
}

func TestCopilotFusionRouterFallbackIgnoresLeaderCancellation(t *testing.T) {
	now := time.Now()
	router := newCopilotFusionRouter()
	router.now = func() time.Time { return now }
	router.sessions["k"] = &copilotFusionSelection{model: "cached", token: "t", expiresAt: now.Add(time.Minute)}
	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	cancelLeader()
	failing := func(context.Context, string, bool) (copilotFusionSelection, error) {
		return copilotFusionSelection{}, errors.New("unavailable")
	}
	selection, _, err := router.resolve(leaderCtx, copilotFusionConversation{key: "k", prompt: "p"}, failing)
	if err != nil || selection.model != "cached" {
		t.Fatalf("selection = %+v err=%v, want the still-valid cached session", selection, err)
	}
}

func TestCopilotFusionDetectsImagesInResponsesToolOutput(t *testing.T) {
	body := `{"input":[{"type":"message","role":"user","content":"look"},{"type":"function_call","call_id":"c","name":"shot","arguments":"{}"},{"type":"function_call_output","call_id":"c","output":[{"type":"input_text","text":"screenshot"},{"type":"input_image","image_url":"data:image/png;base64,AA"}]}]}`
	conversation, err := parseCopilotFusionConversation(copilotFusionResponses, []byte(body))
	if err != nil {
		t.Fatal(err)
	}
	if !conversation.hasImage || conversation.prompt != "look" {
		t.Fatalf("conversation = %+v", conversation)
	}
}

func TestCopilotFusionRejectsStoredResponsesStateBeforeRouting(t *testing.T) {
	cases := []struct {
		name  string
		path  string
		body  string
		field string
	}{
		{"previous response with new input", "/v1/responses", `{"model":"copilot-fusion","previous_response_id":"resp_1","input":[{"type":"message","role":"user","content":"next step"}]}`, "previous_response_id"},
		{"stored conversation", "/v1/responses", `{"model":"copilot-fusion","conversation":"conv_1","input":"next step"}`, "conversation"},
		{"compact previous response", "/v1/responses/compact", `{"model":"copilot-fusion","previous_response_id":"resp_1","input":[{"type":"message","role":"user","content":"task"}]}`, "previous_response_id"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			upstream := newCopilotFusionTestUpstream(t, "resp-model")
			h := newCopilotFusionTestHandler(t, upstream)
			handler := h.HandleResponses
			if tc.path == "/v1/responses/compact" {
				handler = h.HandleCompact
			}
			recorder := serveCopilotFusionTestRequest(handler, tc.path, tc.body)
			if recorder.Code != http.StatusBadRequest || !strings.Contains(recorder.Body.String(), tc.field) {
				t.Fatalf("status/body = %d/%s", recorder.Code, recorder.Body.String())
			}
			if upstream.autoCalls.Load() != 0 || len(upstream.recordedSends()) != 0 {
				t.Fatal("stored-state continuation reached upstream")
			}
		})
	}
}

func TestCopilotFusionAllowsEmptyStoredResponsesState(t *testing.T) {
	upstream := newCopilotFusionTestUpstream(t, "resp-model")
	h := newCopilotFusionTestHandler(t, upstream)

	recorder := serveCopilotFusionTestRequest(h.HandleResponses, "/v1/responses", `{"model":"copilot-fusion","previous_response_id":null,"conversation":"","input":"hello"}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", recorder.Code, recorder.Body.String())
	}
	if upstream.autoCalls.Load() != 1 {
		t.Fatalf("auto calls = %d, want one", upstream.autoCalls.Load())
	}
}

func TestCopilotFusionStoredStateGuardLeavesOtherModelsUntouched(t *testing.T) {
	upstream := newCopilotFusionTestUpstream(t, "resp-model")
	h := newCopilotFusionTestHandler(t, upstream)

	recorder := serveCopilotFusionTestRequest(h.HandleResponses, "/v1/responses", `{"model":"resp-model","previous_response_id":"resp_1","input":"next"}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", recorder.Code, recorder.Body.String())
	}
	if upstream.autoCalls.Load() != 0 {
		t.Fatal("non-fusion request called the router")
	}
}

func TestCopilotFusionRouterKeepsConcurrentSelectionOnlyForTheSameSurface(t *testing.T) {
	expires := time.Now().Add(time.Hour)
	for name, tc := range map[string]struct {
		stored copilotFusionSurface
		want   string
	}{
		"same surface":      {stored: copilotFusionOpenAIChat, want: "first"},
		"different surface": {stored: copilotFusionResponses, want: "second"},
	} {
		t.Run(name, func(t *testing.T) {
			router := newCopilotFusionRouter()
			decide := func(context.Context, string, bool) (copilotFusionSelection, error) {
				router.mu.Lock()
				router.sessions["k"] = &copilotFusionSelection{model: "first", token: "t1", expiresAt: expires, surface: tc.stored}
				router.mu.Unlock()
				return copilotFusionSelection{model: "second", token: "t2", expiresAt: expires}, nil
			}
			selection, _, err := router.resolve(context.Background(), copilotFusionConversation{key: "k", prompt: "p", surface: copilotFusionOpenAIChat}, decide)
			if err != nil {
				t.Fatal(err)
			}
			if selection.model != tc.want {
				t.Fatalf("selection = %q, want %q", selection.model, tc.want)
			}
		})
	}
}
