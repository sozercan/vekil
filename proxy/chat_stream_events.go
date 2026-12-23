package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"

	"github.com/sozercan/vekil/models"
)

const chatStreamEventBufferSize = 16

var (
	errChatStreamTerminated         = errors.New("chat stream already terminated")
	errChatStreamConsumerStopped    = errors.New("chat stream consumer stopped")
	errChatStreamMissingTermination = errors.New("chat stream closed without a terminal event")
	errChatStreamClientWriteFailed  = errors.New("writing chat stream to client failed")
)

type chatStreamControl interface {
	terminatesChatStream() bool
}

type chatStreamSuccess struct{}

func (chatStreamSuccess) terminatesChatStream() bool   { return true }
func (*chatExecutionError) terminatesChatStream() bool { return true }
func (carriedTurn) terminatesChatStream() bool         { return false }

type chatStreamEvent struct {
	chunk   models.OpenAIStreamChunk
	control chatStreamControl
}

type chatStreamError = chatExecutionError

func chatStreamErrorStatus(streamErr *chatStreamError) int {
	if streamErr == nil || streamErr.StatusCode < http.StatusBadRequest || streamErr.StatusCode > 599 {
		return http.StatusBadGateway
	}
	return streamErr.StatusCode
}

func chatStreamErrorMessage(streamErr *chatStreamError) string {
	if streamErr == nil {
		return "upstream stream error"
	}
	if message := strings.TrimSpace(streamErr.Message); message != "" {
		return message
	}
	if code := strings.TrimSpace(streamErr.Code); code != "" {
		return code
	}
	if errorType := strings.TrimSpace(streamErr.Type); errorType != "" {
		return errorType
	}
	return "upstream stream error"
}

type chatStreamEventWriter struct {
	ctx    context.Context
	events chan chatStreamEvent

	mu         sync.Mutex
	terminated bool
}

type chatStreamEventStream struct {
	ctx              context.Context
	cancel           context.CancelCauseFunc
	events           <-chan chatStreamEvent
	carriedReasoning carriedTurn
}

func newChatStreamEventPipe(parent context.Context) (*chatStreamEventWriter, *chatStreamEventStream) {
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancelCause(parent)
	events := make(chan chatStreamEvent, chatStreamEventBufferSize)
	return &chatStreamEventWriter{
		ctx:    ctx,
		events: events,
	}, &chatStreamEventStream{
		ctx:    ctx,
		cancel: cancel,
		events: events,
	}
}

func (w *chatStreamEventWriter) sendChunk(chunk models.OpenAIStreamChunk) error {
	return w.send(chatStreamEvent{chunk: chunk})
}

func (w *chatStreamEventWriter) sendCarriedReasoning(turn carriedTurn) error {
	if !turn.present() {
		return nil
	}
	return w.send(chatStreamEvent{control: turn})
}

func (w *chatStreamEventWriter) succeed() error {
	return w.send(chatStreamEvent{control: chatStreamSuccess{}})
}

func (w *chatStreamEventWriter) fail(streamErr *chatStreamError) error {
	if streamErr == nil {
		streamErr = &chatStreamError{StatusCode: http.StatusBadGateway}
	}
	return w.send(chatStreamEvent{control: streamErr})
}

func (w *chatStreamEventWriter) send(event chatStreamEvent) error {
	if w == nil {
		return errChatStreamTerminated
	}

	w.mu.Lock()
	defer w.mu.Unlock()
	if w.terminated {
		return errChatStreamTerminated
	}
	w.terminated = event.control != nil && event.control.terminatesChatStream()

	select {
	case w.events <- event:
		if w.terminated {
			close(w.events)
		}
		return nil
	case <-w.ctx.Done():
		return context.Cause(w.ctx)
	}
}

func (s *chatStreamEventStream) next() (chatStreamEvent, error) {
	if s == nil {
		return chatStreamEvent{}, errChatStreamMissingTermination
	}
	var event chatStreamEvent
	var ok bool
	select {
	case event, ok = <-s.events:
	default:
		select {
		case event, ok = <-s.events:
		case <-s.ctx.Done():
			return chatStreamEvent{}, context.Cause(s.ctx)
		}
	}
	if !ok {
		return chatStreamEvent{}, errChatStreamMissingTermination
	}
	return event, nil
}

func (s *chatStreamEventStream) stop(cause error) {
	if s == nil || s.cancel == nil {
		return
	}
	if cause == nil {
		cause = errChatStreamConsumerStopped
	}
	s.cancel(cause)
}

func consumeChatStreamEvents(stream *chatStreamEventStream, onChunk func(models.OpenAIStreamChunk) error,
	onCarriedReasoning func(carriedTurn) error,
) (err error) {
	defer func() { stream.stop(err) }()
	for {
		event, nextErr := stream.next()
		if nextErr != nil {
			return nextErr
		}
		switch control := event.control.(type) {
		case nil:
			if onChunk != nil {
				err = onChunk(event.chunk)
			}
		case carriedTurn:
			stream.carriedReasoning = control
			if onCarriedReasoning != nil {
				err = onCarriedReasoning(control)
			}
		case chatStreamSuccess:
			return nil
		case *chatStreamError:
			return control
		default:
			return fmt.Errorf("unknown chat stream control %T", control)
		}
		if err != nil {
			return err
		}
	}
}

type chatStreamEventCallbacks struct {
	DropUsage        bool
	SanitizeErrors   bool
	OnUsage          func(*models.OpenAIUsage)
	OnCopilotUsage   func(json.RawMessage)
	OnFinal          func(*models.OpenAIResponse)
	GeminiURLContext *models.GeminiURLContextMetadata
}

func selectChatStreamEventCallbacks(callbacks []chatStreamEventCallbacks) chatStreamEventCallbacks {
	if len(callbacks) == 0 {
		return chatStreamEventCallbacks{}
	}
	return callbacks[0]
}

func (callbacks chatStreamEventCallbacks) clientError(streamErr *chatStreamError) *chatStreamError {
	if !callbacks.SanitizeErrors {
		return streamErr
	}
	status := chatStreamErrorStatus(streamErr)
	message, errType, code := policyChatUpstreamErrorDetails(status)
	return &chatStreamError{StatusCode: status, Type: errType, Code: code, Message: message}
}

func addChatStreamChunkForToolCapture(aggregator *openAIResponseAggregator, chunk models.OpenAIStreamChunk) {
	if aggregator == nil {
		return
	}
	if len(chunk.Choices) == 0 {
		aggregator.addChunk(chunk)
		return
	}
	toolOnly := chunk
	toolOnly.Choices = append([]models.OpenAIStreamChoice(nil), chunk.Choices...)
	for i := range toolOnly.Choices {
		toolOnly.Choices[i].Delta.Content = nil
		toolOnly.Choices[i].Delta.Refusal = nil
		toolOnly.Choices[i].Delta.ReasoningContent = nil
		toolOnly.Choices[i].Delta.ReasoningText = nil
	}
	aggregator.addChunk(toolOnly)
}

func (callbacks chatStreamEventCallbacks) consume(stream *chatStreamEventStream, write func(models.OpenAIStreamChunk) error, carry func(carriedTurn) error) (*openAIResponseAggregator, error) {
	var aggregator *openAIResponseAggregator
	if callbacks.OnFinal != nil {
		aggregator = newOpenAIResponseAggregator()
	}
	err := consumeChatStreamEvents(stream, func(chunk models.OpenAIStreamChunk) error {
		if callbacks.OnCopilotUsage != nil && !rawJSONIsNullOrEmpty(chunk.CopilotUsage) {
			callbacks.OnCopilotUsage(chunk.CopilotUsage)
		}
		if callbacks.OnUsage != nil && chunk.Usage != nil {
			callbacks.OnUsage(chunk.Usage)
		}
		addChatStreamChunkForToolCapture(aggregator, chunk)
		return write(chunk)
	}, carry)
	return aggregator, err
}

func streamChatEventsToOpenAI(w http.ResponseWriter, stream *chatStreamEventStream, callbackOptions ...chatStreamEventCallbacks) error {
	setChatStreamSSEHeaders(w)
	callbacks := selectChatStreamEventCallbacks(callbackOptions)

	aggregator, err := callbacks.consume(stream, func(chunk models.OpenAIStreamChunk) error {
		if callbacks.DropUsage && chunk.Usage != nil && len(chunk.Choices) == 0 {
			if rawJSONIsNullOrEmpty(chunk.CopilotUsage) {
				return nil
			}
			chunk.Usage = nil
		}
		if err := writeChatStreamJSONFrame(w, "data: ", chunk); err != nil {
			return errors.Join(errChatStreamClientWriteFailed, err)
		}
		return nil
	}, nil)
	if err != nil {
		var streamErr *chatStreamError
		if errors.As(err, &streamErr) {
			if writeErr := writeOpenAIChatSSEError(w, callbacks.clientError(streamErr)); writeErr != nil {
				return errors.Join(streamErr, writeErr)
			}
		}
		return err
	}
	if aggregator != nil {
		callbacks.OnFinal(aggregator.buildResponse())
	}
	if _, err := io.WriteString(w, "data: [DONE]\n\n"); err != nil {
		return errors.Join(errChatStreamClientWriteFailed, err)
	}
	flushChatStreamWriter(w)
	return nil
}

func setChatStreamSSEHeaders(w http.ResponseWriter) {
	setSSEHeaders(w)
	w.Header().Del("Content-Length")
}

func writeChatStreamJSONFrame[T models.OpenAIStreamChunk | openAIChatStreamErrorEnvelope](w http.ResponseWriter, prefix string, data T) error {
	buf := bufPool.Get().(*bytes.Buffer)
	buf.Reset()
	defer bufPool.Put(buf)

	encoder := json.NewEncoder(buf)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(data); err != nil {
		return err
	}
	payload := bytes.TrimRight(buf.Bytes(), "\n")
	if _, err := fmt.Fprintf(w, "%s%s\n\n", prefix, payload); err != nil {
		return err
	}
	flushChatStreamWriter(w)
	return nil
}

func flushChatStreamWriter(w http.ResponseWriter) {
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
}

type openAIChatStreamErrorEnvelope struct {
	Error openAIChatStreamErrorBody `json:"error"`
}

type openAIChatStreamErrorBody struct {
	Type    string `json:"type"`
	Code    string `json:"code,omitempty"`
	Param   string `json:"param,omitempty"`
	Message string `json:"message"`
}

func writeOpenAIChatSSEError(w http.ResponseWriter, streamErr *chatStreamError) error {
	errorType := strings.TrimSpace(streamErr.Type)
	if errorType == "" {
		switch chatStreamErrorStatus(streamErr) {
		case http.StatusTooManyRequests:
			errorType = "rate_limit_error"
		case http.StatusServiceUnavailable:
			errorType = "overloaded_error"
		default:
			errorType = "api_error"
		}
	}
	return writeChatStreamJSONFrame(w, "event: error\ndata: ", openAIChatStreamErrorEnvelope{
		Error: openAIChatStreamErrorBody{
			Type:    errorType,
			Code:    strings.TrimSpace(streamErr.Code),
			Param:   strings.TrimSpace(streamErr.Param),
			Message: chatStreamErrorMessage(streamErr),
		},
	})
}

func aggregateChatStreamEvents(stream *chatStreamEventStream) (*models.OpenAIResponse, error) {
	return aggregateChatStreamEventsWithOptions(stream, openAIResponseBuildOptions{})
}

func aggregatePolicyChatStreamEvents(stream *chatStreamEventStream) (*models.OpenAIResponse, error) {
	return aggregateChatStreamEventsWithOptions(stream, openAIResponseBuildOptions{
		preserveInvalidToolArguments: true,
		rejectInvalidTextDeltas:      true,
		maxAccumulatedBytes:          maxLargeRequestBodySize,
	})
}

func aggregateChatStreamEventsWithOptions(stream *chatStreamEventStream, options openAIResponseBuildOptions) (*models.OpenAIResponse, error) {
	aggregator := newOpenAIResponseAggregatorWithOptions(options)
	if err := consumeChatStreamEvents(stream, aggregator.addChunkBounded, nil); err != nil {
		return nil, err
	}
	if options.rejectInvalidTextDeltas {
		if err := aggregator.policyTextDeltaError(); err != nil {
			return nil, err
		}
	}
	return aggregator.buildResponseWithOptions(options), nil
}

func streamChatEventsToAnthropic(
	w http.ResponseWriter,
	stream *chatStreamEventStream,
	model string,
	requestID string,
	callbackOptions ...chatStreamEventCallbacks,
) error {
	setChatStreamSSEHeaders(w)
	callbacks := selectChatStreamEventCallbacks(callbackOptions)
	state := newAnthropicStreamState(w, model, requestID)
	if !state.start() {
		stream.stop(errChatStreamClientWriteFailed)
		return errChatStreamClientWriteFailed
	}

	aggregator, err := callbacks.consume(stream, func(chunk models.OpenAIStreamChunk) error {
		if !state.consumeChunk(chunk) {
			return errChatStreamClientWriteFailed
		}
		return nil
	}, func(turn carriedTurn) error {
		if !state.emitCarriedReasoning(turn) {
			return errChatStreamClientWriteFailed
		}
		return nil
	})
	if err != nil {
		var streamErr *chatStreamError
		if errors.As(err, &streamErr) {
			clientErr := callbacks.clientError(streamErr)
			if !state.emitTypedError(mapAnthropicUpstreamStatus(chatStreamErrorStatus(clientErr)), chatStreamErrorMessage(clientErr)) {
				return errors.Join(streamErr, errChatStreamClientWriteFailed)
			}
		}
		return err
	}
	if !state.finish() {
		return errChatStreamClientWriteFailed
	}
	if aggregator != nil {
		callbacks.OnFinal(aggregator.buildResponse())
	}
	return nil
}

func streamChatEventsToGemini(w http.ResponseWriter, stream *chatStreamEventStream, callbackOptions ...chatStreamEventCallbacks) error {
	setChatStreamSSEHeaders(w)
	keepAlive := startGeminiSSEKeepAliveWithFailureCallback(w, geminiSSEKeepAliveInterval, func() { stream.stop(errChatStreamClientWriteFailed) })
	defer keepAlive.Close()
	callbacks := selectChatStreamEventCallbacks(callbackOptions)
	state := newGeminiStreamState(keepAlive)
	state.urlContext = callbacks.GeminiURLContext
	state.commitHeaders()

	writeResult := func(ok bool) error {
		if ok {
			return nil
		}
		if state.upstreamProtocolError != nil {
			return &chatStreamError{StatusCode: http.StatusBadGateway, Type: "api_error", Message: state.upstreamProtocolError.Error()}
		}
		return errChatStreamClientWriteFailed
	}
	aggregator, err := callbacks.consume(stream, func(chunk models.OpenAIStreamChunk) error {
		return writeResult(state.consumeChunk(chunk))
	}, nil)
	if err == nil {
		err = writeResult(state.finish())
	}
	if err != nil {
		var streamErr *chatStreamError
		if errors.As(err, &streamErr) && !state.writeError(chatStreamErrorStatus(streamErr), chatStreamErrorMessage(streamErr)) {
			return errors.Join(streamErr, errChatStreamClientWriteFailed)
		}
		return err
	}
	if aggregator != nil {
		callbacks.OnFinal(state.finalResponse(aggregator))
	}
	return nil
}
