package proxy

import (
	"context"
	"encoding/json"
	"net/http"
)

func (s *responsesWebSocketSession) postConversationCreateRequest(h *ProxyHandler, ctx context.Context, request *responsesWebSocketCreateRequest, plan responsesWebSocketRequestPlan) (*http.Response, error) {
	operation := routeOperationFromContext(ctx)
	input := [][]json.RawMessage{request.Input}
	previousID := request.PreviousResponseID
	if plan.hasCompactionTrigger() {
		previousID = ""
		input = plan.fullReplaySegments
	} else if plan.sessionReplay {
		previousID = ""
		input = plan.fullReplaySegments
		if plan.conversationSourceID != "" {
			source, err := h.conversationHistory.lookupResponse(operation.route.public.routeID, plan.conversationSourceID)
			if err != nil {
				return nil, conversationRequestError(err)
			}
			var full []json.RawMessage
			for _, segment := range input {
				full = append(full, segment...)
			}
			catalogs, history := partitionResponsesAdditionalToolsInputItems(full)
			if !conversationHasPrefix(history, source.Input) {
				return nil, conversationRequestError(errConversationHistoryPartial)
			}
			input = [][]json.RawMessage{catalogs, history[len(source.Input):]}
			previousID = source.ResponseID
		}
	}
	if previousID == "" {
		request = request.inheriting(plan.inheritedFields)
	}
	body, err := request.upstreamBody(input...)
	if err != nil {
		return nil, err
	}
	body, err = responsesWebSocketStateValidationBody(body, previousID)
	if err != nil {
		return nil, err
	}
	headers := s.requestHeaders(request, false)
	if plan.conversationComplete && headerGetCI(headers, "X-Vekil-History-Complete") == "" {
		headers.Set("X-Vekil-History-Complete", "true")
	}
	operation.clientUserAgent = s.userAgent
	body, headers, err = h.prepareConversationTurn(operation, body, headers)
	if err != nil {
		return nil, err
	}
	if err := h.applyExplicitRequestStateBinding(operation, body, headers); err != nil {
		return nil, err
	}
	if operation.conversation == nil {
		if err := s.keepExplicitRouteTarget(operation.route, operation); err != nil {
			return nil, err
		}
	}
	if turn := operation.conversation; turn != nil {
		turn.bridged = true
		turn.toolContexts, turn.toolScope = s.toolContexts, s.toolScope
	}
	body = h.rewriteResponsesRequestBodyWithToolOptimizersForModel(ctx, body, request.Model, "responses/websocket", true, s.toolContexts, s.toolScope)
	if compactionResp, handled, _, err := h.maybeBuildResponsesCompactionTriggerResponse(ctx, body, headers, true); handled || err != nil {
		attachResponsesWebSocketOperationID(compactionResp, operation)
		return compactionResp, err
	}
	resp, err := h.postResponsesWithHeadersForModel(ctx, body, headers, request.Model)
	attachResponsesWebSocketOperationID(resp, operation)
	return resp, err
}
