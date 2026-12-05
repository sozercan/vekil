package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	CopilotFusionHighModelID = "copilot-fusion-high"
	CopilotFusionMaxModelID  = "copilot-fusion-max"

	copilotEndpointMeta         = "/meta"
	copilotEndpointFusionPlan   = "/model/fusion"
	copilotMetaAPIVersion       = "2026-09-21"
	copilotFusionPlanAPIVersion = "2026-08-01"
	copilotFusionPlanVersion    = "2"
	copilotFusionTiersTTL       = 10 * time.Minute
	copilotFusionTiersRetryTTL  = time.Minute
	copilotFusionTiersTimeout   = 5 * time.Second
)

type copilotFusionLevel struct {
	modelID string
	name    string
	mode    string
}

func (l copilotFusionLevel) planned() bool {
	return l.mode != ""
}

var copilotFusionLevels = []copilotFusionLevel{
	{modelID: CopilotFusionModelID, name: "Standard"},
	{modelID: CopilotFusionHighModelID, name: "High", mode: "hydrafusion"},
	{modelID: CopilotFusionMaxModelID, name: "Max", mode: "hydrafusion-max"},
}

func copilotFusionLevelByModelID(modelID string) (copilotFusionLevel, bool) {
	for _, level := range copilotFusionLevels {
		if level.modelID == modelID {
			return level, true
		}
	}
	return copilotFusionLevel{}, false
}

var copilotFusionReasoningEfforts = map[string]bool{"none": true, "minimal": true, "low": true, "medium": true, "high": true, "xhigh": true, "max": true}

func copilotFusionCatalogEntryFor(level copilotFusionLevel) json.RawMessage {
	if !level.planned() {
		return copilotFusionCatalogEntry
	}
	entry := map[string]any{
		"id":                    level.modelID,
		"object":                "model",
		"name":                  "Copilot Fusion " + level.name,
		"vendor":                "GitHub",
		"version":               level.modelID,
		"preview":               true,
		"model_picker_enabled":  true,
		"model_picker_category": "powerful",
		"capabilities": map[string]any{
			"family":    "copilot-fusion",
			"object":    "model_capabilities",
			"type":      "chat",
			"tokenizer": "o200k_base",
			"limits":    map[string]any{"max_context_window_tokens": 256000, "max_prompt_tokens": 128000, "max_output_tokens": 64000},
			"supports":  map[string]any{"streaming": true, "tool_calls": true, "parallel_tool_calls": true, "vision": true, "structured_outputs": true},
		},
		"supported_endpoints": []string{providerEndpointChatCompletions, providerEndpointResponses, providerEndpointMessages},
	}
	raw, _ := json.Marshal(entry)
	return raw
}

type copilotFusionTierCache struct {
	mu        sync.Mutex
	enabled   map[string]bool
	err       error
	source    [32]byte
	expiresAt time.Time
	refresh   *copilotFusionTierRefresh
}

type copilotFusionTierRefresh struct {
	source [32]byte
	done   chan struct{}
}

func (h *ProxyHandler) copilotFusionTierEnabled(ctx context.Context, provider *providerRuntime, mode string) (bool, error) {
	enabled, _, err := h.copilotFusionTierState(ctx, provider, mode)
	return enabled, err
}

func (h *ProxyHandler) copilotFusionTierState(ctx context.Context, provider *providerRuntime, mode string) (bool, bool, error) {
	source, bound := ctx.Value(copilotFusionAccountContextKey{}).([32]byte)
	if !bound {
		if credential, err := h.auth.GetCredential(ctx); err == nil {
			source = credential.SourceFingerprint
			ctx = context.WithValue(ctx, copilotFusionAccountContextKey{}, source)
		}
	}
	cache := &h.copilotFusion.tiers
	cache.mu.Lock()
	for {
		now := h.copilotFusion.now()
		if now.Before(cache.expiresAt) && cache.source == source {
			enabled, known := cache.enabled[mode]
			err := cache.err
			cache.mu.Unlock()
			return enabled, known, err
		}
		refresh := cache.refresh
		if refresh == nil || refresh.source != source {
			break
		}
		cache.mu.Unlock()
		select {
		case <-refresh.done:
		case <-ctx.Done():
			return false, false, ctx.Err()
		}
		cache.mu.Lock()
	}
	refresh := &copilotFusionTierRefresh{source: source, done: make(chan struct{})}
	leader := cache.refresh == nil
	if leader {
		cache.refresh = refresh
	}
	cache.mu.Unlock()

	enabled, err := h.fetchCopilotFusionTiers(ctx, provider)
	cache.mu.Lock()
	if err == nil || ctx.Err() == nil {
		now := h.copilotFusion.now()
		cache.enabled, cache.err, cache.source = enabled, err, source
		cache.expiresAt = now.Add(copilotFusionTiersTTL)
		if err != nil {
			cache.expiresAt = now.Add(copilotFusionTiersRetryTTL)
		}
	}
	if leader {
		cache.refresh = nil
		close(refresh.done)
	}
	cache.mu.Unlock()
	if err != nil && ctx.Err() != nil {
		return false, false, err
	}
	state, known := enabled[mode]
	return state, known, err
}

func (h *ProxyHandler) fetchCopilotFusionTiers(ctx context.Context, provider *providerRuntime) (map[string]bool, error) {
	ctx, cancel := context.WithTimeout(ctx, copilotFusionTiersTimeout)
	defer cancel()
	raw, _, err := h.doCopilotFusionRequest(ctx, provider, http.MethodGet, copilotEndpointMeta, copilotMetaAPIVersion, nil, "tier discovery", false)
	if err != nil {
		return nil, err
	}
	var meta struct {
		Auto struct {
			Tiers []struct {
				ID     string `json:"id"`
				Status struct {
					Enabled *bool `json:"enabled"`
				} `json:"status"`
			} `json:"tiers"`
		} `json:"auto"`
	}
	if err := json.Unmarshal(raw, &meta); err != nil {
		return nil, &copilotFusionError{status: http.StatusBadGateway, message: "copilot fusion tier discovery returned invalid JSON"}
	}
	enabled := make(map[string]bool, len(meta.Auto.Tiers))
	for _, tier := range meta.Auto.Tiers {
		if tier.Status.Enabled != nil {
			enabled[strings.TrimSpace(tier.ID)] = *tier.Status.Enabled
		}
	}
	return enabled, nil
}

type copilotFusionPlanStep struct {
	Role            string  `json:"role"`
	ModelID         string  `json:"model_id"`
	ReasoningEffort *string `json:"reasoning_effort"`
}

type copilotFusionPlan struct {
	FusionMode    string                  `json:"fusion_mode"`
	FusionPattern string                  `json:"fusion_pattern"`
	PlanVersion   string                  `json:"plan_version"`
	MatchedRule   string                  `json:"matched_rule"`
	Steps         []copilotFusionPlanStep `json:"steps"`
	Session       struct {
		Token     string `json:"token"`
		ExpiresAt int64  `json:"expires_at"`
	} `json:"session"`
}

func (h *ProxyHandler) requestCopilotFusionPlan(ctx context.Context, provider *providerRuntime, level copilotFusionLevel, prompt string) (copilotFusionSelection, error) {
	enabled, err := h.copilotFusionTierEnabled(ctx, provider, level.mode)
	if err != nil {
		return copilotFusionSelection{}, err
	}
	if !enabled {
		return copilotFusionSelection{}, copilotFusionTierDisabledError(level)
	}
	body, err := json.Marshal(struct {
		Prompt      string `json:"prompt"`
		FusionMode  string `json:"fusion_mode"`
		PlanVersion string `json:"plan_version"`
	}{Prompt: prompt, FusionMode: level.mode, PlanVersion: copilotFusionPlanVersion})
	if err != nil {
		return copilotFusionSelection{}, err
	}
	raw, header, err := h.doCopilotFusionRequest(ctx, provider, http.MethodPost, copilotEndpointFusionPlan, copilotFusionPlanAPIVersion, body, "planning", true)
	if err != nil {
		return copilotFusionSelection{}, err
	}
	var plan copilotFusionPlan
	if err := json.Unmarshal(raw, &plan); err != nil {
		return copilotFusionSelection{}, &copilotFusionError{status: http.StatusBadGateway, message: "copilot fusion planning returned an invalid plan"}
	}
	return validateCopilotFusionPlan(level, plan, header.Get(copilotFusionSessionTokenHeader))
}

func copilotFusionTierDisabledError(level copilotFusionLevel) error {
	return &copilotFusionError{status: http.StatusForbidden, message: fmt.Sprintf("Copilot Fusion %s is not enabled for this Copilot account", level.name)}
}

func validateCopilotFusionPlan(level copilotFusionLevel, plan copilotFusionPlan, headerToken string) (copilotFusionSelection, error) {
	invalid := func(reason string) error {
		return &copilotFusionError{status: http.StatusBadGateway, message: fmt.Sprintf("copilot fusion planning returned an invalid plan: %s", reason)}
	}
	if plan.FusionMode != level.mode {
		return copilotFusionSelection{}, invalid(fmt.Sprintf("fusion_mode %q, want %q", plan.FusionMode, level.mode))
	}
	if plan.PlanVersion != copilotFusionPlanVersion {
		return copilotFusionSelection{}, invalid(fmt.Sprintf("plan_version %q, want %q", plan.PlanVersion, copilotFusionPlanVersion))
	}
	token := strings.TrimSpace(plan.Session.Token)
	if token == "" || plan.Session.ExpiresAt <= 0 {
		return copilotFusionSelection{}, invalid("missing session token or expiry")
	}
	if headerToken = strings.TrimSpace(headerToken); headerToken != "" && headerToken != token {
		return copilotFusionSelection{}, invalid("session token header does not match the plan")
	}
	for index, step := range plan.Steps {
		if strings.TrimSpace(step.ModelID) == "" {
			return copilotFusionSelection{}, invalid(fmt.Sprintf("step %d has no model_id", index))
		}
		if step.ReasoningEffort != nil && !copilotFusionReasoningEfforts[*step.ReasoningEffort] {
			return copilotFusionSelection{}, invalid(fmt.Sprintf("step %d has unsupported reasoning_effort %q", index, *step.ReasoningEffort))
		}
	}
	selection := copilotFusionSelection{
		token:     token,
		reason:    strings.TrimSpace(plan.MatchedRule),
		expiresAt: time.Unix(plan.Session.ExpiresAt, 0),
		withImage: true,
	}
	switch plan.FusionPattern {
	case "solo":
		if !copilotFusionPlanRoles(plan.Steps, "generation") {
			return copilotFusionSelection{}, invalid("solo plan must have exactly one generation step")
		}
		step := copilotFusionStepFromPlan(plan.Steps[0])
		selection.model, selection.effort = step.model, step.effort
		return selection, nil
	case "cascade":
		if !copilotFusionPlanRoles(plan.Steps, "draft", "escalation", "repair") {
			return copilotFusionSelection{}, invalid("cascade plan must have draft, escalation, and repair steps")
		}
		selection.cascade = &copilotFusionCascade{
			draft:  copilotFusionStepFromPlan(plan.Steps[0]),
			judge:  copilotFusionStepFromPlan(plan.Steps[1]),
			repair: copilotFusionStepFromPlan(plan.Steps[2]),
		}
		selection.model, selection.effort = selection.cascade.draft.model, selection.cascade.draft.effort
		return selection, nil
	case "critique":
		if !copilotFusionPlanRoles(plan.Steps, "draft", "critic", "revision") || plan.Steps[0].ModelID != plan.Steps[2].ModelID {
			return copilotFusionSelection{}, invalid("critique plan must have draft, critic, and revision steps with the draft model revising")
		}
	default:
		return copilotFusionSelection{}, invalid(fmt.Sprintf("unknown fusion_pattern %q", plan.FusionPattern))
	}
	return copilotFusionSelection{}, &copilotFusionError{
		status:  http.StatusNotImplemented,
		message: fmt.Sprintf("%s planned a multi-model %s turn (%s), which this proxy does not run yet; retry the request to plan again, or use %s", level.modelID, plan.FusionPattern, describeCopilotFusionPlanSteps(plan.Steps), CopilotFusionModelID),
	}
}

func copilotFusionStepFromPlan(step copilotFusionPlanStep) copilotFusionStep {
	target := copilotFusionStep{model: strings.TrimSpace(step.ModelID)}
	if step.ReasoningEffort != nil {
		target.effort = *step.ReasoningEffort
	}
	return target
}

func copilotFusionPlanRoles(steps []copilotFusionPlanStep, roles ...string) bool {
	if len(steps) != len(roles) {
		return false
	}
	for index, role := range roles {
		if steps[index].Role != role {
			return false
		}
	}
	return true
}

func describeCopilotFusionPlanSteps(steps []copilotFusionPlanStep) string {
	parts := make([]string, 0, len(steps))
	for _, step := range steps {
		parts = append(parts, step.Role+" "+strings.TrimSpace(step.ModelID))
	}
	return strings.Join(parts, ", ")
}

func copilotFusionInferencePath(path string) bool {
	switch path {
	case providerEndpointChatCompletions, providerEndpointMessages, providerEndpointResponses, copilotEndpointDecisions:
		return true
	}
	return false
}

func applyCopilotFusionReasoningEffort(ctx context.Context, provider *providerRuntime, path string, body []byte, owners []providerModel) ([]byte, error) {
	if !copilotFusionInferencePath(path) || len(body) == 0 {
		return body, nil
	}
	session, ok := copilotFusionSessionFor(ctx, provider, copilotInferenceModel(body, owners))
	if !ok || session.effort == "" {
		return body, nil
	}
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(body, &payload); err != nil || payload == nil {
		return body, nil
	}
	effort, err := json.Marshal(session.effort)
	if err != nil {
		return nil, err
	}
	switch path {
	case providerEndpointChatCompletions:
		payload["reasoning_effort"] = effort
	case providerEndpointResponses:
		if payload["reasoning"], err = setCopilotFusionNestedField(payload["reasoning"], "effort", effort); err != nil {
			return nil, fmt.Errorf("apply copilot fusion reasoning effort: reasoning: %w", err)
		}
	case providerEndpointMessages:
		if payload["output_config"], err = setCopilotFusionNestedField(payload["output_config"], "effort", effort); err != nil {
			return nil, fmt.Errorf("apply copilot fusion reasoning effort: output_config: %w", err)
		}
	default:
		return body, nil
	}
	return json.Marshal(payload)
}

func setCopilotFusionNestedField(raw json.RawMessage, key string, value json.RawMessage) (json.RawMessage, error) {
	object := map[string]json.RawMessage{}
	if trimmed := strings.TrimSpace(string(raw)); trimmed != "" && trimmed != "null" {
		if err := json.Unmarshal(raw, &object); err != nil {
			return nil, err
		}
		if object == nil {
			object = map[string]json.RawMessage{}
		}
	}
	object[key] = value
	return json.Marshal(object)
}

func (h *ProxyHandler) appendCopilotFusionCatalogEntries(ctx context.Context, owners map[string]mergedModelReservation, entries []json.RawMessage) ([]json.RawMessage, string, bool) {
	var appended []string
	planned := false
	for _, level := range copilotFusionLevels {
		if _, owned := owners[level.modelID]; owned || !h.copilotFusionEnabled(level.modelID) {
			continue
		}
		provider := h.copilotFusionProvider()
		if level.planned() {
			if enabled, err := h.copilotFusionTierEnabled(ctx, provider, level.mode); err != nil || !enabled {
				continue
			}
		}
		owners[level.modelID] = mergedModelReservation{ownerID: provider.id, rawPublicID: level.modelID}
		entries = append(entries, copilotFusionCatalogEntryFor(level))
		appended = append(appended, level.modelID)
		planned = planned || level.planned()
	}
	return entries, strings.Join(appended, ","), planned
}

func withoutCopilotFusionPlannedEffort(ctx context.Context, model string, body []byte) []byte {
	session, ok := copilotFusionSessionFromContext(ctx)
	if !ok || session.effort == "" || session.model != strings.TrimSpace(model) {
		return body
	}
	var payload map[string]json.RawMessage
	if json.Unmarshal(body, &payload) != nil || payload == nil {
		return body
	}
	if _, ok := payload["reasoning_effort"]; !ok {
		return body
	}
	delete(payload, "reasoning_effort")
	encoded, err := json.Marshal(payload)
	if err != nil {
		return body
	}
	return encoded
}
