package proxy

import (
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	copilotQuotaHeaderPrefix      = "x-quota-snapshot-"
	copilotQuotaMaxCategories     = 16
	copilotQuotaMaxCategoryLength = 64
	copilotQuotaMaxProviders      = 8
)

type copilotQuotaSnapshot struct {
	Category         string   `json:"category"`
	Entitlement      *float64 `json:"entitlement,omitempty"`
	CreditsUsed      *float64 `json:"credits_used,omitempty"`
	PercentRemaining *float64 `json:"percent_remaining,omitempty"`
	TotalRemaining   *float64 `json:"total_remaining,omitempty"`
	Overage          *float64 `json:"overage,omitempty"`
	OveragePermitted *bool    `json:"overage_permitted,omitempty"`
	ResetsAt         string   `json:"resets_at,omitempty"`
}

type copilotQuotaProvider struct {
	Provider   string                 `json:"provider"`
	ObservedAt int64                  `json:"observed_at"`
	StatusCode int                    `json:"status_code"`
	Snapshots  []copilotQuotaSnapshot `json:"snapshots"`
}

type copilotQuotaState struct {
	observedAt time.Time
	statusCode int
	categories map[string]copilotQuotaSnapshot
}

type copilotQuotaCollector struct {
	mu        sync.Mutex
	source    [32]byte
	providers map[string]*copilotQuotaState
}

func (h *ProxyHandler) observeCopilotQuota(req *http.Request, resp *http.Response) {
	if h == nil || h.stats == nil || req == nil || resp == nil {
		return
	}
	route, ok := providerRouteFromRequest(req)
	if !ok || route.kind != string(providerTypeCopilot) {
		return
	}
	source, ok := req.Context().Value(copilotSourceFingerprintContextKey{}).([32]byte)
	if !ok {
		return
	}
	h.stats.copilotQuota.record(route.id, source, h.auth.CurrentSourceFingerprint, resp.StatusCode, h.stats.now(), parseCopilotQuotaHeaders(resp.Header))
}

func parseCopilotQuotaHeaders(headers http.Header) map[string]copilotQuotaSnapshot {
	names := make([]string, 0, len(headers))
	for name := range headers {
		if isCopilotDiagnosticHeader(name) && strings.HasPrefix(strings.ToLower(name), copilotQuotaHeaderPrefix) {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	var parsed map[string]copilotQuotaSnapshot
	for _, name := range names {
		category := strings.ToLower(strings.TrimPrefix(strings.ToLower(name), copilotQuotaHeaderPrefix))
		if !validCopilotQuotaCategory(category) {
			continue
		}
		value := boundedSingleHeaderValue(headers, name)
		if value == "" {
			continue
		}
		snapshot, ok := parseCopilotQuotaValue(category, value)
		if !ok {
			continue
		}
		if parsed == nil {
			parsed = make(map[string]copilotQuotaSnapshot)
		}
		if _, exists := parsed[category]; !exists && len(parsed) >= copilotQuotaMaxCategories {
			continue
		}
		parsed[category] = snapshot
	}
	return parsed
}

func validCopilotQuotaCategory(category string) bool {
	if category == "" || len(category) > copilotQuotaMaxCategoryLength {
		return false
	}
	for _, r := range category {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '_' && r != '-' {
			return false
		}
	}
	return true
}

func parseCopilotQuotaValue(category, value string) (copilotQuotaSnapshot, bool) {
	fields, err := url.ParseQuery(value)
	if err != nil {
		return copilotQuotaSnapshot{}, false
	}
	snapshot := copilotQuotaSnapshot{Category: category}
	found := false
	for key, target := range map[string]**float64{
		"ent":    &snapshot.Entitlement,
		"crUsed": &snapshot.CreditsUsed,
		"rem":    &snapshot.PercentRemaining,
		"totRem": &snapshot.TotalRemaining,
		"ov":     &snapshot.Overage,
	} {
		if number, ok := copilotQuotaNumber(fields, key); ok {
			*target = &number
			found = true
		}
	}
	if raw, ok := copilotQuotaField(fields, "ovPerm"); ok {
		if permitted, err := strconv.ParseBool(raw); err == nil {
			snapshot.OveragePermitted = &permitted
			found = true
		}
	}
	if raw, ok := copilotQuotaField(fields, "rst"); ok {
		if reset, err := time.Parse(time.RFC3339, raw); err == nil {
			snapshot.ResetsAt = reset.UTC().Format(time.RFC3339)
			found = true
		}
	}
	return snapshot, found
}

func copilotQuotaField(fields url.Values, key string) (string, bool) {
	values, ok := fields[key]
	if !ok || len(values) != 1 {
		return "", false
	}
	return values[0], true
}

func copilotQuotaNumber(fields url.Values, key string) (float64, bool) {
	raw, ok := copilotQuotaField(fields, key)
	if !ok {
		return 0, false
	}
	number, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(number) || math.IsInf(number, 0) {
		return 0, false
	}
	return number, true
}

func (c *copilotQuotaCollector) syncSourceLocked(currentSource func() ([32]byte, bool)) bool {
	current, known := currentSource()
	if known && c.source != current {
		c.source = current
		clear(c.providers)
	}
	return known
}

func (c *copilotQuotaCollector) record(provider string, source [32]byte, currentSource func() ([32]byte, bool), statusCode int, now time.Time, snapshots map[string]copilotQuotaSnapshot) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.syncSourceLocked(currentSource) || c.source != source || len(snapshots) == 0 {
		return
	}
	state := c.providers[provider]
	if state == nil {
		if c.providers == nil {
			c.providers = make(map[string]*copilotQuotaState)
		}
		if len(c.providers) >= copilotQuotaMaxProviders {
			return
		}
		state = &copilotQuotaState{categories: make(map[string]copilotQuotaSnapshot)}
		c.providers[provider] = state
	}
	state.observedAt = now
	state.statusCode = statusCode
	for category, snapshot := range snapshots {
		if _, exists := state.categories[category]; !exists && len(state.categories) >= copilotQuotaMaxCategories {
			continue
		}
		state.categories[category] = snapshot
	}
}

func (c *copilotQuotaCollector) snapshot(currentSource func() ([32]byte, bool)) []copilotQuotaProvider {
	out := []copilotQuotaProvider{}
	if c == nil {
		return out
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.syncSourceLocked(currentSource) {
		return out
	}
	for provider, state := range c.providers {
		entry := copilotQuotaProvider{
			Provider:   provider,
			ObservedAt: state.observedAt.Unix(),
			StatusCode: state.statusCode,
			Snapshots:  make([]copilotQuotaSnapshot, 0, len(state.categories)),
		}
		for _, snapshot := range state.categories {
			entry.Snapshots = append(entry.Snapshots, snapshot)
		}
		sort.Slice(entry.Snapshots, func(i, j int) bool { return entry.Snapshots[i].Category < entry.Snapshots[j].Category })
		out = append(out, entry)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Provider < out[j].Provider })
	return out
}
