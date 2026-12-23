package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/sozercan/vekil/logger"
	"github.com/sozercan/vekil/models"
)

const (
	geminiSyntheticWebSearchToolName = "__vekil_google_search"
	geminiMaxWebSearchRounds         = 3
)

var geminiSyntheticWebSearchParameters = json.RawMessage(`{"type":"object","properties":{"query":{"type":"string","description":"A focused, self-contained natural-language search query."}},"required":["query"],"additionalProperties":false}`)

func geminiSyntheticWebSearchTool() models.OpenAITool {
	return models.OpenAITool{
		Type: "function",
		Function: models.OpenAIFunction{
			Name:        geminiSyntheticWebSearchToolName,
			Description: "Search the web using GitHub Copilot's web search. Call this when up-to-date web information is needed and synthesize the cited answer for the user.",
			Parameters:  geminiSyntheticWebSearchParameters,
		},
	}
}

func (h *ProxyHandler) supportsGeminiGoogleSearch() bool {
	return h != nil && h.auth != nil && h.UsesCopilot()
}

func geminiRequestHasGoogleSearch(req *models.GeminiGenerateContentRequest) bool {
	if req == nil {
		return false
	}
	for _, tool := range req.Tools {
		if hasRawJSON(tool.GoogleSearch) || hasRawJSON(tool.GoogleSearchRetrieval) {
			return true
		}
	}
	return false
}

type geminiGoogleSearchRoundOutcome struct {
	response         *models.OpenAIResponse
	headers          http.Header
	statusCode       int
	operation        *routeOperation
	streamedToClient bool
	err              error
}

type geminiGoogleSearchClientStream struct {
	tracked     *commitTrackingResponseWriter
	state       *geminiStreamState
	emittedText strings.Builder
}

func newGeminiGoogleSearchClientStream(w http.ResponseWriter, stream bool) *geminiGoogleSearchClientStream {
	if !stream {
		return nil
	}
	return &geminiGoogleSearchClientStream{tracked: &commitTrackingResponseWriter{ResponseWriter: w}}
}

func (s *geminiGoogleSearchClientStream) started() bool {
	return s != nil && s.state != nil
}

func (s *geminiGoogleSearchClientStream) emitText(text string) bool {
	if !s.state.emitText(text) {
		return false
	}
	s.emittedText.WriteString(text)
	return true
}

func (s *geminiGoogleSearchClientStream) syncReplayAssistantContent(store *responsesChatReplayStore, calls []models.OpenAIToolCall) error {
	if s == nil || s.emittedText.Len() == 0 || len(calls) == 0 {
		return nil
	}
	callIDs := make([]string, 0, len(calls))
	for _, call := range calls {
		if isResponsesChatReplayCallID(call.ID) {
			callIDs = append(callIDs, call.ID)
		}
	}
	if len(callIDs) == 0 {
		return nil
	}
	if store == nil {
		return newChatServerError("responses_replay_unavailable", "Responses replay storage is unavailable")
	}
	contentJSON, err := json.Marshal(s.emittedText.String())
	if err != nil {
		return err
	}
	if err := store.UpdateAssistantContent(callIDs, contentJSON); err != nil {
		return mapResponsesChatReplayPublishError(err)
	}
	return nil
}

func (s *geminiGoogleSearchClientStream) writeShutdown() {
	_ = writeGeminiSSEData(s.tracked, models.GeminiErrorResponse{
		Error: models.GeminiError{
			Code:    http.StatusServiceUnavailable,
			Message: "server shutting down",
			Status:  "UNAVAILABLE",
		},
	})
}

func (s *geminiGoogleSearchClientStream) discardRoundToolCalls() {
	s.state.bufferedToolCalls = make(map[int]*geminiStreamingToolCall)
	s.state.storedFinishReason = ""
}

func (h *ProxyHandler) writeGeminiGoogleSearchStartedStreamFailure(r *http.Request, clientStream *geminiGoogleSearchClientStream, outcome geminiGoogleSearchRoundOutcome, priorUsage *models.OpenAIUsage) {
	if errors.Is(outcome.err, errProxyLifecycleShutdown) && h.ShuttingDown() {
		suppressRequestStats(r.Context())
		clientStream.writeShutdown()
		return
	}
	status := outcome.statusCode
	message := outcome.err.Error()
	var executionErr *chatExecutionError
	if errors.As(outcome.err, &executionErr) {
		observeChatExecutionError(r.Context(), executionErr)
		if priorUsage != nil || executionErr.Usage != nil {
			observeOpenAIUsage(r.Context(), accumulateOpenAIUsage(priorUsage, executionErr.Usage))
		}
		status = chatStreamErrorStatus(executionErr)
		message = chatStreamErrorMessage(executionErr)
	}
	if status <= 0 {
		status = http.StatusBadGateway
	}
	observeResponseFailureStatus(r.Context(), status)
	clientStream.state.writeError(status, message)
}

func (h *ProxyHandler) handleGeminiGoogleSearchGenerateContent(
	w http.ResponseWriter,
	r *http.Request,
	oaiReq *models.OpenAIRequest,
	stream bool,
	scope string,
) {
	workingReq := *oaiReq
	workingReq.Messages = append([]models.OpenAIMessage(nil), oaiReq.Messages...)
	workingReq.Tools = append([]models.OpenAITool(nil), oaiReq.Tools...)

	var (
		totalUsage        *models.OpenAIUsage
		totalCopilotUsage copilotUsageTotals
		hasCopilotUsage   bool
		lastHeaders       http.Header
		executedQueries   []string
		finalResp         *models.OpenAIResponse
		prevOperation     *routeOperation
		headerWritten     bool
	)
	clientStream := newGeminiGoogleSearchClientStream(w, stream)

	for round := 0; round <= geminiMaxWebSearchRounds; round++ {
		roundReq := workingReq
		if round == geminiMaxWebSearchRounds {
			roundReq.Tools = filterOutGeminiSyntheticWebSearchTool(workingReq.Tools)
			if len(roundReq.Tools) == 0 {
				roundReq.ToolChoice = nil
				roundReq.ParallelToolCalls = nil
			}
		}

		var roundOp *routeOperation
		if round == 0 {
			roundOp = routeOperationFromContext(r.Context())
		} else if prevOperation != nil {
			roundOp = prevOperation.newContinuationOperation(r.Context())
		}

		outcome := h.executeGeminiGoogleSearchRound(w, r, &roundReq, clientStream, roundOp, totalUsage, totalCopilotUsage, executedQueries, scope)
		if outcome.operation != nil {
			prevOperation = outcome.operation
			if !headerWritten {
				w.Header().Set("X-Vekil-Request-ID", outcome.operation.operationID())
				headerWritten = true
			}
		}
		if outcome.streamedToClient {
			return
		}
		if outcome.err != nil {
			if clientStream.started() {
				h.writeGeminiGoogleSearchStartedStreamFailure(r, clientStream, outcome, totalUsage)
				return
			}
			if h.handleShutdownError(w, r, nil, outcome.err) {
				return
			}
			if outcome.statusCode > 0 {
				mergeHeaderValues(w.Header(), convertedChatSafeHeaders(outcome.headers))
				writeGeminiError(w, outcome.statusCode, mapGeminiUpstreamStatus(outcome.statusCode), outcome.err.Error())
				return
			}
			var executionErr *chatExecutionError
			if errors.As(outcome.err, &executionErr) {
				observeChatExecutionError(r.Context(), executionErr)
				if len(executionErr.Headers) > 0 {
					mergeHeaderValues(w.Header(), executionErr.Headers)
				}
				if totalUsage != nil || executionErr.Usage != nil {
					observeOpenAIUsage(r.Context(), accumulateOpenAIUsage(totalUsage, executionErr.Usage))
				}
				writeGeminiError(w, executionErr.StatusCode, mapGeminiUpstreamStatus(executionErr.StatusCode), executionErr.Message)
				return
			}
			h.writeGeminiUpstreamFailure(w, outcome.err)
			return
		}

		oaiResp := outcome.response
		lastHeaders = outcome.headers
		totalUsage = accumulateOpenAIUsage(totalUsage, oaiResp.Usage)
		observeOpenAIUsage(r.Context(), totalUsage)
		if roundCopilot, ok := parseCopilotUsage(oaiResp.CopilotUsage); ok {
			totalCopilotUsage.add(roundCopilot)
			hasCopilotUsage = true
			observeCopilotUsageTotals(r.Context(), totalCopilotUsage)
		} else if hasCopilotUsage {
			observeCopilotUsageTotals(r.Context(), totalCopilotUsage)
		}

		searchCalls, otherCalls := splitGeminiSyntheticWebSearchCalls(oaiResp)
		if len(searchCalls) == 0 || round == geminiMaxWebSearchRounds {
			finalResp = oaiResp
			break
		}

		if len(otherCalls) > 0 {
			assistantMsg := oaiResp.Choices[0].Message
			if assistantMsg.Role == "" {
				assistantMsg.Role = "assistant"
			}
			workingReq.Messages = append(workingReq.Messages, assistantMsg)
			for _, call := range searchCalls {
				workingReq.Messages = append(workingReq.Messages, h.executeGeminiSearchToolMessage(r.Context(), call, &executedQueries))
			}
			for _, call := range otherCalls {
				contentJSON, _ := json.Marshal("deferred: complete web search before invoking client tools")
				workingReq.Messages = append(workingReq.Messages, models.OpenAIMessage{
					Role:       "tool",
					ToolCallID: call.ID,
					Content:    contentJSON,
				})
			}
			continue
		}

		assistantMsg := oaiResp.Choices[0].Message
		if assistantMsg.Role == "" {
			assistantMsg.Role = "assistant"
		}
		workingReq.Messages = append(workingReq.Messages, assistantMsg)

		for _, call := range searchCalls {
			workingReq.Messages = append(workingReq.Messages, h.executeGeminiSearchToolMessage(r.Context(), call, &executedQueries))
		}
	}

	if finalResp == nil {
		writeGeminiError(w, http.StatusBadGateway, "UNAVAILABLE", "web search completed without a response")
		return
	}
	if totalUsage != nil {
		finalResp.Usage = totalUsage
		observeOpenAIUsage(r.Context(), totalUsage)
	}

	if clientStream.started() {
		state := clientStream.state
		state.groundingQueries = executedQueries
		state.storedUsage = totalUsage
		if state.storedFinishReason == "" && len(finalResp.Choices) > 0 && finalResp.Choices[0].FinishReason != nil {
			state.storedFinishReason = *finalResp.Choices[0].FinishReason
		}
		_, clientCalls := splitGeminiSyntheticWebSearchCalls(finalResp)
		if err := clientStream.syncReplayAssistantContent(h.responsesChatReplayStore(), clientCalls); err != nil {
			h.writeGeminiGoogleSearchStartedStreamFailure(r, clientStream, geminiGoogleSearchRoundOutcome{err: err}, totalUsage)
			return
		}
		indexedCalls := make([]models.OpenAIToolCall, len(clientCalls))
		for i, call := range clientCalls {
			index := i
			call.Index = &index
			indexedCalls[i] = call
		}
		if len(indexedCalls) > 0 && !state.consumeToolCalls(indexedCalls) {
			return
		}
		if state.finish() {
			h.maybeRewriteOrCaptureOpenAIChatToolCommands(r.Context(), finalResp, h.toolContexts, scope, false)
		} else if state.upstreamProtocolError != nil {
			h.writeGeminiGoogleSearchStartedStreamFailure(r, clientStream, geminiGoogleSearchRoundOutcome{err: state.upstreamProtocolError, statusCode: http.StatusBadGateway}, totalUsage)
		}
		return
	}

	mergeHeaderValues(w.Header(), convertedChatSafeHeaders(lastHeaders))
	geminiResp := TranslateOpenAIToGemini(finalResp)
	if geminiResp == nil {
		writeGeminiError(w, http.StatusBadGateway, "UNAVAILABLE", errGeminiToolCall.Error())
		return
	}
	h.maybeRewriteOrCaptureOpenAIChatToolCommands(r.Context(), finalResp, h.toolContexts, scope, false)
	geminiResp = annotateGeminiURLContext(r.Context(), geminiResp)
	if len(executedQueries) > 0 && len(geminiResp.Candidates) > 0 {
		geminiResp.Candidates[0].GroundingMetadata = &models.GeminiGroundingMetadata{
			WebSearchQueries: executedQueries,
		}
	}

	if stream {
		setSSEHeaders(w)
		_ = writeGeminiSSEData(w, geminiResp)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(geminiResp)
}

func (h *ProxyHandler) executeGeminiSearchToolMessage(ctx context.Context, call models.OpenAIToolCall, executedQueries *[]string) models.OpenAIMessage {
	query, parseErr := extractGeminiWebSearchQuery(call.Function.Arguments)
	var toolOutput string
	if parseErr != nil {
		toolOutput = "web search error: " + parseErr.Error()
	} else {
		*executedQueries = append(*executedQueries, query)
		toolOutput = h.executeGeminiWebSearchCall(ctx, query)
	}
	contentJSON, _ := json.Marshal(toolOutput)
	return models.OpenAIMessage{
		Role:       "tool",
		ToolCallID: call.ID,
		Content:    contentJSON,
	}
}

func (h *ProxyHandler) executeGeminiGoogleSearchRound(
	w http.ResponseWriter,
	r *http.Request,
	roundReq *models.OpenAIRequest,
	clientStream *geminiGoogleSearchClientStream,
	roundOp *routeOperation,
	priorUsage *models.OpenAIUsage,
	priorCopilotUsage copilotUsageTotals,
	executedQueries []string,
	scope string,
) (outcome geminiGoogleSearchRoundOutcome) {
	streaming := clientStream != nil
	reqCopy := *roundReq
	forceStream := !streaming && len(reqCopy.Tools) > 0 && !openAIToolChoiceIsNone(reqCopy.ToolChoice)
	wantStream := streaming || forceStream
	if wantStream {
		streamFlag := true
		reqCopy.Stream = &streamFlag
		reqCopy.StreamOptions = &models.StreamOptions{IncludeUsage: true}
	} else {
		streamFlag := false
		reqCopy.Stream = &streamFlag
		reqCopy.StreamOptions = nil
	}

	oaiBody, err := json.Marshal(&reqCopy)
	if err != nil {
		return geminiGoogleSearchRoundOutcome{
			statusCode: http.StatusInternalServerError,
			err:        errors.New("failed to marshal request"),
		}
	}

	upstreamCtx, upstreamCancel := h.newInferenceUpstreamContextFrom(r.Context(), wantStream)
	defer upstreamCancel()
	defer func() { outcome.err = normalizeGeminiGoogleSearchRoundError(upstreamCtx, outcome.err) }()
	if roundOp != nil {
		upstreamCtx = withRouteOperation(upstreamCtx, roundOp)
	}
	upstreamCtx, routeOp, _, err := h.withChatExecutionRoute(upstreamCtx, r.Context(), reqCopy.Model, oaiBody, false)
	if err != nil {
		return geminiGoogleSearchRoundOutcome{operation: routeOp, err: err}
	}

	mode := chatCompletionsMode{
		clientRequestedStream: streaming,
		forceUpstreamStream:   forceStream,
		injectedStreamUsage:   wantStream,
	}

	result, err := h.executeRoutedChatCompletions(upstreamCtx, oaiBody, mode, chatExecutionOptions{}, reqCopy.Model)
	if err != nil {
		return geminiGoogleSearchRoundOutcome{operation: routeOp, err: err}
	}

	result, oaiBody, mode = h.retryRoutedChatExecutionWithoutInjectedStreamOptions(upstreamCtx, result, oaiBody, mode, reqCopy.Model)
	observeChatExecutionRoute(r.Context(), result)
	result.observeUpstreamError(r.Context())
	headers := chatExecutionUpstreamHeaders(result)
	observeUpstreamHeaders(r.Context(), headers)

	if result.Response != nil && result.Response.StatusCode != http.StatusOK {
		resp := result.Response
		defer func() { _ = resp.Body.Close() }()
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		observeUpstreamErrorDetail(r.Context(), resp.StatusCode, errBody)
		detail := formatUpstreamErrorMessage(resp.StatusCode, errBody)
		h.log.Error("upstream error",
			logger.F("endpoint", "gemini"),
			logger.F("status", resp.StatusCode),
			logger.F("request_bytes", len(oaiBody)),
			logger.F("response_bytes", len(errBody)),
		)
		return geminiGoogleSearchRoundOutcome{
			headers:    resp.Header,
			statusCode: resp.StatusCode,
			operation:  routeOp,
			err:        errors.New(detail),
		}
	}

	if routeOp != nil && routeOp.pinnedTarget() == "" && result.Response != nil {
		if info, ok := explicitRouteResponseInfoFromResponse(result.Response); ok && strings.TrimSpace(info.targetID) != "" {
			routeOp.pinTarget(info.targetID)
		}
	}

	if streaming {
		return h.consumeGeminiGoogleSearchClientStreamRound(w, r, upstreamCtx, clientStream, routeOp, result, headers, priorUsage, priorCopilotUsage, executedQueries, scope)
	}

	if mode.forceUpstreamStream {
		var oaiResp *models.OpenAIResponse
		var aggregateErr error
		if result.Stream != nil {
			oaiResp, aggregateErr = aggregateChatStreamEventsWithOptions(result.Stream, openAIResponseBuildOptions{preserveInvalidToolArguments: true})
		} else if result.Response != nil {
			var successfulHeaders http.Header
			var replacementResp *http.Response
			oaiResp, replacementResp, aggregateErr = h.aggregateExplicitChatCompletionsResponse(upstreamCtx, result.Response, oaiBody, mode, aggregateGeminiStreamToResponseWithProgress, &successfulHeaders)
			if replacementResp != nil {
				defer func() { _ = replacementResp.Body.Close() }()
				errBody, _ := io.ReadAll(io.LimitReader(replacementResp.Body, 4096))
				observeUpstreamErrorDetail(r.Context(), replacementResp.StatusCode, errBody)
				detail := formatUpstreamErrorMessage(replacementResp.StatusCode, errBody)
				return geminiGoogleSearchRoundOutcome{
					headers:    replacementResp.Header,
					statusCode: replacementResp.StatusCode,
					operation:  routeOp,
					err:        errors.New(detail),
				}
			}
			if len(successfulHeaders) > 0 {
				headers = successfulHeaders
			}
		} else {
			aggregateErr = errors.New("forced stream returned no stream")
		}
		if aggregateErr != nil {
			var nativeStreamErr *openAIStreamError
			if errors.As(aggregateErr, &nativeStreamErr) {
				errHeaders := nativeStreamErr.headers
				if len(errHeaders) == 0 {
					errHeaders = headers
				}
				return geminiGoogleSearchRoundOutcome{
					headers:    errHeaders,
					statusCode: nativeStreamErr.httpStatus(),
					operation:  routeOp,
					err:        errors.New(nativeStreamErr.Error()),
				}
			}
			return geminiGoogleSearchRoundOutcome{headers: headers, operation: routeOp, err: aggregateErr}
		}
		return geminiGoogleSearchRoundOutcome{response: oaiResp, headers: headers, operation: routeOp}
	}

	if result.Completion != nil {
		return geminiGoogleSearchRoundOutcome{response: result.Completion, headers: headers, operation: routeOp}
	}

	if result.Response == nil {
		return geminiGoogleSearchRoundOutcome{
			headers:    headers,
			statusCode: http.StatusBadGateway,
			operation:  routeOp,
			err:        errors.New("upstream returned no response"),
		}
	}
	body := newLifecycleAwareReadCloser(result.Response.Body, upstreamCtx)
	defer func() { _ = body.Close() }()
	parsed, err := readOpenAIChatCompletion(body)
	if err != nil {
		if body.canceledAtFailure() {
			return geminiGoogleSearchRoundOutcome{headers: headers, operation: routeOp, err: context.Canceled}
		}
		return geminiGoogleSearchRoundOutcome{
			headers:    headers,
			statusCode: http.StatusInternalServerError,
			operation:  routeOp,
			err:        errors.New("failed to parse upstream response"),
		}
	}
	return geminiGoogleSearchRoundOutcome{response: parsed, headers: headers, operation: routeOp}
}

func (h *ProxyHandler) consumeGeminiGoogleSearchClientStreamRound(
	w http.ResponseWriter,
	r *http.Request,
	upstreamCtx context.Context,
	clientStream *geminiGoogleSearchClientStream,
	routeOp *routeOperation,
	result chatExecutionResult,
	headers http.Header,
	priorUsage *models.OpenAIUsage,
	priorCopilotUsage copilotUsageTotals,
	executedQueries []string,
	scope string,
) geminiGoogleSearchRoundOutcome {
	aggregator := newOpenAIResponseAggregator()
	tracked := clientStream.tracked
	var roundCommitted bool
	var bufferedText []string
	var sawSyntheticSearch bool
	var sawAnyToolCall bool
	var roundUsage *models.OpenAIUsage
	var roundCopilotUsage json.RawMessage
	var roundCopilotTotals copilotUsageTotals
	var hasRoundCopilotUsage bool
	if clientStream.started() {
		clientStream.state.groundingQueries = executedQueries
	}

	flushBufferedText := func() bool {
		if len(bufferedText) == 0 {
			return true
		}
		for _, text := range bufferedText {
			if !clientStream.emitText(text) {
				return false
			}
		}
		bufferedText = nil
		return true
	}

	startStreaming := func() bool {
		if !roundCommitted {
			roundCommitted = true
			markExplicitRouteDownstreamCommitment(upstreamCtx, downstreamCommitmentProtocolFrame)
		}
		if clientStream.started() {
			return flushBufferedText()
		}
		mergeHeaderValues(w.Header(), convertedChatSafeHeaders(headers))
		setSSEHeaders(tracked)
		clientStream.state = newGeminiStreamState(tracked)
		clientStream.state.groundingQueries = executedQueries
		clientStream.state.urlContext = geminiURLContextMetadataFromContext(r.Context())
		return flushBufferedText()
	}

	handleChunk := func(chunk models.OpenAIStreamChunk) (bool, error) {
		if !rawJSONIsNullOrEmpty(chunk.CopilotUsage) {
			roundCopilotUsage = append(json.RawMessage(nil), chunk.CopilotUsage...)
			if parsed, ok := parseCopilotUsage(chunk.CopilotUsage); ok {
				roundCopilotTotals.merge(parsed)
				hasRoundCopilotUsage = true
			}
		}
		if chunk.Usage != nil {
			roundUsage = chunk.Usage
		}
		for _, choice := range chunk.Choices {
			if err := validateGeminiToolCallIndexes(choice.Delta.ToolCalls); err != nil {
				return false, err
			}
			for _, tc := range choice.Delta.ToolCalls {
				sawAnyToolCall = true
				if tc.Function.Name == geminiSyntheticWebSearchToolName {
					sawSyntheticSearch = true
				}
			}
		}
		aggregator.addChunk(chunk)

		if sawSyntheticSearch {
			return true, nil
		}

		for _, choice := range chunk.Choices {
			if choice.Delta.Content != nil {
				var text string
				if err := json.Unmarshal(choice.Delta.Content, &text); err == nil && text != "" {
					if !sawAnyToolCall {
						if !startStreaming() {
							return false, errChatStreamClientWriteFailed
						}
						if !clientStream.emitText(text) {
							return false, errChatStreamClientWriteFailed
						}
					} else {
						bufferedText = append(bufferedText, text)
					}
				}
			}
			if choice.Delta.Refusal != nil {
				var refusal string
				if err := json.Unmarshal(choice.Delta.Refusal, &refusal); err == nil && refusal != "" {
					if !sawAnyToolCall {
						if !startStreaming() {
							return false, errChatStreamClientWriteFailed
						}
						if !clientStream.emitText(refusal) {
							return false, errChatStreamClientWriteFailed
						}
					} else {
						bufferedText = append(bufferedText, refusal)
					}
				}
			}
			if clientStream.started() && choice.FinishReason != nil {
				clientStream.state.storedFinishReason = *choice.FinishReason
			}
			if clientStream.started() && len(choice.Delta.ToolCalls) > 0 {
				if !clientStream.state.consumeToolCalls(choice.Delta.ToolCalls) {
					if clientStream.state.upstreamProtocolError != nil {
						return false, clientStream.state.upstreamProtocolError
					}
					return false, errChatStreamClientWriteFailed
				}
			}
		}
		return true, nil
	}

	var streamErr error
	var sawDone bool
	if result.Stream != nil {
		streamErr = consumeChatStreamEvents(result.Stream, func(chunk models.OpenAIStreamChunk) error {
			ok, err := handleChunk(chunk)
			if err != nil {
				return err
			}
			if !ok {
				return errChatStreamClientWriteFailed
			}
			return nil
		}, nil)
		sawDone = streamErr == nil
	} else if result.Response != nil {
		body := newLifecycleAwareReadCloser(result.Response.Body, upstreamCtx)
		defer func() { _ = body.Close() }()
		var chunkErr error
		sawDone, streamErr = consumeOpenAIStreamChunks(body, func(chunk models.OpenAIStreamChunk) bool {
			ok, err := handleChunk(chunk)
			if err != nil {
				chunkErr = err
				return false
			}
			return ok
		})
		if chunkErr != nil {
			streamErr = chunkErr
		} else if streamErr != nil && body.canceledAtFailure() {
			streamErr = context.Canceled
		}
	} else if result.Completion != nil {
		return geminiGoogleSearchRoundOutcome{response: result.Completion, headers: headers, operation: routeOp}
	} else {
		streamErr = errors.New("stream returned no body")
	}

	if streamErr != nil || !sawDone {
		if hasRoundCopilotUsage {
			combinedCopilot := priorCopilotUsage
			combinedCopilot.add(roundCopilotTotals)
			observeCopilotUsageTotals(r.Context(), combinedCopilot)
		}
		if clientStream.started() {
			if h.handleCanonicalChatStreamLifecycleError(w, r, upstreamCtx, tracked.committed, streamErr, clientStream.writeShutdown) {
				return geminiGoogleSearchRoundOutcome{operation: routeOp, streamedToClient: true}
			}
			if errors.Is(streamErr, errChatStreamClientWriteFailed) {
				return geminiGoogleSearchRoundOutcome{operation: routeOp, streamedToClient: true}
			}
			var execErr *chatExecutionError
			var nativeErr *openAIStreamError
			status := http.StatusBadGateway
			message := "upstream stream ended before [DONE]"
			if errors.As(streamErr, &execErr) {
				status = chatStreamErrorStatus(execErr)
				message = chatStreamErrorMessage(execErr)
				observeOpenAIUsage(r.Context(), accumulateOpenAIUsage(priorUsage, execErr.Usage))
				observeChatExecutionError(r.Context(), execErr)
			} else if errors.As(streamErr, &nativeErr) {
				status = nativeErr.httpStatus()
				message = nativeErr.Error()
			} else if streamErr != nil {
				message = streamErr.Error()
			}
			observeResponseFailureStatus(r.Context(), status)
			clientStream.state.writeError(status, message)
			return geminiGoogleSearchRoundOutcome{operation: routeOp, streamedToClient: true}
		}

		if streamErr == nil {
			streamErr = fmt.Errorf("stream ended before [DONE]")
		}
		var nativeErr *openAIStreamError
		if errors.As(streamErr, &nativeErr) {
			errHeaders := nativeErr.headers
			if len(errHeaders) == 0 {
				errHeaders = headers
			}
			return geminiGoogleSearchRoundOutcome{
				headers:    errHeaders,
				statusCode: nativeErr.httpStatus(),
				operation:  routeOp,
				err:        errors.New(nativeErr.Error()),
			}
		}
		return geminiGoogleSearchRoundOutcome{headers: headers, operation: routeOp, err: streamErr}
	}

	built := aggregator.buildResponseWithOptions(openAIResponseBuildOptions{preserveInvalidToolArguments: true})
	if roundUsage != nil {
		built.Usage = roundUsage
	}
	if !rawJSONIsNullOrEmpty(roundCopilotUsage) {
		built.CopilotUsage = roundCopilotUsage
	}

	searchCalls, _ := splitGeminiSyntheticWebSearchCalls(built)
	if len(searchCalls) > 0 {
		if clientStream.started() {
			clientStream.discardRoundToolCalls()
		}
		return geminiGoogleSearchRoundOutcome{response: built, headers: headers, operation: routeOp}
	}

	if clientStream.started() {
		if !startStreaming() {
			return geminiGoogleSearchRoundOutcome{operation: routeOp, streamedToClient: true}
		}
		state := clientStream.state
		finalUsage := accumulateOpenAIUsage(priorUsage, built.Usage)
		observeOpenAIUsage(r.Context(), finalUsage)
		if hasRoundCopilotUsage {
			combinedCopilot := priorCopilotUsage
			combinedCopilot.add(roundCopilotTotals)
			observeCopilotUsageTotals(r.Context(), combinedCopilot)
		} else if parsed, ok := parseCopilotUsage(built.CopilotUsage); ok {
			combinedCopilot := priorCopilotUsage
			combinedCopilot.add(parsed)
			observeCopilotUsageTotals(r.Context(), combinedCopilot)
		}
		if finalUsage != nil {
			state.storedUsage = finalUsage
		}
		if len(built.Choices) > 0 && built.Choices[0].FinishReason != nil && state.storedFinishReason == "" {
			state.storedFinishReason = *built.Choices[0].FinishReason
		}
		if len(built.Choices) > 0 && len(built.Choices[0].Message.ToolCalls) > 0 {
			if err := clientStream.syncReplayAssistantContent(h.responsesChatReplayStore(), built.Choices[0].Message.ToolCalls); err != nil {
				h.writeGeminiGoogleSearchStartedStreamFailure(r, clientStream, geminiGoogleSearchRoundOutcome{err: err}, finalUsage)
				return geminiGoogleSearchRoundOutcome{operation: routeOp, streamedToClient: true}
			}
		}
		if state.finish() {
			h.maybeRewriteOrCaptureOpenAIChatToolCommands(r.Context(), built, h.toolContexts, scope, false)
		} else if state.upstreamProtocolError != nil {
			h.writeGeminiGoogleSearchStartedStreamFailure(r, clientStream, geminiGoogleSearchRoundOutcome{err: state.upstreamProtocolError, statusCode: http.StatusBadGateway}, finalUsage)
		}
		return geminiGoogleSearchRoundOutcome{operation: routeOp, streamedToClient: true}
	}

	return geminiGoogleSearchRoundOutcome{response: built, headers: headers, operation: routeOp}
}

func (h *ProxyHandler) executeGeminiWebSearchCall(ctx context.Context, query string) string {
	raw, err := h.callWebSearchUpstream(ctx, query)
	if err != nil {
		h.log.Warn("gemini googleSearch web search failed", logger.Err(err))
		return "web search failed: " + err.Error()
	}
	return extractMCPToolResultText(raw)
}

func extractMCPToolResultText(raw json.RawMessage) string {
	var result struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(raw, &result); err == nil && len(result.Content) > 0 {
		var parts []string
		for _, item := range result.Content {
			if strings.TrimSpace(item.Text) != "" {
				parts = append(parts, item.Text)
			}
		}
		if len(parts) > 0 {
			return strings.Join(parts, "\n")
		}
	}
	return string(raw)
}

func extractGeminiWebSearchQuery(arguments string) (string, error) {
	var args struct {
		Query string `json:"query"`
	}
	if err := json.Unmarshal([]byte(arguments), &args); err != nil {
		return "", fmt.Errorf("invalid arguments: %w", err)
	}
	query := strings.TrimSpace(args.Query)
	if query == "" {
		return "", errors.New("query is required")
	}
	return query, nil
}

func splitGeminiSyntheticWebSearchCalls(resp *models.OpenAIResponse) (searchCalls, otherCalls []models.OpenAIToolCall) {
	if resp == nil || len(resp.Choices) == 0 {
		return nil, nil
	}
	for _, call := range resp.Choices[0].Message.ToolCalls {
		if call.Function.Name == geminiSyntheticWebSearchToolName {
			searchCalls = append(searchCalls, call)
		} else {
			otherCalls = append(otherCalls, call)
		}
	}
	return searchCalls, otherCalls
}

func filterOutGeminiSyntheticWebSearchTool(tools []models.OpenAITool) []models.OpenAITool {
	if len(tools) == 0 {
		return nil
	}
	filtered := make([]models.OpenAITool, 0, len(tools))
	for _, tool := range tools {
		if tool.Function.Name == geminiSyntheticWebSearchToolName {
			continue
		}
		filtered = append(filtered, tool)
	}
	return filtered
}

func accumulateOpenAIUsage(total, next *models.OpenAIUsage) *models.OpenAIUsage {
	if next == nil {
		return total
	}
	if total == nil {
		total = &models.OpenAIUsage{}
	}
	merged := *total
	merged.PromptTokens += next.PromptTokens
	merged.CompletionTokens += next.CompletionTokens
	merged.TotalTokens += next.TotalTokens
	merged.ReasoningTokens += next.ReasoningTokens
	if total.PromptTokensDetails != nil || next.PromptTokensDetails != nil {
		details := models.OpenAIPromptTokensDetails{}
		if total.PromptTokensDetails != nil {
			details.CachedTokens = total.PromptTokensDetails.CachedTokens
		}
		if next.PromptTokensDetails != nil {
			details.CachedTokens += next.PromptTokensDetails.CachedTokens
		}
		merged.PromptTokensDetails = &details
	}
	if total.CompletionTokensDetails != nil || next.CompletionTokensDetails != nil {
		merged.CompletionTokensDetails = &models.OpenAICompletionTokensDetails{
			ReasoningTokens: openAIReasoningTokens(total) + openAIReasoningTokens(next),
		}
	}
	return &merged
}

func openAIReasoningTokens(usage *models.OpenAIUsage) int {
	if usage.CompletionTokensDetails != nil && usage.CompletionTokensDetails.ReasoningTokens > 0 {
		return usage.CompletionTokensDetails.ReasoningTokens
	}
	return usage.ReasoningTokens
}

func normalizeGeminiGoogleSearchRoundError(ctx context.Context, err error) error {
	if err == nil || errors.Is(err, errProxyLifecycleShutdown) {
		return err
	}
	if ctx != nil && errors.Is(context.Cause(ctx), errProxyLifecycleShutdown) && contextTerminationMatches(ctx, err) {
		return errProxyLifecycleShutdown
	}
	return err
}
