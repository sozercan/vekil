package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func copilotFusionTestPlan(mode, pattern string, steps ...string) string {
	type step struct {
		Role            string `json:"role"`
		ModelID         string `json:"model_id"`
		ReasoningEffort string `json:"reasoning_effort,omitempty"`
	}
	planSteps := make([]step, 0, len(steps))
	for _, raw := range steps {
		parts := strings.Split(raw, ":")
		planned := step{Role: parts[0], ModelID: parts[1]}
		if len(parts) > 2 {
			planned.ReasoningEffort = parts[2]
		}
		planSteps = append(planSteps, planned)
	}
	encoded, _ := json.Marshal(map[string]any{
		"fusion_mode":    mode,
		"fusion_pattern": pattern,
		"plan_version":   "2",
		"policy_version": mode + "_test",
		"matched_rule":   "test_rule",
		"hydra_scores":   map[string]any{"reasoning": 0.5},
		"context_window": 2,
		"steps":          planSteps,
		"session":        map[string]any{"token": "plan-token", "expires_at": time.Now().Add(24 * time.Hour).Unix()},
	})
	return string(encoded)
}

func copilotFusionSendField(t *testing.T, body []byte, path ...string) any {
	t.Helper()
	var value any
	if err := json.Unmarshal(body, &value); err != nil {
		t.Fatalf("decode sent body: %v", err)
	}
	for _, key := range path {
		object, ok := value.(map[string]any)
		if !ok {
			return nil
		}
		value = object[key]
	}
	return value
}

func TestCopilotFusionMaxSoloPlanForcesEffortOnChat(t *testing.T) {
	upstream := newCopilotFusionTestUpstream(t, "unused")
	upstream.plan.Store(copilotFusionTestPlan("hydrafusion-max", "solo", "generation:chat-model:xhigh"))
	h := newCopilotFusionTestHandler(t, upstream)

	recorder := serveCopilotFusionTestRequest(h.HandleOpenAIChatCompletions, "/v1/chat/completions", `{"model":"copilot-fusion-max","reasoning_effort":"low","messages":[{"role":"user","content":"design the outbox"}]}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", recorder.Code, recorder.Body.String())
	}
	if upstream.autoCalls.Load() != 0 || upstream.planCalls.Load() != 1 {
		t.Fatalf("auto/plan calls = %d/%d", upstream.autoCalls.Load(), upstream.planCalls.Load())
	}
	upstream.mu.Lock()
	planBody, versions := upstream.planBody[0], upstream.versions
	upstream.mu.Unlock()
	if planBody["prompt"] != "design the outbox" || planBody["fusion_mode"] != "hydrafusion-max" || planBody["plan_version"] != "2" || len(planBody) != 3 {
		t.Fatalf("plan request = %+v", planBody)
	}
	if versions[copilotEndpointFusionPlan] != copilotFusionPlanAPIVersion || versions[copilotEndpointMeta] != copilotMetaAPIVersion {
		t.Fatalf("API versions = %+v", versions)
	}
	sends := upstream.recordedSends()
	if len(sends) != 1 || sends[0].model != "chat-model" || sends[0].token != "plan-token" {
		t.Fatalf("sends = %+v", sends)
	}
	if got := copilotFusionSendField(t, sends[0].body, "reasoning_effort"); got != "xhigh" {
		t.Fatalf("reasoning_effort = %v, want the planned effort", got)
	}
}

func TestCopilotFusionHighSoloPlanForcesEffortOnResponses(t *testing.T) {
	upstream := newCopilotFusionTestUpstream(t, "unused")
	upstream.plan.Store(copilotFusionTestPlan("hydrafusion", "solo", "generation:resp-model:max"))
	h := newCopilotFusionTestHandler(t, upstream)

	recorder := serveCopilotFusionTestRequest(h.HandleResponses, "/v1/responses", `{"model":"copilot-fusion-high","reasoning":{"effort":"low","summary":"auto"},"input":"refactor"}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", recorder.Code, recorder.Body.String())
	}
	sends := upstream.recordedSends()
	if len(sends) != 1 || sends[0].path != providerEndpointResponses || sends[0].model != "resp-model" || sends[0].token != "plan-token" {
		t.Fatalf("sends = %+v", sends)
	}
	if got := copilotFusionSendField(t, sends[0].body, "reasoning", "effort"); got != "max" {
		t.Fatalf("reasoning.effort = %v", got)
	}
	if got := copilotFusionSendField(t, sends[0].body, "reasoning", "summary"); got != "auto" {
		t.Fatalf("reasoning.summary = %v, want the client value kept", got)
	}
}

func TestCopilotFusionSoloPlanForcesEffortOnAnthropicAndChatOverResponses(t *testing.T) {
	upstream := newCopilotFusionTestUpstream(t, "unused")
	upstream.plan.Store(copilotFusionTestPlan("hydrafusion-max", "solo", "generation:claude-model:max"))
	h := newCopilotFusionTestHandler(t, upstream)

	recorder := serveCopilotFusionTestRequest(h.HandleAnthropicMessages, "/v1/messages", `{"model":"copilot-fusion-max","max_tokens":64,"messages":[{"role":"user","content":"review the patch"}]}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("anthropic status = %d body=%s", recorder.Code, recorder.Body.String())
	}
	upstream.plan.Store(copilotFusionTestPlan("hydrafusion-max", "solo", "generation:resp-model:high"))
	recorder = serveCopilotFusionTestRequest(h.HandleOpenAIChatCompletions, "/v1/chat/completions", `{"model":"copilot-fusion-max","messages":[{"role":"user","content":"another task"}]}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("chat status = %d body=%s", recorder.Code, recorder.Body.String())
	}
	sends := upstream.recordedSends()
	if len(sends) != 2 {
		t.Fatalf("sends = %+v", sends)
	}
	if sends[0].path != providerEndpointMessages || copilotFusionSendField(t, sends[0].body, "output_config", "effort") != "max" {
		t.Fatalf("anthropic send = %+v body=%s", sends[0], sends[0].body)
	}
	if sends[1].path != providerEndpointResponses || copilotFusionSendField(t, sends[1].body, "reasoning", "effort") != "high" || sends[1].token != "plan-token" {
		t.Fatalf("chat-over-responses send = %+v body=%s", sends[1], sends[1].body)
	}
}

func TestCopilotFusionSoloPlanWithoutEffortKeepsClientEffort(t *testing.T) {
	upstream := newCopilotFusionTestUpstream(t, "unused")
	upstream.plan.Store(copilotFusionTestPlan("hydrafusion", "solo", "generation:chat-model"))
	h := newCopilotFusionTestHandler(t, upstream)

	recorder := serveCopilotFusionTestRequest(h.HandleOpenAIChatCompletions, "/v1/chat/completions", `{"model":"copilot-fusion-high","reasoning_effort":"medium","messages":[{"role":"user","content":"task"}]}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", recorder.Code, recorder.Body.String())
	}
	sends := upstream.recordedSends()
	if len(sends) != 1 || copilotFusionSendField(t, sends[0].body, "reasoning_effort") != "medium" {
		t.Fatalf("sends = %+v", sends)
	}
}

func TestCopilotFusionPlanIsReusedAcrossTheConversation(t *testing.T) {
	upstream := newCopilotFusionTestUpstream(t, "unused")
	upstream.plan.Store(copilotFusionTestPlan("hydrafusion-max", "solo", "generation:chat-model:xhigh"))
	h := newCopilotFusionTestHandler(t, upstream)

	turns := []string{
		`{"model":"copilot-fusion-max","messages":[{"role":"user","content":"fix the build"}]}`,
		`{"model":"copilot-fusion-max","messages":[{"role":"user","content":"fix the build"},{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"sh","arguments":"{}"}}]},{"role":"tool","tool_call_id":"c1","content":"ok"}]}`,
		`{"model":"copilot-fusion-max","messages":[{"role":"user","content":"fix the build"},{"role":"assistant","content":"done"},{"role":"user","content":"now add a test"}]}`,
	}
	for index, turn := range turns {
		if index == 2 {
			upstream.plan.Store(copilotFusionTestPlan("hydrafusion-max", "solo", "generation:claude-model:max"))
		}
		if recorder := serveCopilotFusionTestRequest(h.HandleOpenAIChatCompletions, "/v1/chat/completions", turn); recorder.Code != http.StatusOK {
			t.Fatalf("turn %d status = %d body=%s", index, recorder.Code, recorder.Body.String())
		}
	}
	if got := upstream.planCalls.Load(); got != 1 {
		t.Fatalf("plan calls = %d, want one per conversation", got)
	}
	for _, send := range upstream.recordedSends() {
		if send.model != "chat-model" || send.token != "plan-token" {
			t.Fatalf("send = %+v, want the conversation's planned model", send)
		}
	}
}

func TestCopilotFusionLevelsKeepSeparateSelections(t *testing.T) {
	upstream := newCopilotFusionTestUpstream(t, "chat-model")
	upstream.plan.Store(copilotFusionTestPlan("hydrafusion", "solo", "generation:chat-model:high"))
	h := newCopilotFusionTestHandler(t, upstream)

	body := `{"model":"MODEL","messages":[{"role":"user","content":"same prompt"}]}`
	for _, model := range []string{"copilot-fusion", "copilot-fusion-high"} {
		if recorder := serveCopilotFusionTestRequest(h.HandleOpenAIChatCompletions, "/v1/chat/completions", strings.Replace(body, "MODEL", model, 1)); recorder.Code != http.StatusOK {
			t.Fatalf("%s status = %d body=%s", model, recorder.Code, recorder.Body.String())
		}
	}
	if upstream.autoCalls.Load() != 1 || upstream.planCalls.Load() != 1 {
		t.Fatalf("auto/plan calls = %d/%d, want one each", upstream.autoCalls.Load(), upstream.planCalls.Load())
	}
}

func TestCopilotFusionMultiStepPlansFailClosedBeforeInference(t *testing.T) {
	cascade := copilotFusionTestPlan("hydrafusion-max", "cascade", "draft:claude-model:xhigh", "escalation:chat-model:high", "repair:chat-model:xhigh")
	cases := map[string]struct {
		plan, handler, path, body, want string
	}{
		"critique": {
			plan:    copilotFusionTestPlan("hydrafusion-max", "critique", "draft:claude-model:xhigh", "critic:resp-model:high", "revision:claude-model:xhigh"),
			handler: "chat", path: "/v1/chat/completions",
			body: `{"model":"copilot-fusion-max","messages":[{"role":"user","content":"task"}]}`,
			want: "critique",
		},
		"cascade with tools": {
			plan: cascade, handler: "chat", path: "/v1/chat/completions",
			body: `{"model":"copilot-fusion-max","messages":[{"role":"user","content":"task"}],"tools":[{"type":"function","function":{"name":"run","parameters":{"type":"object"}}}]}`,
			want: "requests with tools",
		},
		"cascade with web search": {
			plan: cascade, handler: "chat", path: "/v1/chat/completions",
			body: `{"model":"copilot-fusion-max","messages":[{"role":"user","content":"task"}],"web_search_options":{}}`,
			want: "requests with tools",
		},
		"cascade with anthropic structured output": {
			plan: cascade, handler: "anthropic", path: "/v1/messages",
			body: `{"model":"copilot-fusion-max","max_tokens":64,"messages":[{"role":"user","content":"task"}],"output_config":{"format":{"type":"json_schema","schema":{"type":"object"}}}}`,
			want: "structured output",
		},
		"cascade on responses": {
			plan: cascade, handler: "responses", path: "/v1/responses",
			body: `{"model":"copilot-fusion-max","input":"task"}`,
			want: "Chat Completions",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			upstream := newCopilotFusionTestUpstream(t, "unused")
			upstream.plan.Store(tc.plan)
			h := newCopilotFusionTestHandler(t, upstream)
			handler := h.HandleOpenAIChatCompletions
			switch tc.handler {
			case "responses":
				handler = h.HandleResponses
			case "anthropic":
				handler = h.HandleAnthropicMessages
			}
			recorder := serveCopilotFusionTestRequest(handler, tc.path, tc.body)
			if recorder.Code != http.StatusNotImplemented || !strings.Contains(recorder.Body.String(), tc.want) || !strings.Contains(recorder.Body.String(), "retry") {
				t.Fatalf("status/body = %d/%s", recorder.Code, recorder.Body.String())
			}
			if sends := upstream.recordedSends(); len(sends) != 0 {
				t.Fatalf("sends = %+v, want none", sends)
			}
			upstream.plan.Store(copilotFusionTestPlan("hydrafusion-max", "solo", "generation:resp-model:max"))
			if recorder := serveCopilotFusionTestRequest(handler, tc.path, tc.body); recorder.Code == http.StatusNotImplemented {
				t.Fatalf("retry status = %d body=%s", recorder.Code, recorder.Body.String())
			}
			if got := upstream.planCalls.Load(); got != 2 {
				t.Fatalf("plan calls = %d, want the failed plan not cached", got)
			}
		})
	}
}

func TestCopilotFusionPlanWithUnservedModelIsNotCached(t *testing.T) {
	upstream := newCopilotFusionTestUpstream(t, "unused")
	upstream.plan.Store(copilotFusionTestPlan("hydrafusion-max", "cascade", "draft:claude-model:xhigh", "escalation:chat-model:high", "repair:missing-model:max"))
	h := newCopilotFusionTestHandler(t, upstream)
	body := `{"model":"copilot-fusion-max","messages":[{"role":"user","content":"task"}]}`

	recorder := serveCopilotFusionTestRequest(h.HandleOpenAIChatCompletions, "/v1/chat/completions", body)
	if recorder.Code != http.StatusBadGateway || !strings.Contains(recorder.Body.String(), "missing-model") {
		t.Fatalf("status/body = %d/%s", recorder.Code, recorder.Body.String())
	}
	upstream.plan.Store(copilotFusionTestPlan("hydrafusion-max", "solo", "generation:chat-model:max"))
	if recorder := serveCopilotFusionTestRequest(h.HandleOpenAIChatCompletions, "/v1/chat/completions", body); recorder.Code != http.StatusOK {
		t.Fatalf("retry status = %d body=%s", recorder.Code, recorder.Body.String())
	}
	if got := upstream.planCalls.Load(); got != 2 {
		t.Fatalf("plan calls = %d, want the rejected plan not cached", got)
	}
}

func TestCopilotFusionCascadeStepWithoutChatExecutionIsNotCached(t *testing.T) {
	upstream := newCopilotFusionTestUpstream(t, "unused")
	upstream.plan.Store(copilotFusionTestPlan("hydrafusion-max", "cascade", "draft:claude-model:xhigh", "escalation:messages-model:high", "repair:chat-model:max"))
	h := newCopilotFusionTestHandler(t, upstream)
	body := `{"model":"copilot-fusion-max","messages":[{"role":"user","content":"task"}]}`

	recorder := serveCopilotFusionTestRequest(h.HandleOpenAIChatCompletions, "/v1/chat/completions", body)
	if recorder.Code != http.StatusBadGateway || !strings.Contains(recorder.Body.String(), "messages-model") {
		t.Fatalf("status/body = %d/%s", recorder.Code, recorder.Body.String())
	}
	if sends := upstream.recordedSends(); len(sends) != 0 {
		t.Fatalf("sends = %+v, want none", sends)
	}
	upstream.plan.Store(copilotFusionTestPlan("hydrafusion-max", "solo", "generation:chat-model:max"))
	if recorder := serveCopilotFusionTestRequest(h.HandleOpenAIChatCompletions, "/v1/chat/completions", body); recorder.Code != http.StatusOK {
		t.Fatalf("retry status = %d body=%s", recorder.Code, recorder.Body.String())
	}
	if got := upstream.planCalls.Load(); got != 2 {
		t.Fatalf("plan calls = %d, want the rejected plan not cached", got)
	}
}

func TestCopilotFusionDisabledTierStopsExistingConversations(t *testing.T) {
	upstream := newCopilotFusionTestUpstream(t, "unused")
	upstream.plan.Store(copilotFusionTestPlan("hydrafusion-max", "solo", "generation:chat-model:max"))
	h := newCopilotFusionTestHandler(t, upstream)
	now := time.Now()
	h.copilotFusion.now = func() time.Time { return now }
	body := `{"model":"copilot-fusion-max","messages":[{"role":"user","content":"task"}]}`

	if recorder := serveCopilotFusionTestRequest(h.HandleOpenAIChatCompletions, "/v1/chat/completions", body); recorder.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", recorder.Code, recorder.Body.String())
	}
	upstream.meta.Store(`{"auto":{"tiers":[{"id":"hydrafusion-max","status":{"enabled":false}}]}}`)
	now = now.Add(copilotFusionTiersTTL + time.Minute)
	recorder := serveCopilotFusionTestRequest(h.HandleOpenAIChatCompletions, "/v1/chat/completions", body)
	if recorder.Code != http.StatusForbidden {
		t.Fatalf("status = %d body=%s, want the disabled tier to stop the cached plan", recorder.Code, recorder.Body.String())
	}
	if sends := upstream.recordedSends(); len(sends) != 1 {
		t.Fatalf("sends = %d, want no inference after the tier was disabled", len(sends))
	}
}

func TestCopilotFusionPlannedEffortReplacesClientEffortOnResponsesOverChat(t *testing.T) {
	upstream := newCopilotFusionTestUpstream(t, "unused")
	upstream.plan.Store(copilotFusionTestPlan("hydrafusion-max", "solo", "generation:chat-model:max"))
	h := newCopilotFusionTestHandler(t, upstream, WithResponsesOverChatModels("chat-model"))

	recorder := serveCopilotFusionTestRequest(h.HandleResponses, "/v1/responses", `{"model":"copilot-fusion-max","reasoning":{"effort":"high"},"input":"task"}`)
	if recorder.Code == http.StatusBadRequest {
		t.Fatalf("status = %d body=%s, want the client effort replaced before validation", recorder.Code, recorder.Body.String())
	}
	sends := upstream.recordedSends()
	if len(sends) != 1 || sends[0].path != providerEndpointChatCompletions {
		t.Fatalf("sends = %+v, want one Chat send", sends)
	}
	if got := copilotFusionSendField(t, sends[0].body, "reasoning_effort"); got != "max" {
		t.Fatalf("reasoning_effort = %v, want the planned effort", got)
	}
}

func TestCopilotFusionCatalogRefreshPicksUpTierChanges(t *testing.T) {
	upstream := newCopilotFusionTestUpstream(t, "chat-model")
	upstream.meta.Store(`{"auto":{"tiers":[{"id":"hydrafusion","status":{"enabled":false}}]}}`)
	h := newCopilotFusionTestHandler(t, upstream)
	now := time.Now()
	h.models.now = func() time.Time { return now }
	h.copilotFusion.now = func() time.Time { return now }
	catalog := func() string {
		recorder := httptest.NewRecorder()
		h.HandleModels(recorder, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
		return recorder.Body.String()
	}

	if body := catalog(); strings.Contains(body, CopilotFusionHighModelID) {
		t.Fatalf("catalog = %s, want High hidden while disabled", body)
	}
	upstream.meta.Store(`{"auto":{"tiers":[{"id":"hydrafusion","status":{"enabled":true}}]}}`)
	now = now.Add(time.Hour)
	if body := catalog(); !strings.Contains(body, CopilotFusionHighModelID) {
		t.Fatalf("catalog = %s, want High listed after the tier is enabled", body)
	}
	if upstream.catalog304.Load() == 0 {
		t.Fatal("refresh did not exercise the unchanged upstream catalog path")
	}
}

func TestCopilotFusionRejectsMalformedPlans(t *testing.T) {
	valid := copilotFusionTestPlan("hydrafusion-max", "solo", "generation:chat-model:max")
	cases := map[string]string{
		"invalid json":         `{"fusion_mode":`,
		"mode mismatch":        copilotFusionTestPlan("hydrafusion", "solo", "generation:chat-model:max"),
		"version mismatch":     strings.Replace(valid, `"plan_version":"2"`, `"plan_version":"1"`, 1),
		"unknown pattern":      copilotFusionTestPlan("hydrafusion-max", "swarm", "generation:chat-model:max"),
		"solo wrong role":      copilotFusionTestPlan("hydrafusion-max", "solo", "draft:chat-model:max"),
		"solo extra step":      copilotFusionTestPlan("hydrafusion-max", "solo", "generation:chat-model:max", "generation:resp-model"),
		"cascade order":        copilotFusionTestPlan("hydrafusion-max", "cascade", "draft:a", "repair:b", "escalation:c"),
		"critique reviser":     copilotFusionTestPlan("hydrafusion-max", "critique", "draft:a", "critic:b", "revision:c"),
		"unknown effort":       copilotFusionTestPlan("hydrafusion-max", "solo", "generation:chat-model:ludicrous"),
		"missing model":        copilotFusionTestPlan("hydrafusion-max", "solo", "generation:"),
		"missing token":        strings.Replace(valid, `"token":"plan-token"`, `"token":""`, 1),
		"legacy two-step plan": copilotFusionTestPlan("hydrafusion-max", "cascade", "draft:a", "escalation:b"),
	}
	for name, plan := range cases {
		t.Run(name, func(t *testing.T) {
			upstream := newCopilotFusionTestUpstream(t, "unused")
			upstream.plan.Store(plan)
			h := newCopilotFusionTestHandler(t, upstream)
			recorder := serveCopilotFusionTestRequest(h.HandleOpenAIChatCompletions, "/v1/chat/completions", `{"model":"copilot-fusion-max","messages":[{"role":"user","content":"task"}]}`)
			if recorder.Code != http.StatusBadGateway || !strings.Contains(recorder.Body.String(), "invalid plan") {
				t.Fatalf("status/body = %d/%s", recorder.Code, recorder.Body.String())
			}
			if sends := upstream.recordedSends(); len(sends) != 0 {
				t.Fatalf("sends = %+v, want none", sends)
			}
		})
	}
}

func TestCopilotFusionPlanRejectsMismatchedHeaderToken(t *testing.T) {
	_, err := validateCopilotFusionPlan(copilotFusionLevels[2], mustCopilotFusionPlan(t, copilotFusionTestPlan("hydrafusion-max", "solo", "generation:chat-model:max")), "other-token")
	if err == nil || !strings.Contains(err.Error(), "header") {
		t.Fatalf("err = %v", err)
	}
}

func mustCopilotFusionPlan(t *testing.T, raw string) copilotFusionPlan {
	t.Helper()
	var plan copilotFusionPlan
	if err := json.Unmarshal([]byte(raw), &plan); err != nil {
		t.Fatal(err)
	}
	return plan
}

func TestCopilotFusionTierGating(t *testing.T) {
	upstream := newCopilotFusionTestUpstream(t, "chat-model")
	upstream.meta.Store(`{"auto":{"tiers":[{"id":"balance","status":{"enabled":true}},{"id":"hydrafusion","status":{"enabled":true}},{"id":"hydrafusion-max","status":{"enabled":false}}]}}`)
	upstream.plan.Store(copilotFusionTestPlan("hydrafusion-max", "solo", "generation:chat-model:max"))
	h := newCopilotFusionTestHandler(t, upstream)

	recorder := httptest.NewRecorder()
	h.HandleModels(recorder, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	var catalog struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &catalog); err != nil {
		t.Fatal(err)
	}
	listed := map[string]bool{}
	for _, entry := range catalog.Data {
		listed[entry.ID] = true
	}
	if !listed[CopilotFusionModelID] || !listed[CopilotFusionHighModelID] || listed[CopilotFusionMaxModelID] {
		t.Fatalf("catalog = %+v", listed)
	}

	recorder = serveCopilotFusionTestRequest(h.HandleOpenAIChatCompletions, "/v1/chat/completions", `{"model":"copilot-fusion-max","messages":[{"role":"user","content":"task"}]}`)
	if recorder.Code != http.StatusForbidden || !strings.Contains(recorder.Body.String(), "not enabled") {
		t.Fatalf("status/body = %d/%s", recorder.Code, recorder.Body.String())
	}
	if upstream.planCalls.Load() != 0 || len(upstream.recordedSends()) != 0 {
		t.Fatal("disabled tier reached the planner or inference")
	}
	if got := upstream.metaCalls.Load(); got != 1 {
		t.Fatalf("meta calls = %d, want the tier list cached", got)
	}
}

func TestCopilotFusionCoalescesConcurrentTierDiscovery(t *testing.T) {
	t.Parallel()
	upstream := newCopilotFusionTestUpstream(t, "unused")
	upstream.plan.Store(copilotFusionTestPlan("hydrafusion", "solo", "generation:resp-model:max"))
	upstream.metaDelay.Store(int64(200 * time.Millisecond))
	h := newCopilotFusionTestHandler(t, upstream)

	const callers = 8
	codes := make(chan int, callers)
	for i := 0; i < callers; i++ {
		go func(i int) {
			body := fmt.Sprintf(`{"model":"copilot-fusion-high","messages":[{"role":"user","content":"task %d"}]}`, i)
			codes <- serveCopilotFusionTestRequest(h.HandleOpenAIChatCompletions, "/v1/chat/completions", body).Code
		}(i)
	}
	for i := 0; i < callers; i++ {
		if code := <-codes; code != http.StatusOK {
			t.Fatalf("status = %d", code)
		}
	}
	if got := upstream.metaCalls.Load(); got != 1 {
		t.Fatalf("meta calls = %d, want one shared tier discovery", got)
	}
}

func TestCopilotFusionCatalogOmitsPlannedLevelsWhenTierDiscoveryFails(t *testing.T) {
	upstream := newCopilotFusionTestUpstream(t, "chat-model")
	upstream.meta.Store(`not json`)
	h := newCopilotFusionTestHandler(t, upstream)

	recorder := httptest.NewRecorder()
	h.HandleModels(recorder, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", recorder.Code, recorder.Body.String())
	}
	body := recorder.Body.String()
	if !strings.Contains(body, `"copilot-fusion"`) || strings.Contains(body, CopilotFusionHighModelID) || strings.Contains(body, CopilotFusionMaxModelID) {
		t.Fatalf("catalog = %s", body)
	}
}

func TestCopilotFusionPlannedLevelsRespectAllowedModels(t *testing.T) {
	upstream := newCopilotFusionTestUpstream(t, "chat-model")
	h := newCopilotFusionTestHandler(t, upstream, WithAllowedModels("copilot-fusion-high", "chat-model"))
	if !h.copilotFusionEnabled(CopilotFusionHighModelID) || h.copilotFusionEnabled(CopilotFusionMaxModelID) || h.copilotFusionEnabled(CopilotFusionModelID) {
		t.Fatal("allowed models did not scope fusion levels")
	}
}

func TestCopilotFusionSessionBindingFailsClosed(t *testing.T) {
	now := time.Now()
	h := &ProxyHandler{copilotFusion: newCopilotFusionRouter()}
	h.copilotFusion.now = func() time.Time { return now }
	provider := &providerRuntime{id: "copilot", kind: providerTypeCopilot}
	source := [32]byte{1}
	session := copilotFusionSession{providerID: "copilot", model: "chat-model", token: "plan-token", source: source, expiresAt: now.Add(time.Hour)}
	request := func(session copilotFusionSession, requestSource *[32]byte) *http.Request {
		ctx := context.WithValue(context.Background(), copilotFusionSessionContextKey{}, session)
		if requestSource != nil {
			ctx = context.WithValue(ctx, copilotSourceFingerprintContextKey{}, *requestSource)
		}
		return httptest.NewRequest(http.MethodPost, "/chat/completions", nil).WithContext(ctx)
	}

	req := request(session, &source)
	if err := h.bindCopilotFusionSession(req, provider, providerEndpointChatCompletions, "chat-model"); err != nil || req.Header.Get(copilotFusionSessionTokenHeader) != "plan-token" {
		t.Fatalf("matching binding err=%v header=%q", err, req.Header.Get(copilotFusionSessionTokenHeader))
	}
	req = request(session, &source)
	if err := h.bindCopilotFusionSession(req, provider, providerEndpointChatCompletions, "other-model"); err != nil || req.Header.Get(copilotFusionSessionTokenHeader) != "" {
		t.Fatalf("other model err=%v header=%q", err, req.Header.Get(copilotFusionSessionTokenHeader))
	}
	expired := session
	expired.expiresAt = now
	other := [32]byte{2}
	for name, req := range map[string]*http.Request{
		"expired":       request(expired, &source),
		"other account": request(session, &other),
		"no account":    request(session, nil),
	} {
		err := h.bindCopilotFusionSession(req, provider, providerEndpointChatCompletions, "chat-model")
		var providerErr *providerRequestError
		if !asProviderRequestError(err, &providerErr) || providerErr.statusCode != http.StatusConflict || req.Header.Get(copilotFusionSessionTokenHeader) != "" {
			t.Fatalf("%s: err=%v header=%q", name, err, req.Header.Get(copilotFusionSessionTokenHeader))
		}
	}
}

func asProviderRequestError(err error, target **providerRequestError) bool {
	providerErr, ok := err.(*providerRequestError)
	if ok {
		*target = providerErr
	}
	return ok
}

func TestCopilotFusionReasoningEffortTouchesOnlyTheSessionModel(t *testing.T) {
	provider := &providerRuntime{id: "copilot", kind: providerTypeCopilot}
	ctx := context.WithValue(context.Background(), copilotFusionSessionContextKey{}, copilotFusionSession{providerID: "copilot", model: "chat-model", token: "t", effort: "max"})
	body := []byte(`{"model":"other-model","reasoning_effort":"low"}`)
	got, err := applyCopilotFusionReasoningEffort(ctx, provider, providerEndpointChatCompletions, body, nil)
	if err != nil || string(got) != string(body) {
		t.Fatalf("other model body = %s err=%v", got, err)
	}
	got, err = applyCopilotFusionReasoningEffort(ctx, provider, providerEndpointMessages, []byte(`{"model":"chat-model","output_config":{"format":{"type":"json_schema"}}}`), nil)
	if err != nil || !strings.Contains(string(got), `"effort":"max"`) || !strings.Contains(string(got), `"format"`) {
		t.Fatalf("messages body = %s err=%v", got, err)
	}
	if _, err := applyCopilotFusionReasoningEffort(ctx, provider, providerEndpointResponses, []byte(`{"model":"chat-model","reasoning":"high"}`), nil); err == nil {
		t.Fatal("non-object reasoning was overwritten silently")
	}
}

func TestCopilotFusionGeminiSoloPlanForcesEffort(t *testing.T) {
	upstream := newCopilotFusionTestUpstream(t, "unused")
	upstream.plan.Store(copilotFusionTestPlan("hydrafusion", "solo", "generation:chat-model:xhigh"))
	h := newCopilotFusionTestHandler(t, upstream)

	recorder := serveCopilotFusionTestRequest(h.HandleGeminiModels, "/v1beta/models/copilot-fusion-high:generateContent", `{"contents":[{"role":"user","parts":[{"text":"summarize the diff"}]}]}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", recorder.Code, recorder.Body.String())
	}
	sends := upstream.recordedSends()
	if len(sends) != 1 || sends[0].model != "chat-model" || sends[0].token != "plan-token" || copilotFusionSendField(t, sends[0].body, "reasoning_effort") != "xhigh" {
		t.Fatalf("sends = %+v", sends)
	}
}

func TestCopilotFusionGeminiRejectsAliasedSelection(t *testing.T) {
	upstream := newCopilotFusionTestUpstream(t, "unused")
	upstream.plan.Store(copilotFusionTestPlan("hydrafusion", "solo", "generation:gemini-2.5-flash:high"))
	h := newCopilotFusionTestHandler(t, upstream)

	recorder := serveCopilotFusionTestRequest(h.HandleGeminiModels, "/v1beta/models/copilot-fusion-high:generateContent", `{"contents":[{"role":"user","parts":[{"text":"summarize the diff"}]}]}`)
	if recorder.Code != http.StatusBadGateway || !strings.Contains(recorder.Body.String(), "gemini-3-flash-preview") {
		t.Fatalf("status/body = %d/%s", recorder.Code, recorder.Body.String())
	}
	if sends := upstream.recordedSends(); len(sends) != 0 {
		t.Fatalf("sends = %+v, want none", sends)
	}
}

func TestCopilotFusionTierWithoutStatusKeepsExistingConversations(t *testing.T) {
	upstream := newCopilotFusionTestUpstream(t, "unused")
	upstream.plan.Store(copilotFusionTestPlan("hydrafusion-max", "solo", "generation:chat-model:max"))
	h := newCopilotFusionTestHandler(t, upstream)
	now := time.Now()
	h.copilotFusion.now = func() time.Time { return now }
	body := `{"model":"copilot-fusion-max","messages":[{"role":"user","content":"task"}]}`

	if recorder := serveCopilotFusionTestRequest(h.HandleOpenAIChatCompletions, "/v1/chat/completions", body); recorder.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", recorder.Code, recorder.Body.String())
	}
	upstream.meta.Store(`{"auto":{"tiers":[{"id":"hydrafusion-max","status":{}}]}}`)
	now = now.Add(copilotFusionTiersTTL + time.Minute)
	if recorder := serveCopilotFusionTestRequest(h.HandleOpenAIChatCompletions, "/v1/chat/completions", body); recorder.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s, want the cached plan kept without explicit disablement", recorder.Code, recorder.Body.String())
	}
}
