package proxy

import (
	"bytes"
	"compress/flate"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/sozercan/vekil/logger"
	"github.com/sozercan/vekil/models"
)

const reasoningCarrierPrefix = "vekil1."

const (
	reasoningCarrierMaxDecodedBytes = responsesChatReplayMaxGroupBytes + (1 << 20)
	reasoningCarrierRequestBudget   = 8 << 20
	carriedDigestBytes              = 16
)

const reasoningCarrierInboundBudget = 2 << 20

type carrierInbound struct {
	Carriers int
	Bytes    int
	Starved  bool
}

func (i carrierInbound) saturated() bool { return i.Bytes >= reasoningCarrierInboundBudget }

type carrierEmit struct {
	Inbound carrierInbound
	Log     *logger.Logger
}

type carriedCall struct {
	ProxyID                  string                              `json:"proxy_id"`
	UpstreamID               string                              `json:"upstream_id,omitempty"`
	Name                     string                              `json:"name"`
	ItemIndex                int                                 `json:"item_index"`
	VisibleArgumentDigest    string                              `json:"visible_argument_digest,omitempty"`
	OriginalArgumentDigest   string                              `json:"original_argument_digest,omitempty"`
	VisibleOptionalDefaults  responsesChatReplayOptionalDefaults `json:"visible_optional_defaults,omitempty"`
	OriginalOptionalDefaults responsesChatReplayOptionalDefaults `json:"original_optional_defaults,omitempty"`
}

type reasoningCarrierPayload struct {
	Items                    []json.RawMessage `json:"items"`
	Calls                    []carriedCall     `json:"calls,omitempty"`
	TextItemIndex            *int              `json:"text_item_index,omitempty"`
	RouteDigest              string            `json:"route_digest,omitempty"`
	RouteTag                 string            `json:"route_tag,omitempty"`
	ProjectionDigest         string            `json:"projection_digest,omitempty"`
	OriginalProjectionDigest string            `json:"original_projection_digest,omitempty"`
}

type carriedTurn struct {
	Items              []json.RawMessage
	Calls              []carriedCall
	TextItemIndex      *int
	Route              responsesChatReplayRoute
	Projection         string
	OriginalProjection string
	Emit               *carrierEmit
}

func (t carriedTurn) present() bool { return len(t.Items) > 0 || len(t.Calls) > 0 }

type carriedReplay struct {
	turn                     int
	Items                    []json.RawMessage
	Calls                    map[string]carriedCall
	TextItemIndex            *int
	RouteDigest              string
	RouteTagValid            bool
	ProjectionDigest         string
	OriginalProjectionDigest string
}

func (r carriedReplay) present() bool { return len(r.Items) > 0 || len(r.Calls) > 0 }

func carriedRouteDigest(route responsesChatReplayRoute) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{
		route.ProviderID, route.PublicModel, route.UpstreamModel, route.RouteID, route.PolicyTier,
	}, "\x00")))
	return hex.EncodeToString(sum[:8])
}

var reasoningCarrierKey = sync.OnceValue(func() []byte {
	key := make([]byte, sha256.Size)
	if _, err := rand.Read(key); err != nil {
		return nil
	}
	return key
})

func reasoningCarrierRouteTag(payload reasoningCarrierPayload) string {
	key := reasoningCarrierKey()
	if key == nil || payload.RouteDigest == "" {
		return ""
	}
	payload.RouteTag = ""
	authenticated, err := json.Marshal(payload)
	if err != nil {
		return ""
	}
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write(authenticated)
	return hex.EncodeToString(mac.Sum(nil)[:16])
}

func reasoningCarrierRouteTagValid(payload reasoningCarrierPayload) bool {
	expected := reasoningCarrierRouteTag(payload)
	return expected != "" && hmac.Equal([]byte(expected), []byte(payload.RouteTag))
}

func routeSelectingCarriers(carried map[string]carriedReplay) map[string]carriedReplay {
	selecting := make(map[string]carriedReplay, len(carried))
	for id, replay := range carried {
		if replay.RouteTagValid {
			selecting[id] = replay
		}
	}
	if len(selecting) == 0 {
		return nil
	}
	return selecting
}

func carriedProjectionDigest(content []byte, calls []responsesChatReplayProjectedCall) string {
	argumentDigests := make([][sha256.Size]byte, len(calls))
	for i, call := range calls {
		canonical, err := canonicalReplayArguments(call.Arguments)
		if err != nil {
			canonical = []byte(call.Arguments)
		}
		argumentDigests[i] = sha256.Sum256(canonical)
	}
	return carriedProjectionDigestWithArguments(content, calls, argumentDigests)
}

func carriedProjectionDigestWithArguments(content []byte, calls []responsesChatReplayProjectedCall, argumentDigests [][sha256.Size]byte) string {
	if len(calls) != len(argumentDigests) {
		return ""
	}
	sum := sha256.New()
	sum.Write(content)
	for i, call := range calls {
		sum.Write([]byte{0})
		sum.Write([]byte(call.ID))
		sum.Write([]byte{0})
		sum.Write([]byte(call.Name))
		sum.Write([]byte{0})
		sum.Write(argumentDigests[i][:])
	}
	return hex.EncodeToString(sum.Sum(nil)[:carriedDigestBytes])
}

func carriedDigest(value string) string {
	if len(value) != hex.EncodedLen(carriedDigestBytes) {
		return ""
	}
	if _, err := hex.DecodeString(value); err != nil {
		return ""
	}
	return value
}

func carriedTurnFromPublished(route responsesChatReplayRoute, outputItems []json.RawMessage, published responsesChatReplayPublished, emit carrierEmit) carriedTurn {
	calls := make([]carriedCall, len(published.Calls))
	for i, call := range published.Calls {
		calls[i] = carriedCall{
			ProxyID:                  call.ProxyCallID,
			Name:                     call.Name,
			ItemIndex:                call.OutputItemIndex,
			VisibleArgumentDigest:    hex.EncodeToString(call.visibleArgumentHash[:]),
			OriginalArgumentDigest:   hex.EncodeToString(call.originalArgumentHash[:]),
			VisibleOptionalDefaults:  cloneReplayOptionalDefaults(call.visibleOptionalDefaults),
			OriginalOptionalDefaults: cloneReplayOptionalDefaults(call.originalOptionalDefaults),
		}
	}
	turn := carriedTurn{
		Items:              outputItems,
		Calls:              calls,
		TextItemIndex:      carriedMessageItemIndex(outputItems),
		Route:              route,
		Projection:         carriedProjectionDigest(published.Projection.Content, published.Projection.Calls),
		OriginalProjection: carriedProjectionDigest(published.OriginalProjection.Content, published.OriginalProjection.Calls),
		Emit:               &emit,
	}
	return turn
}

func logCarrierSuppressed(emit carrierEmit, route responsesChatReplayRoute, dropped []json.RawMessage, calls, candidateBytes int) {
	if emit.Log == nil {
		return
	}
	items, itemBytes := 0, 0
	for _, item := range dropped {
		if itemType, _ := carriedItemHeader(item); itemType == "reasoning" {
			items++
			itemBytes += len(item)
		}
	}
	emit.Log.Debug("reasoning carrier omitted; the client's replay reached its byte budget",
		logger.F("model", route.PublicModel),
		logger.F("inbound_carriers", emit.Inbound.Carriers),
		logger.F("inbound_carrier_bytes", emit.Inbound.Bytes),
		logger.F("budget_bytes", reasoningCarrierInboundBudget),
		logger.F("dropped_reasoning_items", items),
		logger.F("dropped_reasoning_bytes", itemBytes),
		logger.F("dropped_calls", calls),
		logger.F("candidate_carrier_bytes", candidateBytes),
	)
}

func clientSafeCarrierItems(items []json.RawMessage) []json.RawMessage {
	if len(items) == 0 {
		return nil
	}
	safe := make([]json.RawMessage, len(items))
	for i, item := range items {
		var fields struct {
			Type             string `json:"type"`
			ID               string `json:"id"`
			EncryptedContent string `json:"encrypted_content"`
			Role             string `json:"role"`
		}
		if json.Unmarshal(item, &fields) != nil {
			safe[i] = json.RawMessage(`{}`)
			continue
		}
		var narrowed []byte
		var err error
		switch strings.TrimSpace(fields.Type) {
		case "reasoning":
			narrowed, err = json.Marshal(struct {
				Type             string `json:"type"`
				ID               string `json:"id,omitempty"`
				EncryptedContent string `json:"encrypted_content,omitempty"`
			}{Type: "reasoning", ID: fields.ID, EncryptedContent: fields.EncryptedContent})
		case "message":
			text, refusal, parseErr := responsesChatMessageContent(item)
			if parseErr != nil || refusal != "" {
				safe[i] = json.RawMessage(`{}`)
				continue
			}
			narrowed, err = json.Marshal(struct {
				Type      string `json:"type"`
				Role      string `json:"role"`
				TextBytes int    `json:"text_bytes"`
			}{Type: "message", Role: fields.Role, TextBytes: len(text)})
		case "function_call":
			narrowed, err = json.Marshal(struct {
				Type string `json:"type"`
			}{Type: "function_call"})
		default:
			safe[i] = json.RawMessage(`{}`)
			continue
		}
		if err != nil {
			safe[i] = json.RawMessage(`{}`)
			continue
		}
		safe[i] = narrowed
	}
	return safe
}

func clientSafeCarrierCalls(calls []carriedCall) []carriedCall {
	if len(calls) == 0 {
		return nil
	}
	safe := make([]carriedCall, len(calls))
	copy(safe, calls)
	for i := range safe {
		safe[i].UpstreamID = ""
	}
	return safe
}

type reasoningCarrierWirePayload struct {
	Items                    json.RawMessage `json:"items"`
	Calls                    json.RawMessage `json:"calls"`
	TextItemIndex            *int            `json:"text_item_index"`
	RouteDigest              string          `json:"route_digest"`
	RouteTag                 string          `json:"route_tag"`
	ProjectionDigest         string          `json:"projection_digest"`
	OriginalProjectionDigest string          `json:"original_projection_digest"`
}

func decodeBoundedCarrierArray[T any](raw json.RawMessage, maximum int) ([]T, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, true
	}
	decoder := json.NewDecoder(bytes.NewReader(trimmed))
	token, err := decoder.Token()
	if err != nil || token != json.Delim('[') {
		return nil, false
	}
	values := make([]T, 0, min(maximum, 16))
	for decoder.More() {
		if len(values) >= maximum {
			return nil, false
		}
		var value T
		if decoder.Decode(&value) != nil {
			return nil, false
		}
		values = append(values, value)
	}
	if token, err = decoder.Token(); err != nil || token != json.Delim(']') {
		return nil, false
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return nil, false
	}
	return values, true
}

func decodeReasoningCarrierPayload(payload []byte) (reasoningCarrierPayload, bool) {
	var wire reasoningCarrierWirePayload
	if json.Unmarshal(payload, &wire) != nil {
		return reasoningCarrierPayload{}, false
	}
	items, ok := decodeBoundedCarrierArray[json.RawMessage](wire.Items, responsesChatReplayMaxItems)
	if !ok {
		return reasoningCarrierPayload{}, false
	}
	calls, ok := decodeBoundedCarrierArray[carriedCall](wire.Calls, responsesChatReplayMaxCalls)
	if !ok {
		return reasoningCarrierPayload{}, false
	}
	return reasoningCarrierPayload{
		Items:                    items,
		Calls:                    calls,
		TextItemIndex:            wire.TextItemIndex,
		RouteDigest:              wire.RouteDigest,
		RouteTag:                 wire.RouteTag,
		ProjectionDigest:         wire.ProjectionDigest,
		OriginalProjectionDigest: wire.OriginalProjectionDigest,
	}, true
}

func encodeReasoningCarrier(turn carriedTurn) (string, error) {
	if !turn.present() {
		return "", nil
	}
	if turn.Emit != nil && turn.Emit.Inbound.saturated() {
		logCarrierSuppressed(*turn.Emit, turn.Route, turn.Items, len(turn.Calls), 0)
		return "", nil
	}
	digest := carriedRouteDigest(turn.Route)
	carrierPayload := reasoningCarrierPayload{
		Items:                    clientSafeCarrierItems(turn.Items),
		Calls:                    clientSafeCarrierCalls(turn.Calls),
		TextItemIndex:            turn.TextItemIndex,
		RouteDigest:              digest,
		ProjectionDigest:         turn.Projection,
		OriginalProjectionDigest: turn.OriginalProjection,
	}
	carrierPayload.RouteTag = reasoningCarrierRouteTag(carrierPayload)
	payload, err := json.Marshal(carrierPayload)
	if err != nil {
		return "", err
	}
	if len(payload) > reasoningCarrierMaxDecodedBytes {
		if turn.Emit != nil {
			logCarrierSuppressed(*turn.Emit, turn.Route, turn.Items, len(turn.Calls), len(payload))
		}
		return "", nil
	}
	var compressed bytes.Buffer
	writer, err := flate.NewWriter(&compressed, flate.BestCompression)
	if err != nil {
		return "", err
	}
	if _, err := writer.Write(payload); err != nil {
		_ = writer.Close()
		return "", err
	}
	if err := writer.Close(); err != nil {
		return "", err
	}
	signature := reasoningCarrierPrefix + base64.RawURLEncoding.EncodeToString(compressed.Bytes())
	if turn.Emit != nil && len(signature) > reasoningCarrierInboundBudget-turn.Emit.Inbound.Bytes {
		logCarrierSuppressed(*turn.Emit, turn.Route, turn.Items, len(turn.Calls), len(signature))
		return "", nil
	}
	return signature, nil
}

func decodeReasoningCarrier(signature string, budget *int) (carriedReplay, bool) {
	if !strings.HasPrefix(signature, reasoningCarrierPrefix) {
		return carriedReplay{}, false
	}
	compressed, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(signature, reasoningCarrierPrefix))
	if err != nil || len(compressed) == 0 {
		return carriedReplay{}, false
	}
	limit := reasoningCarrierMaxDecodedBytes
	if budget != nil {
		if *budget <= 0 {
			return carriedReplay{}, false
		}
		limit = min(limit, *budget)
	}
	reader := flate.NewReader(bytes.NewReader(compressed))
	defer func() { _ = reader.Close() }()
	payload, err := io.ReadAll(io.LimitReader(reader, int64(limit)+1))
	if budget != nil {
		*budget -= len(payload)
	}
	if err != nil || len(payload) > limit {
		return carriedReplay{}, false
	}
	decoded, ok := decodeReasoningCarrierPayload(payload)
	if !ok || (len(decoded.Items) == 0 && len(decoded.Calls) == 0) {
		return carriedReplay{}, false
	}
	replay := carriedReplay{
		Items:                    decoded.Items,
		Calls:                    make(map[string]carriedCall, len(decoded.Calls)),
		TextItemIndex:            decoded.TextItemIndex,
		RouteDigest:              decoded.RouteDigest,
		RouteTagValid:            reasoningCarrierRouteTagValid(decoded),
		ProjectionDigest:         carriedDigest(decoded.ProjectionDigest),
		OriginalProjectionDigest: carriedDigest(decoded.OriginalProjectionDigest),
	}
	for _, call := range decoded.Calls {
		replay.Calls[call.ProxyID] = call
	}
	return replay, true
}

func reasoningCarrierBlock(turn carriedTurn) (*models.ContentBlock, error) {
	signature, err := encodeReasoningCarrier(turn)
	if err != nil || signature == "" {
		return nil, err
	}
	return &models.ContentBlock{Type: "thinking", Thinking: stringPtr(""), Signature: signature}, nil
}

func extractCarriedReasoning(messages []models.AnthropicMessage) (carried map[string]carriedReplay, inbound carrierInbound) {
	carried = make(map[string]carriedReplay)
	blocksByMessage := make(map[int][]models.ContentBlock, len(messages))
	order := make([]int, 0, len(messages))
	for index, msg := range messages {
		if msg.Role != "assistant" {
			continue
		}
		var blocks []models.ContentBlock
		if json.Unmarshal(msg.Content, &blocks) != nil {
			continue
		}
		blocksByMessage[index] = blocks
		order = append(order, index)
	}

	decoded := make(map[int]carriedReplay, len(order))
	budget := reasoningCarrierRequestBudget
	for i := len(order) - 1; i >= 0; i-- {
		index := order[i]
		spent := false
		for _, block := range blocksByMessage[index] {
			if block.Type != "thinking" && block.Type != "redacted_thinking" {
				continue
			}
			if !strings.HasPrefix(block.Signature, reasoningCarrierPrefix) {
				continue
			}
			inbound.Carriers++
			inbound.Bytes += len(block.Signature)
			if spent {
				continue
			}
			spent = true
			if budget <= 0 {
				inbound.Starved = true
				continue
			}
			if replay, ok := decodeReasoningCarrier(block.Signature, &budget); ok {
				decoded[index] = replay
			} else if budget <= 0 {
				inbound.Starved = true
			}
		}
	}

	for _, index := range order {
		replay, ok := decoded[index]
		if !ok || !replay.present() {
			continue
		}
		replay.turn = index
		var toolUseIDs []string
		for _, block := range blocksByMessage[index] {
			if block.Type == "tool_use" && block.ID != "" {
				toolUseIDs = append(toolUseIDs, block.ID)
			}
		}
		for id := range replay.Calls {
			if _, taken := carried[id]; !taken {
				carried[id] = replay
			}
		}
		for _, id := range toolUseIDs {
			carried[id] = replay
		}
	}
	if len(carried) == 0 {
		return nil, inbound
	}
	return carried, inbound
}

func carriedTurnCount(carried map[string]carriedReplay) int {
	turns := make(map[int]struct{}, len(carried))
	for _, replay := range carried {
		turns[replay.turn] = struct{}{}
	}
	return len(turns)
}

func carriedReplayForCalls(carried map[string]carriedReplay, projected []responsesChatReplayProjectedCall) (carriedReplay, bool) {
	if len(carried) == 0 || len(projected) == 0 {
		return carriedReplay{}, false
	}
	var replay carriedReplay
	for i, call := range projected {
		found, ok := carried[call.ID]
		if !ok || !found.present() {
			return carriedReplay{}, false
		}
		if i == 0 {
			replay = found
			continue
		}
		if len(replay.Items) != len(found.Items) {
			return carriedReplay{}, false
		}
		for j := range replay.Items {
			if string(replay.Items[j]) != string(found.Items[j]) {
				return carriedReplay{}, false
			}
		}
		if !sameCarriedItemIndex(replay.TextItemIndex, found.TextItemIndex) {
			return carriedReplay{}, false
		}
	}
	return replay, true
}

func carriedItemsWellShaped(items []json.RawMessage) bool {
	messages := 0
	messageWithoutLength := false
	messageBytes := 0
	for _, item := range items {
		var header struct {
			Type      string `json:"type"`
			Role      string `json:"role"`
			CallID    string `json:"call_id"`
			Name      string `json:"name"`
			TextBytes *int   `json:"text_bytes"`
		}
		if json.Unmarshal(item, &header) != nil {
			return false
		}
		switch strings.TrimSpace(header.Type) {
		case "reasoning":
		case "message":
			messages++
			if strings.TrimSpace(header.Role) != "assistant" {
				return false
			}
			if header.TextBytes == nil {
				messageWithoutLength = true
				continue
			}
			if *header.TextBytes < 0 || *header.TextBytes > reasoningCarrierMaxDecodedBytes-messageBytes {
				return false
			}
			messageBytes += *header.TextBytes
		case "function_call":
		default:
			return false
		}
	}
	return messages <= 1 || !messageWithoutLength
}

func carriedMessageSegments(items []json.RawMessage, assistantText string) (map[int]string, bool) {
	type messageSlot struct {
		index int
		bytes *int
	}
	var slots []messageSlot
	for index, item := range items {
		var header struct {
			Type      string `json:"type"`
			TextBytes *int   `json:"text_bytes"`
		}
		if json.Unmarshal(item, &header) != nil {
			return nil, false
		}
		if strings.TrimSpace(header.Type) == "message" {
			slots = append(slots, messageSlot{index: index, bytes: header.TextBytes})
		}
	}
	if len(slots) == 0 {
		return nil, true
	}
	if len(slots) == 1 && slots[0].bytes == nil {
		return map[int]string{slots[0].index: assistantText}, true
	}

	segments := make(map[int]string, len(slots))
	offset := 0
	for _, slot := range slots {
		if slot.bytes == nil || *slot.bytes < 0 || *slot.bytes > len(assistantText)-offset {
			return nil, false
		}
		end := offset + *slot.bytes
		segment := assistantText[offset:end]
		if !utf8.ValidString(segment) {
			return nil, false
		}
		segments[slot.index] = segment
		offset = end
	}
	if offset != len(assistantText) {
		return nil, false
	}
	return segments, true
}

func carriedArgumentDigest(value string) ([sha256.Size]byte, bool) {
	var digest [sha256.Size]byte
	if len(value) != hex.EncodedLen(len(digest)) {
		return digest, false
	}
	decoded, err := hex.DecodeString(value)
	if err != nil || len(decoded) != len(digest) {
		return digest, false
	}
	copy(digest[:], decoded)
	return digest, true
}

func carriedArgumentsMatch(arguments, digestValue string, defaults responsesChatReplayOptionalDefaults) ([sha256.Size]byte, bool) {
	want, ok := carriedArgumentDigest(digestValue)
	if !ok {
		return want, false
	}
	canonical, err := canonicalReplayArguments(arguments)
	if err != nil {
		return want, false
	}
	if sha256.Sum256(canonical) == want {
		return want, true
	}
	normalized, changed, err := canonicalReplayArgumentsWithoutOptionalDefaults(arguments, defaults)
	return want, err == nil && changed && sha256.Sum256(normalized) == want
}

func carriedProjectionMatches(replay carriedReplay, content []byte, projected []responsesChatReplayProjectedCall) bool {
	direct := carriedProjectionDigest(content, projected)
	if direct != "" && (direct == replay.ProjectionDigest || direct == replay.OriginalProjectionDigest) {
		return true
	}

	visible := make([][sha256.Size]byte, len(projected))
	original := make([][sha256.Size]byte, len(projected))
	visibleOK, originalOK := true, replay.OriginalProjectionDigest != ""
	for i, projectedCall := range projected {
		call, ok := replay.Calls[projectedCall.ID]
		if !ok || call.Name != strings.TrimSpace(projectedCall.Name) {
			return false
		}
		if visibleOK {
			visible[i], visibleOK = carriedArgumentsMatch(projectedCall.Arguments, call.VisibleArgumentDigest, call.VisibleOptionalDefaults)
		}
		if originalOK {
			original[i], originalOK = carriedArgumentsMatch(projectedCall.Arguments, call.OriginalArgumentDigest, call.OriginalOptionalDefaults)
		}
	}
	if visibleOK && carriedProjectionDigestWithArguments(content, projected, visible) == replay.ProjectionDigest {
		return true
	}
	return originalOK && carriedProjectionDigestWithArguments(content, projected, original) == replay.OriginalProjectionDigest
}

func carriedRestoredCalls(carried map[string]carriedReplay, projected []responsesChatReplayProjectedCall, route responsesChatReplayRoute, projectionContent json.RawMessage) (responsesChatRestoredCalls, string) {
	canonicalContent, err := canonicalReplayJSONValue(projectionContent)
	if err != nil {
		return responsesChatRestoredCalls{}, "projection"
	}
	replay, ok := carriedReplayForCalls(carried, projected)
	switch {
	case !ok:
		return responsesChatRestoredCalls{}, "absent"
	case replay.RouteDigest != carriedRouteDigest(route):
		return responsesChatRestoredCalls{}, "route"
	case !carriedProjectionMatches(replay, canonicalContent, projected):
		return responsesChatRestoredCalls{}, "projection"
	case !carriedItemsWellShaped(replay.Items):
		return responsesChatRestoredCalls{}, "shape"
	}
	var assistantText string
	if json.Unmarshal(canonicalContent, &assistantText) != nil {
		return responsesChatRestoredCalls{}, "projection"
	}
	if _, ok := carriedMessageSegments(replay.Items, assistantText); !ok {
		return responsesChatRestoredCalls{}, "projection"
	}
	calls := make([]responsesChatReplayResolvedCall, len(projected))
	boundCallItems := make(map[int]struct{}, len(projected))
	lastItemIndex := -1
	for i, projectedCall := range projected {
		call, known := replay.Calls[projectedCall.ID]
		if !known || call.Name != strings.TrimSpace(projectedCall.Name) || call.ItemIndex <= lastItemIndex {
			return responsesChatRestoredCalls{}, "binding"
		}
		if call.ItemIndex >= len(replay.Items) {
			return responsesChatRestoredCalls{}, "binding"
		}
		itemType, _ := carriedItemHeader(replay.Items[call.ItemIndex])
		if itemType != "function_call" {
			return responsesChatRestoredCalls{}, "binding"
		}
		if _, duplicate := boundCallItems[call.ItemIndex]; duplicate {
			return responsesChatRestoredCalls{}, "binding"
		}
		boundCallItems[call.ItemIndex] = struct{}{}
		lastItemIndex = call.ItemIndex
		upstreamCallID := projectedCall.ID
		if selfDescribed, ok := responsesChatReplayUpstreamCallID(projectedCall.ID); ok {
			upstreamCallID = selfDescribed
		}
		calls[i] = responsesChatReplayResolvedCall{
			ProxyCallID:     projectedCall.ID,
			UpstreamCallID:  upstreamCallID,
			Name:            call.Name,
			OutputItemIndex: call.ItemIndex,
			OutputItem:      replay.Items[call.ItemIndex],
		}
	}
	for index, item := range replay.Items {
		if itemType, _ := carriedItemHeader(item); itemType == "function_call" {
			if _, bound := boundCallItems[index]; !bound {
				return responsesChatRestoredCalls{}, "binding"
			}
		}
	}
	digest := sha256.New()
	for _, item := range replay.Items {
		digest.Write(item)
	}
	return responsesChatRestoredCalls{
		Key:           "carrier:" + replay.ProjectionDigest + ":" + hex.EncodeToString(digest.Sum(nil)),
		OutputItems:   replay.Items,
		Calls:         calls,
		TextItemIndex: replay.TextItemIndex,
		Rebuild:       true,
	}, ""
}

func sameCarriedItemIndex(left, right *int) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

func carriedMessageItemIndex(items []json.RawMessage) *int {
	for index, item := range items {
		if itemType, _ := carriedItemHeader(item); itemType == "message" {
			return intVal(index)
		}
	}
	return nil
}

func carriedItemHeader(item json.RawMessage) (itemType, callID string) {
	var header struct {
		Type   string `json:"type"`
		CallID string `json:"call_id"`
	}
	if json.Unmarshal(item, &header) != nil {
		return "", ""
	}
	return strings.TrimSpace(header.Type), strings.TrimSpace(header.CallID)
}

func reconstructCarriedRestore(restored responsesChatRestoredCalls, projected []responsesChatReplayProjectedCall, assistantText string) responsesChatRestoredCalls {
	visible := make(map[string]responsesChatReplayProjectedCall, len(projected))
	for _, call := range projected {
		visible[call.ID] = call
	}
	callByItemIndex := make(map[int]int, len(restored.Calls))
	for i, call := range restored.Calls {
		callByItemIndex[call.OutputItemIndex] = i
	}
	items := make([]json.RawMessage, 0, len(restored.OutputItems))
	calls := make([]responsesChatReplayResolvedCall, len(restored.Calls))
	copy(calls, restored.Calls)
	rebuild := func(i int) {
		call := visible[calls[i].ProxyCallID]
		calls[i].OutputItem = responsesFunctionCallItem(calls[i].UpstreamCallID, call.Name, call.Arguments)
		calls[i].OutputItemIndex = len(items)
		items = append(items, calls[i].OutputItem)
	}
	if len(restored.OutputItems) == 0 {
		if assistantText != "" {
			items = appendAssistantHistoryMessage(items, assistantText)
		}
		for i := range calls {
			rebuild(i)
		}
		restored.OutputItems = items
		restored.Calls = calls
		return restored
	}
	messageSegments, _ := carriedMessageSegments(restored.OutputItems, assistantText)
	textSlot := -1
	if len(messageSegments) == 0 {
		textSlot = carriedTextSlot(restored.OutputItems, callByItemIndex)
	}
	for index, item := range restored.OutputItems {
		if segment, ok := messageSegments[index]; ok {
			items = appendAssistantHistoryMessage(items, segment)
		} else if index == textSlot && assistantText != "" {
			items = appendAssistantHistoryMessage(items, assistantText)
		}
		if i, ok := callByItemIndex[index]; ok {
			rebuild(i)
			continue
		}
		if itemType, _ := carriedItemHeader(item); itemType == "reasoning" {
			if reasoning := carriedReasoningCiphertext(item); reasoning != nil {
				items = append(items, reasoning)
			}
		}
	}
	restored.OutputItems = items
	restored.Calls = calls
	return restored
}

func carriedTextSlot(items []json.RawMessage, callByItemIndex map[int]int) int {
	firstCall := -1
	for index, item := range items {
		if itemType, _ := carriedItemHeader(item); itemType == "message" {
			return index
		}
		if _, isCall := callByItemIndex[index]; isCall && firstCall < 0 {
			firstCall = index
		}
	}
	return firstCall
}

func carriedReasoningCiphertext(item json.RawMessage) json.RawMessage {
	var fields map[string]json.RawMessage
	if json.Unmarshal(item, &fields) != nil || rawJSONString(fields["encrypted_content"]) == "" {
		return nil
	}
	narrowed := map[string]json.RawMessage{
		"type":              json.RawMessage(`"reasoning"`),
		"encrypted_content": fields["encrypted_content"],
		"summary":           json.RawMessage(`[]`),
		"content":           json.RawMessage(`[]`),
	}
	if id, ok := fields["id"]; ok {
		narrowed["id"] = id
	}
	rebuilt, err := json.Marshal(narrowed)
	if err != nil {
		return nil
	}
	return rebuilt
}

func prependCarriedReasoning(resp *models.AnthropicResponse, turn carriedTurn) *models.AnthropicResponse {
	if resp == nil || !turn.present() {
		return resp
	}
	carrier, err := reasoningCarrierBlock(turn)
	if err != nil || carrier == nil {
		return resp
	}
	resp.Content = append([]models.ContentBlock{*carrier}, resp.Content...)
	return resp
}

func stripVekilCarrierBlocks(body []byte) ([]byte, int) {
	if !bytes.Contains(body, []byte(reasoningCarrierPrefix)) && !bytes.Contains(body, []byte(`\u`)) {
		return body, 0
	}
	root, ok := decodeOrderedRawJSONObject(body)
	if !ok {
		return body, 0
	}
	stripped := 0
	for i := range root {
		if !strings.EqualFold(root[i].name, "messages") {
			continue
		}
		rewritten, removed, ok := stripVekilCarrierMessages(root[i].value)
		if !ok || removed == 0 {
			continue
		}
		root[i].value = rewritten
		stripped += removed
	}
	if stripped == 0 {
		return body, 0
	}
	rewritten, ok := encodeOrderedRawJSONObject(root)
	if !ok {
		return body, 0
	}
	return rewritten, stripped
}

type orderedRawJSONMember struct {
	name  string
	value json.RawMessage
}

func decodeOrderedRawJSONObject(raw []byte) ([]orderedRawJSONMember, bool) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	start, err := decoder.Token()
	if err != nil || start != json.Delim('{') {
		return nil, false
	}
	members := make([]orderedRawJSONMember, 0)
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			return nil, false
		}
		name, ok := key.(string)
		if !ok {
			return nil, false
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, false
		}
		members = append(members, orderedRawJSONMember{name: name, value: value})
	}
	end, err := decoder.Token()
	if err != nil || end != json.Delim('}') {
		return nil, false
	}
	var trailing json.RawMessage
	if err := decoder.Decode(&trailing); err != io.EOF {
		return nil, false
	}
	return members, true
}

func encodeOrderedRawJSONObject(members []orderedRawJSONMember) ([]byte, bool) {
	var rebuilt bytes.Buffer
	rebuilt.WriteByte('{')
	for i := range members {
		if i > 0 {
			rebuilt.WriteByte(',')
		}
		name, err := json.Marshal(members[i].name)
		if err != nil || !json.Valid(members[i].value) {
			return nil, false
		}
		rebuilt.Write(name)
		rebuilt.WriteByte(':')
		rebuilt.Write(members[i].value)
	}
	rebuilt.WriteByte('}')
	return rebuilt.Bytes(), true
}

func stripVekilCarrierMessages(raw json.RawMessage) (json.RawMessage, int, bool) {
	var messages []json.RawMessage
	if err := json.Unmarshal(raw, &messages); err != nil {
		return raw, 0, false
	}
	stripped := 0
	kept := make([]json.RawMessage, 0, len(messages))
	for _, message := range messages {
		rewritten, removed, keep := stripVekilCarrierMessage(message)
		stripped += removed
		if keep {
			kept = append(kept, rewritten)
		}
	}
	if stripped == 0 {
		return raw, 0, true
	}
	rewritten, err := json.Marshal(kept)
	if err != nil {
		return raw, 0, false
	}
	return rewritten, stripped, true
}

func stripVekilCarrierMessage(raw json.RawMessage) (json.RawMessage, int, bool) {
	members, ok := decodeOrderedRawJSONObject(raw)
	if !ok || !orderedRawJSONMessageHasAssistantRole(members) {
		return raw, 0, true
	}

	stripped := 0
	remainingMembers := make([]orderedRawJSONMember, 0, len(members))
	for i := range members {
		member := members[i]
		if !strings.EqualFold(member.name, "content") {
			remainingMembers = append(remainingMembers, member)
			continue
		}
		var blocks []json.RawMessage
		if err := json.Unmarshal(member.value, &blocks); err != nil {
			remainingMembers = append(remainingMembers, member)
			continue
		}
		remainingBlocks := make([]json.RawMessage, 0, len(blocks))
		for _, block := range blocks {
			if isVekilCarrierBlock(block) {
				stripped++
				continue
			}
			remainingBlocks = append(remainingBlocks, block)
		}
		if len(remainingBlocks) == len(blocks) {
			remainingMembers = append(remainingMembers, member)
			continue
		}
		if len(remainingBlocks) == 0 {
			continue
		}
		rewritten, err := json.Marshal(remainingBlocks)
		if err != nil {
			return raw, 0, true
		}
		member.value = rewritten
		remainingMembers = append(remainingMembers, member)
	}
	if stripped == 0 {
		return raw, 0, true
	}
	for i := range remainingMembers {
		if strings.EqualFold(remainingMembers[i].name, "content") {
			rewritten, ok := encodeOrderedRawJSONObject(remainingMembers)
			if !ok {
				return raw, 0, true
			}
			return rewritten, stripped, true
		}
	}
	return nil, stripped, false
}

func orderedRawJSONMessageHasAssistantRole(members []orderedRawJSONMember) bool {
	for i := range members {
		if !strings.EqualFold(members[i].name, "role") {
			continue
		}
		var role string
		if json.Unmarshal(members[i].value, &role) == nil && role == "assistant" {
			return true
		}
	}
	return false
}

func isVekilCarrierBlock(raw json.RawMessage) bool {
	members, ok := decodeOrderedRawJSONObject(raw)
	if !ok {
		return false
	}
	thinking := false
	carrier := false
	for i := range members {
		switch {
		case strings.EqualFold(members[i].name, "type"):
			var blockType string
			if json.Unmarshal(members[i].value, &blockType) == nil &&
				(blockType == "thinking" || blockType == "redacted_thinking") {
				thinking = true
			}
		case strings.EqualFold(members[i].name, "signature"):
			var signature string
			if json.Unmarshal(members[i].value, &signature) == nil &&
				strings.HasPrefix(signature, reasoningCarrierPrefix) {
				carrier = true
			}
		}
	}
	return thinking && carrier
}
