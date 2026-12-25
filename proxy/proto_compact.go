package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

var protoMu sync.Mutex
var protoSends int

func protoLog(v map[string]any) {
	protoMu.Lock()
	defer protoMu.Unlock()
	v["t"] = time.Now().Format(time.RFC3339Nano)
	b, _ := json.Marshal(v)
	f, err := os.OpenFile(os.Getenv("PROTO_LOG"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()
	_, _ = f.Write(append(b, '\n'))
}

func protoCountSend(req *http.Request) error {
	if req.Method != http.MethodPost || strings.HasSuffix(req.URL.Path, "/token") {
		return nil
	}
	max, _ := strconv.Atoi(os.Getenv("PROTO_MAX_SENDS"))
	protoMu.Lock()
	if protoSends >= max {
		protoMu.Unlock()
		return errors.New("prototype send cap reached")
	}
	protoSends++
	n := protoSends
	protoMu.Unlock()
	protoLog(map[string]any{"kind": "send", "n": n, "path": req.URL.Path})
	return nil
}

func protoShape() string {
	b, _ := os.ReadFile(os.Getenv("PROTO_SHAPE_FILE"))
	return strings.TrimSpace(string(b))
}

func protoLogResponse(shape string, reqBody, respBody []byte) {
	var r struct {
		Status string            `json:"status"`
		Usage  json.RawMessage   `json:"usage"`
		Output []json.RawMessage `json:"output"`
	}
	_ = json.Unmarshal(respBody, &r)
	types := []string{}
	for _, o := range r.Output {
		types = append(types, responsesInputItemType(o))
	}
	text, err := extractResponsesOutputText(respBody)
	e := ""
	if err != nil {
		e = err.Error()
	}
	protoLog(map[string]any{"kind": "compaction", "shape": shape, "bytes": len(reqBody), "status": r.Status, "usage": r.Usage, "types": types, "text": text, "err": e})
}

func (h *ProxyHandler) protoCompact(ctx context.Context, original map[string]json.RawMessage, extraHeaders http.Header, budget *compactBudget) (string, *http.Response, error) {
	fields, _ := normalizeCompactionRequestFields(original)
	for _, k := range []string{"tools", "parallel_tool_calls"} {
		if v, ok := original[k]; ok {
			fields[k] = v
		}
	}
	fields["tool_choice"] = json.RawMessage(`"none"`)
	h.setSyntheticResponsesStoreFalse(fields)
	input, err := compactInputAsRawMessages(fields["input"])
	if err != nil {
		return "", nil, err
	}
	msg, _ := json.Marshal(map[string]any{"type": "message", "role": "user", "content": []any{map[string]string{"type": "input_text", "text": compactPrompt}}})
	fields["input"], _ = json.Marshal(append(input, msg))
	body, _ := json.Marshal(fields)
	provider, _, _ := h.resolveProviderModel(extractResponsesRequestModel(body), providerEndpointResponses)
	body, _ = stripUnsupportedResponsesRequestFields(body, provider)
	resp, err := h.postResponsesCompactWithFallback(ctx, body, extraHeaders, budget)
	if err != nil {
		return "", nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return "", resp, nil
	}
	defer func() { _ = resp.Body.Close() }()
	respBody, _, err := readBodyWithCap(resp.Body, proxySummaryResponseBodySize)
	if err != nil {
		return "", nil, err
	}
	budget.addResponsesUsage(respBody)
	protoLogResponse("proposed", body, respBody)
	summary, err := extractResponsesOutputText(respBody)
	return summary, nil, err
}
