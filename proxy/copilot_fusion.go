package proxy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sozercan/vekil/logger"
)

const (
	CopilotFusionModelID = "copilot-fusion"

	copilotFusionTier               = "balance"
	copilotEndpointAuto             = "/auto"
	copilotFusionSessionTokenHeader = "Copilot-Session-Token"
	copilotFusionRefreshMargin      = 5 * time.Minute
	copilotFusionDecisionTimeout    = 15 * time.Second
	copilotFusionMaxSessions        = 1024
	copilotFusionMaxDecisionBytes   = 1 << 20
)

type copilotFusionSurface uint8

const (
	copilotFusionOpenAIChat copilotFusionSurface = iota + 1
	copilotFusionAnthropic
	copilotFusionResponses
	copilotFusionCompact
	copilotFusionGemini
	copilotFusionUnsupported
)

type copilotFusionRouter struct {
	mu          sync.Mutex
	sessions    map[string]*copilotFusionSelection
	flights     map[string]*copilotFusionFlight
	now         func() time.Time
	timeout     time.Duration
	maxSessions int
	tiers       copilotFusionTierCache
}

type copilotFusionSelection struct {
	model     string
	token     string
	effort    string
	reason    string
	expiresAt time.Time
	withImage bool
	usedAt    time.Time
	cascade   *copilotFusionCascade
	surface   copilotFusionSurface
}

type copilotFusionFlight struct {
	done      chan struct{}
	selection copilotFusionSelection
	err       error
}

type copilotFusionConversation struct {
	key          string
	prompt       string
	hasImage     bool
	hasTools     bool
	allowCascade bool
	surface      copilotFusionSurface
	level        copilotFusionLevel
}

type copilotFusionSessionContextKey struct{}

type copilotFusionAccountContextKey struct{}

type copilotFusionSession struct {
	providerID string
	model      string
	token      string
	effort     string
	source     [32]byte
	expiresAt  time.Time
	cascade    *copilotFusionCascade
}

type copilotFusionError struct {
	status  int
	message string
}

func (e *copilotFusionError) Error() string {
	return e.message
}

func newCopilotFusionRouter() *copilotFusionRouter {
	return &copilotFusionRouter{
		sessions:    make(map[string]*copilotFusionSelection),
		flights:     make(map[string]*copilotFusionFlight),
		now:         time.Now,
		timeout:     copilotFusionDecisionTimeout,
		maxSessions: copilotFusionMaxSessions,
	}
}

func (h *ProxyHandler) copilotFusionEnabled(modelID string) bool {
	if h == nil || h.copilotFusion == nil || h.copilotFusionProvider() == nil {
		return false
	}
	if len(h.allowedModels) > 0 {
		if _, ok := h.allowedModels[modelID]; !ok {
			return false
		}
	}
	_, configured := h.providerSetup().lookupPublicModelEntry(modelID)
	return !configured
}

func (h *ProxyHandler) copilotFusionLevelForModel(model string) (copilotFusionLevel, bool) {
	level, ok := copilotFusionLevelByModelID(strings.TrimSpace(model))
	return level, ok && h.copilotFusionEnabled(level.modelID)
}

var copilotFusionCatalogEntry = json.RawMessage(`{"id":"copilot-fusion","object":"model","name":"Copilot Fusion","vendor":"GitHub","version":"copilot-fusion","preview":false,"model_picker_enabled":true,"model_picker_category":"versatile","capabilities":{"family":"copilot-fusion","object":"model_capabilities","type":"chat","tokenizer":"o200k_base","limits":{"max_context_window_tokens":256000,"max_prompt_tokens":128000,"max_output_tokens":64000},"supports":{"streaming":true,"tool_calls":true,"parallel_tool_calls":true,"vision":true,"structured_outputs":true,"reasoning_effort":["low","medium","high"]}},"supported_endpoints":["/chat/completions","/responses","/v1/messages"]}`)

func (h *ProxyHandler) copilotFusionProvider() *providerRuntime {
	provider := h.providerSetup().defaultProvider()
	if provider == nil || provider.kind != providerTypeCopilot {
		return nil
	}
	return provider
}

func (h *ProxyHandler) routeCopilotFusionRequest(w http.ResponseWriter, r *http.Request, surface copilotFusionSurface, body []byte) (*http.Request, []byte, bool) {
	if h == nil || h.copilotFusion == nil || (!bytes.Contains(body, []byte(CopilotFusionModelID)) && !bytes.Contains(body, []byte(`\u`))) {
		return r, body, true
	}
	level, ok := h.copilotFusionLevelForModel(extractRequestModel(body))
	if !ok {
		return r, body, true
	}
	if surface == copilotFusionUnsupported {
		writeCopilotFusionError(w, surface, http.StatusBadRequest, fmt.Sprintf("model %q is not supported on %s", level.modelID, r.URL.Path))
		return r, nil, false
	}
	routed, rewritten, err := h.applyCopilotFusion(r, level, surface, body)
	if err != nil {
		h.writeCopilotFusionFailure(w, r, surface, err)
		return r, nil, false
	}
	return routed, rewritten, true
}

func (h *ProxyHandler) routeCopilotFusionGeminiRequest(w http.ResponseWriter, r *http.Request, model string) (*http.Request, bool) {
	level, ok := h.copilotFusionLevelForModel(normalizeGeminiModelName(model))
	if !ok {
		return r, true
	}
	body, err := readBody(r)
	if err != nil {
		status := readBodyStatusCode(err)
		writeGeminiError(w, status, mapGeminiUpstreamStatus(status), err.Error())
		return r, false
	}
	_ = r.Body.Close()
	routed, body, err := h.applyCopilotFusion(r, level, copilotFusionGemini, body)
	if err != nil {
		h.writeCopilotFusionFailure(w, r, copilotFusionGemini, err)
		return r, false
	}
	routed.Body = io.NopCloser(bytes.NewReader(body))
	routed.ContentLength = int64(len(body))
	routed.Header.Del("Content-Encoding")
	return routed, true
}

func (h *ProxyHandler) writeCopilotFusionFailure(w http.ResponseWriter, r *http.Request, surface copilotFusionSurface, err error) {
	status := http.StatusBadGateway
	var fusionErr *copilotFusionError
	if errors.As(err, &fusionErr) {
		status = fusionErr.status
	} else if r.Context().Err() != nil {
		return
	}
	writeCopilotFusionError(w, surface, status, err.Error())
}

func (h *ProxyHandler) applyCopilotFusion(r *http.Request, level copilotFusionLevel, surface copilotFusionSurface, body []byte) (*http.Request, []byte, error) {
	if surface == copilotFusionResponses || surface == copilotFusionCompact {
		if field, ok := copilotFusionStoredStateField(body); ok {
			return r, nil, &copilotFusionError{status: http.StatusBadRequest, message: fmt.Sprintf("%s does not support %s; send the full conversation history in input", level.modelID, field)}
		}
	}
	conversation, err := parseCopilotFusionConversation(surface, body)
	if err != nil {
		return r, nil, &copilotFusionError{status: http.StatusBadRequest, message: fmt.Sprintf("invalid %s request: %v", level.modelID, err)}
	}
	bodyModel := extractRequestModel(body)
	if surface == copilotFusionGemini && bodyModel != "" && normalizeGeminiModelName(bodyModel) != level.modelID {
		return r, nil, &copilotFusionError{status: http.StatusBadRequest, message: fmt.Sprintf("body model %q does not match path model %q", bodyModel, level.modelID)}
	}
	rewriteBodyModel := surface != copilotFusionGemini || bodyModel != ""
	if _, ok := replaceSingleTopLevelRawJSONField(body, "model", []byte(`""`)); rewriteBodyModel && !ok {
		return r, nil, &copilotFusionError{status: http.StatusBadRequest, message: fmt.Sprintf("invalid %s request: the request must contain exactly one top-level model field", level.modelID)}
	}
	provider := h.copilotFusionProvider()
	if provider == nil {
		return r, nil, &copilotFusionError{status: http.StatusServiceUnavailable, message: "copilot fusion requires GitHub Copilot as the default provider"}
	}
	credential, err := h.auth.GetCredential(r.Context())
	if err != nil {
		return r, nil, &copilotFusionError{status: http.StatusServiceUnavailable, message: fmt.Sprintf("copilot fusion could not read the Copilot account: %v", err)}
	}
	if conversation.key != "" {
		conversation.key = level.modelID + "|" + hex.EncodeToString(credential.SourceFingerprint[:8]) + "|" + conversation.key
	}
	conversation.level = level
	conversation.surface = surface
	conversation.allowCascade = copilotFusionCascadeSurface(surface) && !conversation.hasTools
	if level.planned() {
		if enabled, known, err := h.copilotFusionTierState(r.Context(), provider, level.mode); err == nil && known && !enabled {
			return r, nil, copilotFusionTierDisabledError(level)
		}
	}

	planningCtx := context.WithValue(r.Context(), copilotFusionAccountContextKey{}, credential.SourceFingerprint)
	selection, routed, err := h.copilotFusion.resolve(planningCtx, conversation, func(ctx context.Context, prompt string, hasImage bool) (copilotFusionSelection, error) {
		var selection copilotFusionSelection
		var err error
		if level.planned() {
			selection, err = h.requestCopilotFusionPlan(ctx, provider, level, prompt)
		} else {
			selection, err = h.requestCopilotFusionDecision(ctx, provider, prompt, hasImage)
		}
		if err != nil {
			return copilotFusionSelection{}, err
		}
		if selection.cascade != nil && !conversation.allowCascade {
			return copilotFusionSelection{}, copilotFusionCascadeUnsupportedError(level, surface, selection.cascade)
		}
		if err := copilotFusionGeminiPathError(surface, selection.model); err != nil {
			return copilotFusionSelection{}, err
		}
		for _, model := range selection.models() {
			if err := h.validateCopilotFusionSelection(ctx, provider, surface, model, selection.cascade != nil); err != nil {
				return copilotFusionSelection{}, err
			}
		}
		return selection, nil
	})
	if err != nil {
		return r, nil, err
	}
	if err := copilotFusionGeminiPathError(surface, selection.model); err != nil {
		return r, nil, err
	}
	for _, model := range selection.models() {
		if err := h.validateCopilotFusionSelection(r.Context(), provider, surface, model, selection.cascade != nil); err != nil {
			return r, nil, err
		}
	}

	if surface == copilotFusionGemini {
		r = r.Clone(r.Context())
		r.URL.Path = rewriteGeminiPathModel(r.URL.Path, selection.model)
		r.URL.RawPath = ""
	}
	if rewriteBodyModel {
		rawModel, err := json.Marshal(selection.model)
		if err != nil {
			return r, nil, err
		}
		rewritten, ok := replaceSingleTopLevelRawJSONField(body, "model", rawModel)
		if !ok {
			return r, nil, &copilotFusionError{status: http.StatusBadRequest, message: fmt.Sprintf("invalid %s request: the request must contain exactly one top-level model field", CopilotFusionModelID)}
		}
		body = rewritten
	}

	if routed && h.log != nil {
		h.log.Info("copilot fusion selected model",
			logger.F("model", selection.model),
			logger.F("level", level.name),
			logger.F("reasoning_effort", selection.effort),
			logger.F("pattern", selection.pattern()),
			logger.F("reason", selection.reason),
			logger.F("conversation", shortCopilotFusionKey(conversation.key)),
		)
	}
	ctx := context.WithValue(r.Context(), copilotFusionSessionContextKey{}, copilotFusionSession{
		providerID: provider.id,
		model:      selection.model,
		token:      selection.token,
		effort:     selection.effort,
		source:     credential.SourceFingerprint,
		expiresAt:  selection.expiresAt,
		cascade:    selection.cascade,
	})
	return r.WithContext(ctx), body, nil
}

func copilotFusionGeminiPathError(surface copilotFusionSurface, model string) error {
	if surface != copilotFusionGemini {
		return nil
	}
	if aliased := normalizeGeminiModelName(model); aliased != model {
		return &copilotFusionError{status: http.StatusBadGateway, message: fmt.Sprintf("copilot fusion selected model %q, which the Gemini API serves as %q; use Chat Completions or Anthropic Messages", model, aliased)}
	}
	return nil
}

func (h *ProxyHandler) validateCopilotFusionSelection(ctx context.Context, provider *providerRuntime, surface copilotFusionSurface, model string, cascadeStep bool) error {
	endpoint := providerEndpointChatCompletions
	if surface == copilotFusionResponses || surface == copilotFusionCompact {
		endpoint = providerEndpointResponses
	}
	if !h.modelAllowedForRequest(model, endpoint) {
		return &copilotFusionError{status: http.StatusBadGateway, message: fmt.Sprintf("copilot fusion selected model %q, which this proxy's allowed models do not include", model)}
	}
	if route, known := h.resolveModelRouteForRequest(model, endpoint); known && route != nil && !route.legacy {
		return &copilotFusionError{status: http.StatusBadGateway, message: fmt.Sprintf("copilot fusion selected model %q, which this proxy serves through an explicit model route", model)}
	}
	selected, owner, known := h.resolveProviderModel(model, endpoint)
	if !known && providerUsesDynamicModels(selected) {
		if err := h.refreshUnknownChatRouteProvider(ctx, selected); err != nil {
			return err
		}
		selected, owner, known = h.resolveProviderModel(model, endpoint)
	}
	if !known || selected == nil || selected.id != provider.id || strings.TrimSpace(owner.upstreamModel) != model {
		return &copilotFusionError{status: http.StatusBadGateway, message: fmt.Sprintf("copilot fusion selected model %q, which this proxy does not serve from the Copilot provider", model)}
	}
	if cascadeStep && !providerModelSupportsEndpoint(owner, providerEndpointChatCompletions) && !providerModelSupportsEndpoint(owner, providerEndpointResponses) {
		return &copilotFusionError{status: http.StatusBadGateway, message: fmt.Sprintf("copilot fusion selected model %q for a cascade step, which needs a native %s or %s endpoint", model, providerEndpointChatCompletions, providerEndpointResponses)}
	}
	if surface == copilotFusionCompact && !providerModelSupportsEndpoint(owner, providerEndpointResponses) {
		return &copilotFusionError{status: http.StatusBadRequest, message: fmt.Sprintf("copilot fusion selected model %q for compaction, which requires a native %s endpoint", model, providerEndpointResponses)}
	}
	if surface == copilotFusionResponses && !providerModelSupportsEndpoint(owner, providerEndpointResponses) && !h.responsesOverChatOptedIn(model) {
		return &copilotFusionError{status: http.StatusBadRequest, message: fmt.Sprintf("copilot fusion selected model %q, which has no native %s endpoint; add it to --responses-over-chat-models or use Chat Completions", model, providerEndpointResponses)}
	}
	return nil
}

func (f *copilotFusionRouter) resolve(ctx context.Context, conversation copilotFusionConversation, decide func(context.Context, string, bool) (copilotFusionSelection, error)) (copilotFusionSelection, bool, error) {
	if conversation.key == "" {
		selection, err := f.decide(ctx, conversation, decide)
		return selection, err == nil, err
	}

	f.mu.Lock()
	now := f.now()
	if entry := f.sessions[conversation.key]; entry != nil && entry.reusable(now, conversation) {
		entry.usedAt = now
		selection := *entry
		f.mu.Unlock()
		return selection, false, nil
	}
	flightKey := conversation.key + "|" + strconv.FormatBool(conversation.hasImage) + "|" + strconv.FormatBool(conversation.allowCascade) + "|" + strconv.Itoa(int(conversation.surface))
	if flight := f.flights[flightKey]; flight != nil {
		f.mu.Unlock()
		select {
		case <-flight.done:
			return flight.selection, false, flight.err
		case <-ctx.Done():
			return copilotFusionSelection{}, false, ctx.Err()
		}
	}
	flight := &copilotFusionFlight{done: make(chan struct{})}
	f.flights[flightKey] = flight
	f.mu.Unlock()

	selection, err := f.decide(ctx, conversation, decide)
	routed := err == nil

	f.mu.Lock()
	delete(f.flights, flightKey)
	if err != nil {
		if entry := f.sessions[conversation.key]; entry != nil && entry.usable(f.now(), conversation) {
			entry.usedAt = f.now()
			selection, err = *entry, nil
		}
	} else if entry := f.sessions[conversation.key]; entry != nil && entry.surface == conversation.surface && entry.reusable(f.now(), conversation) {
		entry.usedAt = f.now()
		selection = *entry
	} else if entry := f.sessions[conversation.key]; entry != nil && entry.withImage && !selection.withImage && entry.reusable(f.now(), copilotFusionConversation{hasImage: true, allowCascade: conversation.allowCascade}) {
		entry.usedAt = f.now()
		selection = *entry
	} else {
		f.storeLocked(conversation.key, selection)
	}
	flight.selection, flight.err = selection, err
	f.mu.Unlock()
	close(flight.done)
	return selection, routed, err
}

func (f *copilotFusionRouter) decide(ctx context.Context, conversation copilotFusionConversation, decide func(context.Context, string, bool) (copilotFusionSelection, error)) (copilotFusionSelection, error) {
	if strings.TrimSpace(conversation.prompt) == "" {
		modelID := conversation.level.modelID
		if modelID == "" {
			modelID = CopilotFusionModelID
		}
		return copilotFusionSelection{}, &copilotFusionError{status: http.StatusBadRequest, message: fmt.Sprintf("model %q needs a user text prompt to select a model", modelID)}
	}
	decisionCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), f.timeout)
	defer cancel()
	selection, err := decide(decisionCtx, conversation.prompt, conversation.hasImage)
	if err != nil {
		return copilotFusionSelection{}, err
	}
	if !selection.expiresAt.After(f.now()) {
		return copilotFusionSelection{}, &copilotFusionError{status: http.StatusBadGateway, message: "copilot fusion returned an expired session"}
	}
	selection.withImage = selection.withImage || conversation.hasImage
	selection.surface = conversation.surface
	return selection, nil
}

func (f *copilotFusionRouter) storeLocked(key string, selection copilotFusionSelection) {
	selection.usedAt = f.now()
	if _, exists := f.sessions[key]; !exists && len(f.sessions) >= f.maxSessions {
		oldestKey := ""
		var oldest time.Time
		for candidate, entry := range f.sessions {
			if oldestKey == "" || entry.usedAt.Before(oldest) {
				oldestKey, oldest = candidate, entry.usedAt
			}
		}
		delete(f.sessions, oldestKey)
	}
	f.sessions[key] = &selection
}

func (s *copilotFusionSelection) reusable(now time.Time, conversation copilotFusionConversation) bool {
	return now.Before(s.expiresAt.Add(-copilotFusionRefreshMargin)) && s.serves(conversation)
}

func (s *copilotFusionSelection) usable(now time.Time, conversation copilotFusionConversation) bool {
	return now.Before(s.expiresAt) && s.serves(conversation)
}

func (s *copilotFusionSelection) serves(conversation copilotFusionConversation) bool {
	return (!conversation.hasImage || s.withImage) && (s.cascade == nil || conversation.allowCascade)
}

func (s copilotFusionSelection) models() []string {
	if s.cascade == nil {
		return []string{s.model}
	}
	return []string{s.cascade.draft.model, s.cascade.judge.model, s.cascade.repair.model}
}

func (s copilotFusionSelection) pattern() string {
	if s.cascade != nil {
		return "cascade"
	}
	return "single"
}

func (h *ProxyHandler) requestCopilotFusionDecision(ctx context.Context, provider *providerRuntime, prompt string, hasImage bool) (copilotFusionSelection, error) {
	payload := struct {
		Prompt   string `json:"prompt"`
		Tier     string `json:"tier"`
		HasImage bool   `json:"has_image,omitempty"`
	}{Prompt: prompt, Tier: copilotFusionTier, HasImage: hasImage}
	body, err := json.Marshal(payload)
	if err != nil {
		return copilotFusionSelection{}, err
	}
	raw, _, err := h.doCopilotFusionRequest(ctx, provider, http.MethodPost, copilotEndpointAuto, "", body, "model selection", true)
	if err != nil {
		return copilotFusionSelection{}, err
	}
	var decision struct {
		SessionToken  string `json:"session_token"`
		ExpiresAt     int64  `json:"expires_at"`
		SelectionText string `json:"selection_reason"`
		SelectedModel struct {
			ID string `json:"id"`
		} `json:"selected_model"`
	}
	if err := json.Unmarshal(raw, &decision); err != nil {
		return copilotFusionSelection{}, &copilotFusionError{status: http.StatusBadGateway, message: "copilot fusion model selection returned invalid JSON"}
	}
	model := strings.TrimSpace(decision.SelectedModel.ID)
	token := strings.TrimSpace(decision.SessionToken)
	if model == "" || token == "" || decision.ExpiresAt <= 0 {
		return copilotFusionSelection{}, &copilotFusionError{status: http.StatusBadGateway, message: "copilot fusion model selection response is missing the model, session token, or expiry"}
	}
	return copilotFusionSelection{
		model:     model,
		token:     token,
		reason:    strings.TrimSpace(decision.SelectionText),
		expiresAt: time.Unix(decision.ExpiresAt, 0),
	}, nil
}

func (h *ProxyHandler) doCopilotFusionRequest(ctx context.Context, provider *providerRuntime, method, path, apiVersion string, body []byte, operation string, retry bool) ([]byte, http.Header, error) {
	expected, bound := ctx.Value(copilotFusionAccountContextKey{}).([32]byte)
	newRequest := func() (*http.Request, error) {
		req, err := h.newProviderJSONRequest(ctx, provider, method, path, body, nil, "")
		if err == nil && apiVersion != "" {
			req.Header = req.Header.Clone()
			req.Header.Set("X-Github-Api-Version", apiVersion)
		}
		if err == nil && bound {
			if source, ok := req.Context().Value(copilotSourceFingerprintContextKey{}).([32]byte); ok && source != expected {
				return nil, &copilotFusionError{status: http.StatusServiceUnavailable, message: fmt.Sprintf("the Copilot account changed during copilot fusion %s; retry the request", operation)}
			}
		}
		return req, err
	}
	var resp *http.Response
	var err error
	if retry {
		resp, err = h.doWithRetry(newRequest)
	} else {
		resp, err = h.doCopilotFusionOnce(newRequest)
	}
	if err != nil {
		var upstreamErr *upstreamError
		if errors.As(err, &upstreamErr) {
			return nil, nil, &copilotFusionError{
				status:  copilotFusionUpstreamStatus(upstreamErr.statusCode),
				message: fmt.Sprintf("copilot fusion %s failed with status %d: %s", operation, upstreamErr.statusCode, summarizeCopilotFusionBody(upstreamErr.body)),
			}
		}
		if ctx.Err() != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, nil, &copilotFusionError{status: http.StatusGatewayTimeout, message: fmt.Sprintf("copilot fusion %s timed out", operation)}
		}
		return nil, nil, err
	}
	defer drainAndClose(resp.Body)
	raw, err := io.ReadAll(io.LimitReader(resp.Body, copilotFusionMaxDecisionBytes+1))
	if err != nil {
		return nil, nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, nil, &copilotFusionError{
			status:  copilotFusionUpstreamStatus(resp.StatusCode),
			message: fmt.Sprintf("copilot fusion %s failed with status %d: %s", operation, resp.StatusCode, summarizeCopilotFusionBody(raw)),
		}
	}
	if len(raw) > copilotFusionMaxDecisionBytes {
		return nil, nil, &copilotFusionError{status: http.StatusBadGateway, message: fmt.Sprintf("copilot fusion %s response is too large", operation)}
	}
	return raw, resp.Header, nil
}

func (h *ProxyHandler) doCopilotFusionOnce(newRequest func() (*http.Request, error)) (*http.Response, error) {
	req, err := newRequest()
	if err != nil {
		return nil, err
	}
	client := h.client
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err == nil {
		h.observeCopilotQuota(req, resp)
	}
	return resp, err
}

func copilotFusionUpstreamStatus(status int) int {
	switch status {
	case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusTooManyRequests:
		return status
	default:
		return http.StatusBadGateway
	}
}

func summarizeCopilotFusionBody(body []byte) string {
	text := strings.TrimSpace(string(body))
	if len(text) > 200 {
		text = text[:200]
	}
	if text == "" {
		return "empty response"
	}
	return text
}

func shortCopilotFusionKey(key string) string {
	if len(key) > 12 {
		return key[:12]
	}
	return key
}

func copilotFusionSessionFromContext(ctx context.Context) (copilotFusionSession, bool) {
	if ctx == nil {
		return copilotFusionSession{}, false
	}
	session, ok := ctx.Value(copilotFusionSessionContextKey{}).(copilotFusionSession)
	return session, ok && session.token != ""
}

func copyCopilotFusionSessionContext(dst, src context.Context) context.Context {
	if session, ok := copilotFusionSessionFromContext(src); ok {
		return context.WithValue(dst, copilotFusionSessionContextKey{}, session)
	}
	return dst
}

func copilotFusionSessionFor(ctx context.Context, provider *providerRuntime, model string) (copilotFusionSession, bool) {
	session, ok := copilotFusionSessionFromContext(ctx)
	if !ok || provider == nil || session.providerID != provider.id || session.model != strings.TrimSpace(model) {
		return copilotFusionSession{}, false
	}
	return session, true
}

func (h *ProxyHandler) bindCopilotFusionSession(req *http.Request, provider *providerRuntime, path, model string) error {
	if !copilotFusionInferencePath(path) {
		return nil
	}
	session, ok := copilotFusionSessionFor(req.Context(), provider, model)
	if !ok {
		return nil
	}
	now := time.Now
	if h != nil && h.copilotFusion != nil {
		now = h.copilotFusion.now
	}
	if !now().Before(session.expiresAt) {
		return &providerRequestError{statusCode: http.StatusConflict, err: fmt.Errorf("copilot fusion session for model %q expired; retry the request", session.model)}
	}
	source, ok := req.Context().Value(copilotSourceFingerprintContextKey{}).([32]byte)
	if !ok || source != session.source {
		return &providerRequestError{statusCode: http.StatusConflict, err: fmt.Errorf("copilot fusion session for model %q belongs to a different Copilot account; retry the request", session.model)}
	}
	req.Header = req.Header.Clone()
	req.Header.Set(copilotFusionSessionTokenHeader, session.token)
	return nil
}

func rewriteGeminiPathModel(path, model string) string {
	for _, prefix := range []string{"/v1beta/models/", "/v1/models/", "/models/"} {
		if !strings.HasPrefix(path, prefix) {
			continue
		}
		remainder := strings.TrimPrefix(path, prefix)
		if idx := strings.LastIndex(remainder, ":"); idx > 0 {
			return prefix + model + remainder[idx:]
		}
	}
	return path
}

func writeCopilotFusionError(w http.ResponseWriter, surface copilotFusionSurface, status int, message string) {
	switch surface {
	case copilotFusionAnthropic:
		errType := openAIErrorTypeForHTTPStatus(status)
		if errType == "server_error" {
			errType = "api_error"
		}
		writeAnthropicError(w, status, errType, message)
	case copilotFusionGemini:
		writeGeminiError(w, status, mapGeminiUpstreamStatus(status), message)
	default:
		writeOpenAIError(w, status, message, openAIErrorTypeForHTTPStatus(status))
	}
}

type copilotFusionMessage struct {
	role     string
	text     string
	hasImage bool
}

func parseCopilotFusionConversation(surface copilotFusionSurface, body []byte) (copilotFusionConversation, error) {
	var messages []copilotFusionMessage
	var err error
	switch surface {
	case copilotFusionOpenAIChat:
		messages, err = copilotFusionChatMessages(body)
	case copilotFusionAnthropic:
		messages, err = copilotFusionAnthropicMessages(body)
	case copilotFusionResponses, copilotFusionCompact:
		messages, err = copilotFusionResponsesMessages(body)
	case copilotFusionGemini:
		messages, err = copilotFusionGeminiMessages(body)
	default:
		err = fmt.Errorf("unsupported surface")
	}
	if err != nil {
		return copilotFusionConversation{}, err
	}
	conversation := summarizeCopilotFusionConversation(messages)
	conversation.hasTools = copilotFusionRequestHasTools(body)
	return conversation, nil
}

func copilotFusionRequestHasTools(body []byte) bool {
	var request struct {
		Tools            json.RawMessage `json:"tools"`
		Functions        json.RawMessage `json:"functions"`
		WebSearchOptions json.RawMessage `json:"web_search_options"`
		OutputConfig     json.RawMessage `json:"output_config"`
	}
	if json.Unmarshal(body, &request) != nil {
		return false
	}
	if !rawJSONIsNullOrEmpty(request.WebSearchOptions) {
		return true
	}
	var outputConfig struct {
		Format json.RawMessage `json:"format"`
	}
	if json.Unmarshal(request.OutputConfig, &outputConfig) == nil && !rawJSONIsNullOrEmpty(outputConfig.Format) {
		return true
	}
	for _, raw := range []json.RawMessage{request.Tools, request.Functions} {
		var entries []json.RawMessage
		if json.Unmarshal(raw, &entries) == nil && len(entries) > 0 {
			return true
		}
	}
	return false
}

func summarizeCopilotFusionConversation(messages []copilotFusionMessage) copilotFusionConversation {
	var conversation copilotFusionConversation
	hash := sha256.New()
	keyed := false
	for _, message := range messages {
		if message.role == "assistant" {
			break
		}
		if message.role != "user" && message.role != "developer" && message.role != "checkpoint" {
			continue
		}
		keyed = true
		_, _ = io.WriteString(hash, message.role)
		_, _ = io.WriteString(hash, ":")
		_, _ = io.WriteString(hash, strconv.Itoa(len(message.text)))
		_, _ = io.WriteString(hash, ":")
		_, _ = io.WriteString(hash, message.text)
		_, _ = io.WriteString(hash, strconv.FormatBool(message.hasImage))
	}
	if keyed {
		conversation.key = hex.EncodeToString(hash.Sum(nil))
	}
	for index := len(messages) - 1; index >= 0; index-- {
		if messages[index].role == "user" && strings.TrimSpace(messages[index].text) != "" {
			conversation.prompt = messages[index].text
			break
		}
	}
	for _, message := range messages {
		if message.hasImage {
			conversation.hasImage = true
			break
		}
	}
	return conversation
}

func copilotFusionRole(role string) string {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "user":
		return "user"
	case "developer":
		return "developer"
	case "system":
		return "system"
	case "tool", "function":
		return "tool"
	default:
		return "assistant"
	}
}

type copilotFusionContentPart struct {
	Type    string          `json:"type"`
	Text    *string         `json:"text"`
	Content json.RawMessage `json:"content"`
}

func copilotFusionContent(raw json.RawMessage, textTypes map[string]bool, imageTypes map[string]bool) (string, bool, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return "", false, nil
	}
	if raw[0] == '"' {
		var text string
		if err := json.Unmarshal(raw, &text); err != nil {
			return "", false, err
		}
		return text, false, nil
	}
	var parts []copilotFusionContentPart
	if err := json.Unmarshal(raw, &parts); err != nil {
		return "", false, err
	}
	var text strings.Builder
	hasImage := false
	for _, part := range parts {
		switch {
		case textTypes[part.Type] && part.Text != nil:
			if text.Len() > 0 {
				text.WriteString("\n")
			}
			text.WriteString(*part.Text)
		case imageTypes[part.Type]:
			hasImage = true
		case part.Type == "tool_result" && len(part.Content) > 0:
			_, nestedImage, err := copilotFusionContent(part.Content, textTypes, imageTypes)
			if err != nil {
				return "", false, err
			}
			hasImage = hasImage || nestedImage
		}
	}
	return text.String(), hasImage, nil
}

var (
	copilotFusionChatTextTypes       = map[string]bool{"text": true}
	copilotFusionChatImageTypes      = map[string]bool{"image_url": true}
	copilotFusionAnthropicTextTypes  = map[string]bool{"text": true}
	copilotFusionAnthropicImageTypes = map[string]bool{"image": true}
	copilotFusionResponsesTextTypes  = map[string]bool{"input_text": true, "output_text": true, "text": true}
	copilotFusionResponsesImageTypes = map[string]bool{"input_image": true}
)

func copilotFusionChatMessages(body []byte) ([]copilotFusionMessage, error) {
	var request struct {
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &request); err != nil {
		return nil, err
	}
	messages := make([]copilotFusionMessage, 0, len(request.Messages))
	for _, message := range request.Messages {
		text, hasImage, err := copilotFusionContent(message.Content, copilotFusionChatTextTypes, copilotFusionChatImageTypes)
		if err != nil {
			return nil, err
		}
		messages = append(messages, copilotFusionMessage{role: copilotFusionRole(message.Role), text: text, hasImage: hasImage})
	}
	return messages, nil
}

func copilotFusionAnthropicMessages(body []byte) ([]copilotFusionMessage, error) {
	var request struct {
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &request); err != nil {
		return nil, err
	}
	messages := make([]copilotFusionMessage, 0, len(request.Messages))
	for _, message := range request.Messages {
		text, hasImage, err := copilotFusionContent(message.Content, copilotFusionAnthropicTextTypes, copilotFusionAnthropicImageTypes)
		if err != nil {
			return nil, err
		}
		messages = append(messages, copilotFusionMessage{role: copilotFusionRole(message.Role), text: text, hasImage: hasImage})
	}
	return messages, nil
}

func copilotFusionStoredStateField(body []byte) (string, bool) {
	var request struct {
		PreviousResponseID json.RawMessage `json:"previous_response_id"`
		Conversation       json.RawMessage `json:"conversation"`
	}
	if err := json.Unmarshal(body, &request); err != nil {
		return "", false
	}
	for _, field := range []struct {
		name string
		raw  json.RawMessage
	}{{"previous_response_id", request.PreviousResponseID}, {"conversation", request.Conversation}} {
		raw := bytes.TrimSpace(field.raw)
		if len(raw) == 0 || bytes.Equal(raw, []byte("null")) || bytes.Equal(raw, []byte(`""`)) {
			continue
		}
		return field.name, true
	}
	return "", false
}

func copilotFusionResponsesMessages(body []byte) ([]copilotFusionMessage, error) {
	var request struct {
		Input json.RawMessage `json:"input"`
	}
	if err := json.Unmarshal(body, &request); err != nil {
		return nil, err
	}
	input := bytes.TrimSpace(request.Input)
	if len(input) == 0 || bytes.Equal(input, []byte("null")) {
		return nil, nil
	}
	if input[0] == '"' {
		var text string
		if err := json.Unmarshal(input, &text); err != nil {
			return nil, err
		}
		return []copilotFusionMessage{{role: "user", text: text}}, nil
	}
	var rawItems []json.RawMessage
	if err := json.Unmarshal(input, &rawItems); err != nil {
		return nil, err
	}
	messages := make([]copilotFusionMessage, 0, len(rawItems))
	for _, rawItem := range rawItems {
		var item struct {
			Type    string          `json:"type"`
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
			Output  json.RawMessage `json:"output"`
		}
		if err := json.Unmarshal(rawItem, &item); err != nil {
			return nil, err
		}
		switch item.Type {
		case responsesAdditionalToolsType:
			continue
		case "compaction", "context_compaction":
			messages = append(messages, copilotFusionMessage{role: "checkpoint", text: string(bytes.TrimSpace(rawItem))})
			continue
		}
		if item.Type != "" && item.Type != "message" {
			message := copilotFusionMessage{role: "assistant"}
			if strings.HasSuffix(item.Type, "_output") {
				message.role = "tool"
				if output := bytes.TrimSpace(item.Output); len(output) > 0 && output[0] == '[' {
					_, hasImage, err := copilotFusionContent(output, copilotFusionResponsesTextTypes, copilotFusionResponsesImageTypes)
					if err != nil {
						return nil, err
					}
					message.hasImage = hasImage
				}
			}
			messages = append(messages, message)
			continue
		}
		text, hasImage, err := copilotFusionContent(item.Content, copilotFusionResponsesTextTypes, copilotFusionResponsesImageTypes)
		if err != nil {
			return nil, err
		}
		messages = append(messages, copilotFusionMessage{role: copilotFusionRole(item.Role), text: text, hasImage: hasImage})
	}
	return messages, nil
}

func copilotFusionGeminiMessages(body []byte) ([]copilotFusionMessage, error) {
	request, err := decodeGeminiGenerateContentRequest(body)
	if err != nil {
		return nil, err
	}
	messages := make([]copilotFusionMessage, 0, len(request.Contents))
	for _, content := range request.Contents {
		role := "user"
		if strings.EqualFold(strings.TrimSpace(content.Role), "model") {
			role = "assistant"
		}
		var text strings.Builder
		hasImage := false
		toolOnly := len(content.Parts) > 0
		for _, part := range content.Parts {
			if part.FunctionResponse == nil {
				toolOnly = false
			} else {
				for _, nested := range part.FunctionResponse.Parts {
					hasImage = hasImage || geminiDataIsImage(nested.InlineData) || geminiDataIsImage(nested.FileData)
				}
			}
			if part.Text != nil {
				if text.Len() > 0 {
					text.WriteString("\n")
				}
				text.WriteString(*part.Text)
			}
			hasImage = hasImage || geminiDataIsImage(part.InlineData) || geminiDataIsImage(part.FileData)
		}
		if role == "user" && toolOnly {
			role = "tool"
		}
		messages = append(messages, copilotFusionMessage{role: role, text: text.String(), hasImage: hasImage})
	}
	return messages, nil
}

func geminiDataIsImage(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var data struct {
		MimeType string `json:"mimeType"`
	}
	return json.Unmarshal(raw, &data) == nil && strings.HasPrefix(strings.ToLower(strings.TrimSpace(data.MimeType)), "image/")
}
