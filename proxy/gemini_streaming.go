package proxy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/sozercan/vekil/models"
)

const geminiSSEKeepAliveInterval = 15 * time.Second

type geminiSSEKeepAliveWriter struct {
	w             http.ResponseWriter
	mu            sync.Mutex
	activity      chan struct{}
	stop          chan struct{}
	stopOnce      sync.Once
	done          chan struct{}
	committed     bool
	failed        bool
	onWriteFailed func()
}

func startGeminiSSEKeepAlive(w http.ResponseWriter, interval time.Duration) *geminiSSEKeepAliveWriter {
	return startGeminiSSEKeepAliveWithFailureCallback(w, interval, nil)
}

func startGeminiSSEKeepAliveWithFailureCallback(w http.ResponseWriter, interval time.Duration, onWriteFailed func()) *geminiSSEKeepAliveWriter {
	if interval <= 0 {
		return nil
	}
	kw := &geminiSSEKeepAliveWriter{
		w:             w,
		activity:      make(chan struct{}, 1),
		stop:          make(chan struct{}),
		done:          make(chan struct{}),
		onWriteFailed: onWriteFailed,
	}
	go func() {
		defer close(kw.done)
		timer := time.NewTimer(interval)
		defer timer.Stop()
		for {
			select {
			case <-kw.stop:
				return
			case <-kw.activity:
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				timer.Reset(interval)
			case <-timer.C:
				kw.mu.Lock()
				writeFailed := false
				if !kw.failed {
					if !kw.committed {
						setSSEHeaders(kw.w)
						kw.committed = true
					}
					if _, err := io.WriteString(kw.w, "\n\n"); err != nil {
						kw.failed = true
						writeFailed = true
					} else if f, ok := kw.w.(http.Flusher); ok {
						f.Flush()
					}
				}
				kw.mu.Unlock()
				if writeFailed {
					if kw.onWriteFailed != nil {
						kw.onWriteFailed()
					}
					return
				}
				timer.Reset(interval)
			}
		}
	}()
	return kw
}

func (kw *geminiSSEKeepAliveWriter) Header() http.Header {
	return kw.w.Header()
}

func (kw *geminiSSEKeepAliveWriter) WriteHeader(statusCode int) {
	kw.mu.Lock()
	defer kw.mu.Unlock()
	if !kw.committed {
		setSSEHeaders(kw.w)
		kw.committed = true
	}
	kw.w.WriteHeader(statusCode)
}

func (kw *geminiSSEKeepAliveWriter) Write(p []byte) (int, error) {
	kw.mu.Lock()
	defer kw.mu.Unlock()
	writer := kw.w
	if !kw.committed {
		header := writer.Header()
		header.Set("Content-Type", "text/event-stream")
		header.Set("X-Content-Type-Options", "nosniff")
		header.Set("Cache-Control", "no-cache")
		header.Set("Connection", "keep-alive")
		kw.committed = true
	}
	n, err := writer.Write(p)
	if err != nil {
		kw.failed = true
	} else {
		select {
		case kw.activity <- struct{}{}:
		default:
		}
	}
	return n, err
}

func (kw *geminiSSEKeepAliveWriter) Flush() {
	kw.mu.Lock()
	defer kw.mu.Unlock()
	if !kw.committed {
		setSSEHeaders(kw.w)
		kw.committed = true
	}
	if f, ok := kw.w.(http.Flusher); ok {
		f.Flush()
	}
}

func (kw *geminiSSEKeepAliveWriter) Committed() bool {
	if kw == nil {
		return false
	}
	kw.mu.Lock()
	defer kw.mu.Unlock()
	return kw.committed
}

func (kw *geminiSSEKeepAliveWriter) Failed() bool {
	if kw == nil {
		return false
	}
	kw.mu.Lock()
	defer kw.mu.Unlock()
	return kw.failed
}

func (kw *geminiSSEKeepAliveWriter) Close() {
	if kw == nil {
		return
	}
	kw.stopOnce.Do(func() {
		close(kw.stop)
	})
	<-kw.done
}

type geminiStreamingToolCall struct {
	ID        string
	Name      string
	Arguments strings.Builder
}

func writeGeminiSSEData(w http.ResponseWriter, data interface{}) error {
	buf := bufPool.Get().(*bytes.Buffer)
	buf.Reset()
	defer bufPool.Put(buf)

	enc := json.NewEncoder(buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(data); err != nil {
		return err
	}

	payload := bytes.TrimRight(buf.Bytes(), "\n")
	if _, err := fmt.Fprintf(w, "data: %s\n\n", payload); err != nil {
		return err
	}

	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}

	return nil
}

func StreamOpenAIToGemini(w http.ResponseWriter, body io.ReadCloser) {
	StreamOpenAIToGeminiWithFinalResponse(w, body, nil, nil)
}

func StreamOpenAIToGeminiWithFinalResponse(
	w http.ResponseWriter,
	body io.ReadCloser,
	onError func(status int),
	onFinalResponse func(*models.OpenAIResponse),
	onUsageCallbacks ...func(*models.OpenAIUsage),
) {
	streamOpenAIToGeminiWithLifecycle(w, body, onError, onFinalResponse, streamLifecycleHooks{}, onUsageCallbacks...)
}

func streamOpenAIToGeminiWithLifecycle(
	w http.ResponseWriter,
	body io.ReadCloser,
	onError func(status int),
	onFinalResponse func(*models.OpenAIResponse),
	lifecycle streamLifecycleHooks,
	onUsageCallbacks ...func(*models.OpenAIUsage),
) {
	defer func() { _ = body.Close() }()
	setSSEHeaders(w)
	keepAlive := startGeminiSSEKeepAliveWithFailureCallback(w, geminiSSEKeepAliveInterval, func() {
		_ = body.Close()
	})
	defer keepAlive.Close()
	w = keepAlive

	state := newGeminiStreamState(w)
	state.urlContext = lifecycle.geminiURLContext
	state.commitHeaders()
	var aggregator *openAIResponseAggregator
	if onFinalResponse != nil {
		aggregator = newOpenAIResponseAggregator()
	}
	onUsage := firstOpenAIUsageCallback(onUsageCallbacks)

	sawDone, err := consumeOpenAIStreamChunks(body, func(chunk models.OpenAIStreamChunk) bool {
		if lifecycle.onCopilotUsage != nil && !rawJSONIsNullOrEmpty(chunk.CopilotUsage) {
			lifecycle.onCopilotUsage(chunk.CopilotUsage)
		}
		if onUsage != nil && chunk.Usage != nil {
			onUsage(chunk.Usage)
		}
		if !state.consumeChunk(chunk) {
			return false
		}
		if aggregator != nil {
			aggregator.addChunk(chunk)
		}
		return true
	})
	if state.upstreamProtocolError != nil {
		if onError != nil && !state.clientWriteFailed {
			onError(http.StatusBadGateway)
		}
		state.writeError(http.StatusBadGateway, state.upstreamProtocolError.Error())
		return
	}
	if err != nil {
		keepAlive.Close()
		if keepAlive.Failed() {
			state.clientWriteFailed = true
			return
		}
		var streamErr *openAIStreamError
		if errors.As(err, &streamErr) {
			status := streamErr.httpStatus()
			if onError != nil && !state.clientWriteFailed {
				onError(status)
			}
			state.writeError(status, streamErr.Error())
			return
		}
		committed := keepAlive.Committed()
		if lifecycle.suppressTransportCancellation(committed) {
			if committed && !state.clientWriteFailed {
				state.writeError(http.StatusServiceUnavailable, "server shutting down")
			}
			return
		}
		if onError != nil && !state.clientWriteFailed {
			onError(http.StatusBadGateway)
		}
		state.writeError(http.StatusBadGateway, fmt.Sprintf("upstream stream read failed: %v", err))
		return
	}
	if !sawDone {
		keepAlive.Close()
		if keepAlive.Failed() {
			state.clientWriteFailed = true
			return
		}
		committed := keepAlive.Committed()
		if lifecycle.suppressTransportCancellation(committed) {
			if committed && !state.clientWriteFailed {
				state.writeError(http.StatusServiceUnavailable, "server shutting down")
			}
			return
		}
		if onError != nil && !state.clientWriteFailed {
			onError(http.StatusBadGateway)
		}
		state.writeError(http.StatusBadGateway, "upstream stream ended before [DONE]")
		return
	}

	if !state.finish() {
		if state.upstreamProtocolError != nil && !state.clientWriteFailed {
			if onError != nil {
				onError(http.StatusBadGateway)
			}
			state.writeError(http.StatusBadGateway, state.upstreamProtocolError.Error())
		}
		return
	}
	if onFinalResponse != nil {
		onFinalResponse(state.finalResponse(aggregator))
	}
}

func aggregateGeminiStreamToResponseWithProgress(body io.ReadCloser) (*models.OpenAIResponse, upstreamSemanticProgress, error) {
	defer func() { _ = body.Close() }()

	aggregator := newOpenAIResponseAggregator()
	var protocolErr error
	sawDone, progress, err := consumeOpenAIStreamChunksWithProgress(body, func(chunk models.OpenAIStreamChunk) bool {
		for _, choice := range chunk.Choices {
			if err := validateGeminiToolCallIndexes(choice.Delta.ToolCalls); err != nil {
				protocolErr = err
				return false
			}
		}
		aggregator.addChunk(chunk)
		return true
	})
	if protocolErr != nil {
		return nil, progress, protocolErr
	}
	if err != nil {
		return nil, progress, err
	}
	if !sawDone {
		return nil, progress, fmt.Errorf("stream ended before [DONE]")
	}

	return aggregator.buildResponseWithOptions(openAIResponseBuildOptions{preserveInvalidToolArguments: true}), progress, nil
}

type geminiStreamState struct {
	w                     http.ResponseWriter
	bufferedToolCalls     map[int]*geminiStreamingToolCall
	storedFinishReason    string
	storedUsage           *models.OpenAIUsage
	groundingQueries      []string
	urlContext            *models.GeminiURLContextMetadata
	upstreamProtocolError error
	clientWriteFailed     bool
}

func newGeminiStreamState(w http.ResponseWriter) *geminiStreamState {
	return &geminiStreamState{
		w:                 w,
		bufferedToolCalls: make(map[int]*geminiStreamingToolCall),
	}
}

func (s *geminiStreamState) commitHeaders() {
	s.w.WriteHeader(http.StatusOK)
	if f, ok := s.w.(http.Flusher); ok {
		f.Flush()
	}
}

func (s *geminiStreamState) consumeChunk(chunk models.OpenAIStreamChunk) bool {
	if chunk.Usage != nil {
		s.storedUsage = chunk.Usage
	}

	for _, choice := range chunk.Choices {
		if !s.consumeChoice(choice) {
			return false
		}
	}

	return true
}

func (s *geminiStreamState) consumeChoice(choice models.OpenAIStreamChoice) bool {
	if thoughtText := extractOpenAIMessageReasoningText(choice.Delta); thoughtText != "" {
		if !s.emitThought(thoughtText) {
			return false
		}
	}
	if choice.Delta.Content != nil {
		var text string
		if err := json.Unmarshal(choice.Delta.Content, &text); err == nil && text != "" {
			if !s.emitText(text) {
				return false
			}
		}
	}
	if choice.Delta.Refusal != nil {
		var refusal string
		if err := json.Unmarshal(choice.Delta.Refusal, &refusal); err == nil && refusal != "" {
			if !s.emitText(refusal) {
				return false
			}
		}
	}

	if len(choice.Delta.ToolCalls) > 0 && !s.consumeToolCalls(choice.Delta.ToolCalls) {
		return false
	}

	if choice.FinishReason != nil {
		s.storedFinishReason = *choice.FinishReason
	}

	return true
}

func (s *geminiStreamState) emitThought(text string) bool {
	candidateIndex := 0
	thought := true
	return s.writeData(models.GeminiGenerateContentResponse{
		Candidates: []models.GeminiCandidate{{
			Content: &models.GeminiContent{
				Role: "model",
				Parts: []models.GeminiPart{{
					Thought: &thought,
					Text:    stringPtr(text),
				}},
			},
			Index: &candidateIndex,
		}},
	})
}

func (s *geminiStreamState) emitText(text string) bool {
	candidateIndex := 0
	return s.writeData(models.GeminiGenerateContentResponse{
		Candidates: []models.GeminiCandidate{{
			Content: &models.GeminiContent{
				Role: "model",
				Parts: []models.GeminiPart{{
					Text: stringPtr(text),
				}},
			},
			Index: &candidateIndex,
		}},
	})
}

func (s *geminiStreamState) consumeToolCalls(toolCalls []models.OpenAIToolCall) bool {
	if err := validateGeminiToolCallIndexes(toolCalls); err != nil {
		s.upstreamProtocolError = err
		return false
	}

	for _, toolCall := range toolCalls {
		toolIndex := 0
		if toolCall.Index != nil {
			toolIndex = *toolCall.Index
		}

		buffered, ok := s.bufferedToolCalls[toolIndex]
		if !ok {
			buffered = &geminiStreamingToolCall{}
			s.bufferedToolCalls[toolIndex] = buffered
		}
		if toolCall.ID != "" {
			buffered.ID = toolCall.ID
		}
		if toolCall.Function.Name != "" {
			buffered.Name = toolCall.Function.Name
		}
		if toolCall.Function.Arguments != "" {
			buffered.Arguments.WriteString(toolCall.Function.Arguments)
		}
	}

	return true
}

func validateGeminiToolCallIndexes(toolCalls []models.OpenAIToolCall) error {
	for _, toolCall := range toolCalls {
		if toolCall.Index != nil && *toolCall.Index < 0 {
			return fmt.Errorf("upstream stream tool call index %d is invalid; indices must be non-negative", *toolCall.Index)
		}
	}
	return nil
}

func (s *geminiStreamState) finish() bool {
	if !s.flushToolCalls() {
		return false
	}

	return s.writeTail()
}

func (s *geminiStreamState) finalResponse(aggregator *openAIResponseAggregator) *models.OpenAIResponse {
	if !geminiGenerationInterrupted(s.storedFinishReason) {
		return aggregator.buildResponse()
	}
	resp := aggregator.buildResponseWithOptions(openAIResponseBuildOptions{preserveInvalidToolArguments: true})
	for i := range resp.Choices {
		message := &resp.Choices[i].Message
		message.ToolCalls = slices.DeleteFunc(message.ToolCalls, func(call models.OpenAIToolCall) bool {
			return !json.Valid([]byte(call.Function.Arguments))
		})
	}
	return resp
}

func (s *geminiStreamState) flushToolCalls() bool {
	if len(s.bufferedToolCalls) == 0 {
		return true
	}

	toolIndexes := make([]int, 0, len(s.bufferedToolCalls))
	for toolIndex := range s.bufferedToolCalls {
		if toolIndex < 0 {
			s.upstreamProtocolError = fmt.Errorf("upstream stream tool call index %d is invalid; indices must be non-negative", toolIndex)
			return false
		}
		toolIndexes = append(toolIndexes, toolIndex)
	}
	sort.Ints(toolIndexes)

	var parts []models.GeminiPart
	for _, toolIndex := range toolIndexes {
		buffered := s.bufferedToolCalls[toolIndex]
		normalized, err := geminiToolArguments(buffered.Name, buffered.Arguments.String(), s.storedFinishReason)
		if err != nil {
			s.upstreamProtocolError = err
			return false
		}
		if normalized == nil {
			continue
		}

		parts = append(parts, models.GeminiPart{
			FunctionCall: &models.GeminiFunctionCall{
				ID:   buffered.ID,
				Name: buffered.Name,
				Args: normalized,
			},
		})
	}

	if len(parts) == 0 {
		return true
	}

	candidateIndex := 0
	return s.writeData(models.GeminiGenerateContentResponse{
		Candidates: []models.GeminiCandidate{{
			Content: &models.GeminiContent{
				Role:  "model",
				Parts: parts,
			},
			Index: &candidateIndex,
		}},
	})
}

func (s *geminiStreamState) writeTail() bool {
	if s.storedFinishReason == "" && s.storedUsage == nil && len(s.groundingQueries) == 0 && s.urlContext == nil {
		return true
	}

	response := models.GeminiGenerateContentResponse{}
	if s.storedFinishReason != "" || len(s.groundingQueries) > 0 || s.urlContext != nil {
		candidateIndex := 0
		candidate := models.GeminiCandidate{
			Index: &candidateIndex,
		}
		if s.storedFinishReason != "" {
			candidate.FinishReason = mapOpenAIFinishReasonToGemini(&s.storedFinishReason)
		}
		if len(s.groundingQueries) > 0 {
			candidate.GroundingMetadata = &models.GeminiGroundingMetadata{
				WebSearchQueries: append([]string(nil), s.groundingQueries...),
			}
		}
		candidate.URLContextMetadata = s.urlContext
		response.Candidates = []models.GeminiCandidate{candidate}
	}
	if s.storedUsage != nil {
		response.UsageMetadata = buildGeminiUsageMetadata(s.storedUsage)
	}

	return s.writeData(response)
}

func (s *geminiStreamState) writeData(data interface{}) bool {
	if writeGeminiSSEData(s.w, data) != nil {
		s.clientWriteFailed = true
		return false
	}
	return true
}

func (s *geminiStreamState) writeError(statusCode int, message string) bool {
	message = strings.TrimSpace(message)
	if message == "" {
		message = "upstream stream ended unexpectedly"
	}
	return s.writeData(models.GeminiErrorResponse{
		Error: models.GeminiError{
			Code:    statusCode,
			Message: message,
			Status:  mapGeminiUpstreamStatus(statusCode),
		},
	})
}
