package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"

	"github.com/sozercan/vekil/models"
)

func (h *ProxyHandler) directAnthropicResponseModels(req *models.AnthropicRequest) (string, string) {
	if req == nil {
		return "", ""
	}
	_, owner, known := h.resolveProviderModelForRequest(req.Model, providerEndpointMessages)
	return directAnthropicResponseModelsResolved(req.Model, owner, known)
}

func withCopilotBaseURLForTest(baseURL string) Option {
	return WithCopilotBaseURL(baseURL)
}

func (a *openAICodexAuth) read() (openAICodexAuthState, error) {
	authoritative, err := a.readAuthoritative()
	if err != nil {
		return openAICodexAuthState{}, err
	}
	defer closeOpenAICodexAuthoritative(authoritative)
	return authoritative.state, nil
}

func (s *RequestSummary) lastUpstreamAttempt() (targetID, provider, kind string) {
	if s == nil {
		return "", "", ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastTarget, s.lastProvider, s.lastProviderKind
}

func (u *responsesNativeUpstream) previousResponseID() string {
	if u == nil {
		return ""
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.responseID
}

func (c *statsCollector) recordUpstreamAttempt(routeID, targetID, providerID, providerKind string) {
	if c == nil {
		return
	}
	routeID = boundOperationalStatLabel(strings.TrimSpace(routeID))
	targetID = boundOperationalStatLabel(strings.TrimSpace(targetID))
	providerID = boundOperationalStatLabel(strings.TrimSpace(providerID))
	providerKind = boundOperationalStatLabel(strings.TrimSpace(providerKind))

	c.mu.Lock()
	c.recordUpstreamAttemptLocked(routeID, targetID, providerID, providerKind)
	c.mu.Unlock()
}

func extractFunctionCallOutputItem(raw json.RawMessage) (toolOutputItem, bool) {
	var item map[string]json.RawMessage
	if err := json.Unmarshal(raw, &item); err != nil {
		return toolOutputItem{}, false
	}
	return extractFunctionCallOutput(item)
}

func (h *ProxyHandler) postAnthropicMessagesCountTokens(ctx context.Context, body []byte, extraHeaders http.Header) (*http.Response, error) {
	model := extractRequestModel(body)
	operation := routeOperationFromContext(ctx)
	if operation == nil {
		requestedModel := strings.TrimSpace(model)
		if requestedModel != "" && !h.modelAllowedForRequest(requestedModel, providerEndpointMessages) {
			return nil, modelNotAllowedRequestError(requestedModel)
		}
	}
	if operation != nil && operation.route != nil && !operation.route.legacy {
		return h.executeExplicitRouteRequestPath(ctx, operation.route, providerEndpointMessages, providerEndpointMessagesCount, body, extraHeaders, model, false)
	}
	if route, known := h.resolveModelRouteForRequest(model, providerEndpointMessages); known && route != nil && !route.legacy {
		return h.executeExplicitRouteRequestPath(ctx, route, providerEndpointMessages, providerEndpointMessagesCount, body, extraHeaders, model, false)
	}

	provider, owner, rewrittenBody, err := h.resolveProviderRequest(body, providerEndpointMessages)
	if err != nil {
		return nil, err
	}
	if provider.kind != providerTypeAnthropicCompatible && provider.kind != providerTypeCopilot {
		return nil, &providerRequestError{
			statusCode: http.StatusBadRequest,
			err:        fmt.Errorf("provider %q does not support %s", provider.id, providerEndpointMessagesCount),
		}
	}

	return h.doInferenceWithRetry(func() (*http.Request, error) {
		req, err := h.newProviderJSONInferenceRequest(ctx, provider, http.MethodPost, providerEndpointMessagesCount, rewrittenBody, extraHeaders, "", owner)
		if err != nil {
			return nil, err
		}
		return req, nil
	})
}

func (h *ProxyHandler) writeOpenAIPassthroughObservingUsage(ctx context.Context, w http.ResponseWriter, resp *http.Response) error {
	return writePassthroughSniffingUsage(w, resp, func(body []byte) ([]byte, bool) {
		observeChatCopilotUsage(ctx, body)
		observeOpenAIUsage(ctx, sniffOpenAIUsage(body))
		return body, false
	})
}

func rewriteAnthropicResponseModelJSONInPlace(body []byte, publicModel, upstreamModel string) ([]byte, bool, error) {
	inspection, ok := inspectAnthropicResponseJSONFast(body)
	if !ok {
		return nil, false, nil
	}
	return rewriteAnthropicResponseModelJSONInPlaceInspected(body, publicModel, upstreamModel, inspection)
}

func openAICodexRunningAsRoot() bool {
	return os.Geteuid() == 0
}
