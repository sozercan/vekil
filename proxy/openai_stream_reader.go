package proxy

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/sozercan/vekil/models"
)

const (
	openAIStreamScannerInitialBuffer = 64 * 1024
	openAIStreamScannerMaxBuffer     = 8 * 1024 * 1024
)

type sseDataAccumulator struct {
	eventType string
	dataLines []string
	maxBytes  int
	dataBytes int
	overflow  bool
}

func (a *sseDataAccumulator) consumeLine(line string, onData func(string, string) bool) bool {
	line = strings.TrimRight(line, "\r\n")
	if line == "" {
		return a.dispatch(onData)
	}
	if a.overflow {
		return true
	}
	if data, ok := parseSSELine(line); ok {
		if a.maxBytes > 0 {
			if len(line)+1 > a.maxBytes-a.dataBytes {
				clear(a.dataLines)
				a.dataLines = a.dataLines[:0]
				a.overflow = true
				return false
			}
			a.dataBytes += len(line) + 1
		}
		a.dataLines = append(a.dataLines, data)
		return true
	}
	if eventType, ok := parseSSEEventLine(line); ok {
		a.eventType = eventType
	}
	return true
}

func (a *sseDataAccumulator) dispatch(onData func(string, string) bool) bool {
	a.dataBytes = 0
	a.overflow = false
	if len(a.dataLines) == 0 {
		a.eventType = ""
		return true
	}
	data := a.dataLines[0]
	if len(a.dataLines) > 1 {
		data = strings.Join(a.dataLines, "\n")
	}
	eventType := a.eventType
	clear(a.dataLines)
	a.dataLines = a.dataLines[:0]
	a.eventType = ""
	if onData == nil {
		return true
	}
	return onData(eventType, data)
}

func parseSSEEventLine(line string) (string, bool) {
	if !strings.HasPrefix(line, "event:") {
		return "", false
	}
	eventType := strings.TrimPrefix(line, "event:")
	eventType = strings.TrimPrefix(eventType, " ")
	return strings.TrimSpace(eventType), true
}

var errOpenAISSELineTooLong = errors.New("SSE line exceeds maximum buffer")
var errOpenAISSEEventTooLong = errors.New("SSE event exceeds maximum buffer")

func readOpenAISSELine(reader *bufio.Reader) (string, error) {
	var line strings.Builder
	for {
		fragment, err := reader.ReadSlice('\n')
		if len(fragment) > 0 {
			if line.Len()+len(fragment) > openAIStreamScannerMaxBuffer {
				line.Write(fragment)
				return line.String(), errOpenAISSELineTooLong
			}
			line.Write(fragment)
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		if line.Len() > 0 {
			return line.String(), err
		}
		return "", err
	}
}

type openAIStreamError struct {
	Type    string
	Code    string
	Message string
	headers http.Header
}

func (e *openAIStreamError) httpStatus() int {
	if e == nil {
		return http.StatusBadGateway
	}
	if status, _, ok := classifyResponsesErrorCode(e.Code); ok {
		return status
	}
	switch strings.ToLower(strings.TrimSpace(e.Type)) {
	case "rate_limit_error", "rate_limit_exceeded":
		return http.StatusTooManyRequests
	case "overloaded_error":
		return http.StatusServiceUnavailable
	}
	return http.StatusBadGateway
}

func (e *openAIStreamError) Error() string {
	if e == nil {
		return ""
	}
	if e.Message != "" {
		return e.Message
	}
	if e.Code != "" {
		return e.Code
	}
	if e.Type != "" {
		return e.Type
	}
	return "upstream stream error"
}

type openAIStreamErrorText string

func (t *openAIStreamErrorText) UnmarshalJSON(raw []byte) error {
	switch {
	case raw[0] == '"':
		return json.Unmarshal(raw, (*string)(t))
	case raw[0] == '-' || raw[0] >= '0' && raw[0] <= '9':
		*t = openAIStreamErrorText(raw)
	}
	return nil
}

type openAIStreamErrorFields struct {
	Type    openAIStreamErrorText `json:"type"`
	Code    openAIStreamErrorText `json:"code"`
	Message openAIStreamErrorText `json:"message"`
}

func (f openAIStreamErrorFields) streamError() *openAIStreamError {
	return &openAIStreamError{
		Type:    strings.TrimSpace(string(f.Type)),
		Code:    strings.TrimSpace(string(f.Code)),
		Message: strings.TrimSpace(string(f.Message)),
	}
}

func decodeOpenAIStreamErrorValue(raw json.RawMessage) (*openAIStreamError, bool) {
	if len(raw) == 0 {
		return nil, false
	}
	var fields openAIStreamErrorFields
	switch raw[0] {
	case '{':
		if json.Unmarshal(raw, &fields) != nil {
			return nil, false
		}
	case '"':
		if json.Unmarshal(raw, &fields.Message) != nil || strings.TrimSpace(string(fields.Message)) == "" {
			return nil, false
		}
	default:
		return nil, false
	}
	return fields.streamError(), true
}

func shouldParseOpenAIStreamError(eventType, data string) bool {
	if strings.EqualFold(strings.TrimSpace(eventType), "error") {
		return true
	}
	data = strings.TrimLeft(data, " \t\r\n")
	if data == "" || data[0] != '{' {
		return false
	}
	return strings.Contains(data, `"error"`)
}

func parseOpenAIStreamError(eventType, data string) (*openAIStreamError, bool) {
	if !shouldParseOpenAIStreamError(eventType, data) {
		return nil, false
	}

	var envelope struct {
		Error json.RawMessage `json:"error"`
		openAIStreamErrorFields
	}
	if err := json.Unmarshal([]byte(data), &envelope); err == nil {
		if streamErr, ok := decodeOpenAIStreamErrorValue(envelope.Error); ok {
			return streamErr, true
		}
		if strings.EqualFold(strings.TrimSpace(eventType), "error") {
			return envelope.streamError(), true
		}
	}
	if strings.EqualFold(strings.TrimSpace(eventType), "error") {
		return &openAIStreamError{Message: sanitizeUpstreamErrorText(data)}, true
	}
	return nil, false
}

var errOpenAIStreamMalformedChunk = errors.New("upstream sent a malformed Chat stream chunk")

func decodeOpenAIStreamChunk(data string) (*models.OpenAIStreamChunk, error) {
	var wire struct {
		models.OpenAIStreamChunk
		Choices []*struct {
			Index        json.RawMessage      `json:"index"`
			Delta        models.OpenAIMessage `json:"delta"`
			FinishReason *string              `json:"finish_reason"`
		} `json:"choices"`
	}
	if len(data) == 0 || data[0] != '{' || json.Unmarshal([]byte(data), &wire) != nil {
		return nil, errOpenAIStreamMalformedChunk
	}
	chunk := &wire.OpenAIStreamChunk
	if wire.Choices == nil {
		return chunk, nil
	}
	chunk.Choices = make([]models.OpenAIStreamChoice, len(wire.Choices))
	for i, choice := range wire.Choices {
		if choice == nil {
			return nil, errOpenAIStreamMalformedChunk
		}
		var index int
		if len(choice.Index) != 0 || len(wire.Choices) != 1 {
			if !rawJSONNonNull(choice.Index) || json.Unmarshal(choice.Index, &index) != nil || index < 0 {
				return nil, errOpenAIStreamMalformedChunk
			}
		}
		delta := choice.Delta
		for _, text := range []json.RawMessage{delta.Content, delta.Refusal, delta.ReasoningContent, delta.ReasoningText} {
			if !rawJSONIsNullOrEmpty(text) && text[0] != '"' {
				return nil, errOpenAIStreamMalformedChunk
			}
		}
		chunk.Choices[i] = models.OpenAIStreamChoice{Index: index, Delta: delta, FinishReason: choice.FinishReason}
	}
	return chunk, nil
}

func consumeOpenAIStreamChunks(r io.Reader, onChunk func(models.OpenAIStreamChunk) bool) (bool, error) {
	reader := bufio.NewReaderSize(r, openAIStreamScannerInitialBuffer)

	sawDone := false
	var streamReadErr error
	var usage chatPassthroughUsage
	accumulator := sseDataAccumulator{maxBytes: openAIStreamScannerMaxBuffer}
	processData := func(eventType, data string) bool {
		data = strings.TrimSpace(data)
		if data == "[DONE]" {
			sawDone = true
			return false
		}
		if streamErr, ok := parseOpenAIStreamError(eventType, data); ok {
			streamReadErr = streamErr
			return false
		}

		if data == "" {
			return true
		}
		chunk, err := decodeOpenAIStreamChunk(data)
		if err != nil {
			streamReadErr = err
			return false
		}

		usage.accumulate(data, chunk)
		return onChunk == nil || onChunk(*chunk)
	}

	for {
		line, err := readOpenAISSELine(reader)
		if errors.Is(err, errOpenAISSELineTooLong) {
			return false, err
		}
		if len(line) > 0 {
			if !accumulator.consumeLine(line, processData) {
				if accumulator.overflow {
					return false, errOpenAISSEEventTooLong
				}
				return sawDone, streamReadErr
			}
		}
		if err == nil {
			continue
		}
		if err == io.EOF {
			break
		}
		return false, fmt.Errorf("reading SSE stream: %w", err)
	}

	if !accumulator.dispatch(processData) {
		return sawDone, streamReadErr
	}

	return sawDone, nil
}
