package proxy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sozercan/vekil/auth"
	"github.com/sozercan/vekil/logger"
)

const livePremiumQuotaSnapshot = "crUsed=990129&ent=1000000&ov=0.0&ovPerm=true&rem=0.9&rst=2027-01-01T00:00:00Z&totRem=9811.3"

func TestParseCopilotQuotaHeaders(t *testing.T) {
	tests := []struct {
		name    string
		headers http.Header
		want    map[string]string
	}{
		{
			name:    "live premium interactions",
			headers: http.Header{"X-Quota-Snapshot-Premium_interactions": {livePremiumQuotaSnapshot}},
			want:    map[string]string{"premium_interactions": `{"category":"premium_interactions","entitlement":1000000,"credits_used":990129,"percent_remaining":0.9,"total_remaining":9811.3,"overage":0,"overage_permitted":true,"resets_at":"2027-01-01T00:00:00Z"}`},
		},
		{
			name:    "unlimited entitlement",
			headers: http.Header{"X-Quota-Snapshot-Chat": {"ent=-1&ov=0.0&ovPerm=true&rem=100.0&rst=2027-01-01T00:00:00Z"}},
			want:    map[string]string{"chat": `{"category":"chat","entitlement":-1,"percent_remaining":100,"overage":0,"overage_permitted":true,"resets_at":"2027-01-01T00:00:00Z"}`},
		},
		{
			name:    "invalid fields are dropped individually",
			headers: http.Header{"X-Quota-Snapshot-Completions": {"ent=NaN&crUsed=Inf&rem=12.5&rst=tomorrow&ovPerm=maybe&totRem=1&totRem=2"}},
			want:    map[string]string{"completions": `{"category":"completions","percent_remaining":12.5}`},
		},
		{
			name: "unusable snapshots are ignored",
			headers: http.Header{
				"X-Quota-Snapshot-Repeated":                         {"rem=1", "rem=2"},
				"X-Quota-Snapshot-Empty":                            {"unknown=1"},
				"X-Quota-Snapshot-Bad%zz":                           {"rem=1"},
				"X-Quota-Snapshot-Malformed":                        {"rem=%zz"},
				"X-Quota-Snapshot-" + strings.Repeat("a", 65):       {"rem=1"},
				"X-Quota-Snapshot-Oversize":                         {"rem=1&pad=" + strings.Repeat("x", diagnosticHeaderValueLimit)},
				"X-Quota-Snapshot-":                                 {"rem=1"},
				"X-Not-A-Quota-Premium_interactions":                {livePremiumQuotaSnapshot},
				"X-Quota-Snapshot-" + strings.Repeat("b", 64) + "!": {"rem=1"},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := parseCopilotQuotaHeaders(tt.headers)
			if len(got) != len(tt.want) {
				t.Fatalf("parsed %d categories, want %d: %#v", len(got), len(tt.want), got)
			}
			for category, want := range tt.want {
				encoded, err := json.Marshal(got[category])
				if err != nil {
					t.Fatal(err)
				}
				if string(encoded) != want {
					t.Fatalf("%s = %s, want %s", category, encoded, want)
				}
			}
		})
	}
}

func TestParseCopilotQuotaHeadersBoundsCategories(t *testing.T) {
	headers := http.Header{}
	for i := 0; i < copilotQuotaMaxCategories+4; i++ {
		headers.Set("X-Quota-Snapshot-C"+string(rune('a'+i)), "rem=1")
	}
	got := parseCopilotQuotaHeaders(headers)
	if len(got) != copilotQuotaMaxCategories {
		t.Fatalf("parsed %d categories, want %d", len(got), copilotQuotaMaxCategories)
	}
	if _, ok := got["ca"]; !ok {
		t.Fatalf("categories = %v, want the lowest names kept deterministically", got)
	}
}

func TestCopilotQuotaCollectorClearsSnapshotsOnSourceChange(t *testing.T) {
	var collector copilotQuotaCollector
	now := time.Unix(1_800_000_000, 0)
	first := sha256.Sum256([]byte("first"))
	second := sha256.Sum256([]byte("second"))
	collector.record("copilot", first, currentIs(first), http.StatusOK, now, parseCopilotQuotaHeaders(http.Header{
		"X-Quota-Snapshot-Premium_interactions": {livePremiumQuotaSnapshot},
		"X-Quota-Snapshot-Chat":                 {"rem=100"},
	}))
	collector.record("copilot", second, currentIs(second), http.StatusTooManyRequests, now.Add(time.Minute), parseCopilotQuotaHeaders(http.Header{
		"X-Quota-Snapshot-Premium_interactions": {"rem=0"},
	}))

	snapshot := collector.snapshot(currentIs(second))
	if len(snapshot) != 1 || len(snapshot[0].Snapshots) != 1 {
		t.Fatalf("snapshot = %#v, want only the new source's category", snapshot)
	}
	got := snapshot[0]
	if got.StatusCode != http.StatusTooManyRequests || got.ObservedAt != now.Add(time.Minute).Unix() {
		t.Fatalf("snapshot = %#v, want the latest observation", got)
	}
	if got.Snapshots[0].PercentRemaining == nil || *got.Snapshots[0].PercentRemaining != 0 {
		t.Fatalf("premium snapshot = %#v, want the second source's value", got.Snapshots[0])
	}
	encoded, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	for _, source := range [][32]byte{first, second} {
		if strings.Contains(string(encoded), hex.EncodeToString(source[:])) {
			t.Fatalf("snapshot JSON leaks a source fingerprint: %s", encoded)
		}
	}
}

func TestCopilotQuotaCollectorDropsSnapshotsWhenANewSourceSendsNone(t *testing.T) {
	var collector copilotQuotaCollector
	now := time.Unix(1_800_000_000, 0)
	first := sha256.Sum256([]byte("first"))
	collector.record("copilot", first, currentIs(first), http.StatusOK, now, parseCopilotQuotaHeaders(http.Header{
		"X-Quota-Snapshot-Premium_interactions": {livePremiumQuotaSnapshot},
	}))
	collector.record("copilot", first, currentIs(first), http.StatusOK, now, nil)
	if got := collector.snapshot(func() ([32]byte, bool) { return [32]byte{}, false }); len(got) != 0 {
		t.Fatalf("snapshot = %#v, want nothing while the current source is unknown", got)
	}
	if got := collector.snapshot(currentIs(first)); len(got) != 1 {
		t.Fatalf("snapshot = %#v, want the same source's quota kept", got)
	}
	second := sha256.Sum256([]byte("second"))
	collector.record("other-provider", second, currentIs(second), http.StatusOK, now, nil)
	if got := collector.snapshot(currentIs(first)); len(got) != 0 {
		t.Fatalf("snapshot = %#v, want the previous source's quota dropped", got)
	}
}

func currentIs(source [32]byte) func() ([32]byte, bool) {
	return func() ([32]byte, bool) { return source, true }
}

func TestCopilotQuotaCollectorRevalidatesTheSourceWhileRecording(t *testing.T) {
	var collector copilotQuotaCollector
	now := time.Unix(1_800_000_000, 0)
	first, second := sha256.Sum256([]byte("first")), sha256.Sum256([]byte("second"))
	premium := parseCopilotQuotaHeaders(http.Header{"X-Quota-Snapshot-Premium_interactions": {"rem=20"}})
	collector.record("copilot", second, currentIs(second), http.StatusOK, now, premium)
	collector.record("copilot", first, currentIs(second), http.StatusOK, now, premium)
	collector.record("copilot", second, func() ([32]byte, bool) { return [32]byte{}, false }, http.StatusOK, now, nil)
	if got := collector.snapshot(currentIs(second)); len(got) != 1 || len(got[0].Snapshots) != 1 {
		t.Fatalf("snapshot = %#v, want the current source's quota kept", got)
	}
}

func TestCopilotQuotaFollowsTheCurrentCopilotAccount(t *testing.T) {
	h, err := NewProxyHandler(auth.NewTestAuthenticator("account-a"), logger.NewWithWriter(logger.LevelError, io.Discard))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.BeginShutdown)
	observe := func(bearer, remaining string) {
		t.Helper()
		ctx := context.WithValue(context.Background(), providerRouteContextKey{}, providerRouteInfo{id: "copilot", kind: string(providerTypeCopilot)})
		ctx = context.WithValue(ctx, copilotSourceFingerprintContextKey{}, sha256.Sum256([]byte(bearer)))
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/chat/completions", nil)
		resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}}
		if remaining != "" {
			resp.Header.Set("X-Quota-Snapshot-Premium_interactions", "rem="+remaining)
		}
		h.observeCopilotQuota(req, resp)
	}
	remaining := func() []float64 {
		t.Helper()
		quota, _ := readCopilotQuotaStats(t, h)
		var out []float64
		for _, provider := range quota {
			for _, snapshot := range provider.Snapshots {
				out = append(out, *snapshot.PercentRemaining)
			}
		}
		return out
	}

	observe("account-a", "80")
	if got := remaining(); len(got) != 1 || got[0] != 80 {
		t.Fatalf("remaining = %v, want account A's 80", got)
	}
	h.auth = auth.NewTestAuthenticator("account-b")
	if got := remaining(); len(got) != 0 {
		t.Fatalf("remaining after the switch with no response from account B = %v, want none", got)
	}
	h.auth = auth.NewTestAuthenticator("account-a")
	if got := remaining(); len(got) != 0 {
		t.Fatalf("remaining after switching back without a fresh observation = %v, want none", got)
	}
	h.auth = auth.NewTestAuthenticator("account-b")
	observe("account-a", "79")
	if got := remaining(); len(got) != 0 {
		t.Fatalf("remaining after a late account A response = %v, want none", got)
	}
	observe("account-b", "20")
	observe("account-a", "78")
	if got := remaining(); len(got) != 1 || got[0] != 20 {
		t.Fatalf("remaining = %v, want account B's 20 despite late account A responses", got)
	}
}

func TestCopilotQuotaCollectorBoundsProviders(t *testing.T) {
	var collector copilotQuotaCollector
	snapshots := parseCopilotQuotaHeaders(http.Header{"X-Quota-Snapshot-Chat": {"rem=1"}})
	source := sha256.Sum256([]byte("source"))
	for i := 0; i < copilotQuotaMaxProviders+3; i++ {
		collector.record("provider-"+string(rune('a'+i)), source, currentIs(source), http.StatusOK, time.Unix(0, 0), snapshots)
	}
	if got := len(collector.snapshot(currentIs(source))); got != copilotQuotaMaxProviders {
		t.Fatalf("providers = %d, want %d", got, copilotQuotaMaxProviders)
	}
}

func TestStatsJSONRecordsCopilotQuotaFromUpstreamResponses(t *testing.T) {
	for _, tt := range []struct {
		name string
		path string
		body string
		opts []Option
	}{
		{
			name: "zero config messages",
			path: "/v1/messages",
			body: `{"model":"claude-opus-5.5","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`,
			opts: []Option{WithAllowedModels("claude-opus-5.5")},
		},
		{name: "explicit route chat", path: "/v1/chat/completions", body: `{"model":"public-model","messages":[{"role":"user","content":"hi"}]}`, opts: []Option{WithProvidersConfig(ProvidersConfig{
			SchemaVersion: ProvidersConfigSchemaVersion2,
			StateBindings: &StateBindingsConfig{Mode: "memory"},
			Providers:     []ProviderConfig{{ID: "copilot", Type: string(providerTypeCopilot), Default: true}},
			ModelRoutes: []ModelRouteConfig{{
				ID:        "route-public",
				PublicID:  "public-model",
				Endpoints: []string{providerEndpointChatCompletions},
				Targets:   []ModelRouteTargetConfig{{ID: "copilot-target", Provider: "copilot", UpstreamModel: "gpt-upstream"}},
			}},
		})}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var status atomic.Int32
			status.Store(http.StatusOK)
			var remaining atomic.Value
			remaining.Store("0.9")
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == providerEndpointModels {
					_, _ = io.WriteString(w, `{"data":[{"id":"claude-opus-5.5","supported_endpoints":["/v1/messages"]},{"id":"gpt-upstream","supported_endpoints":["/chat/completions"]}]}`)
					return
				}
				w.Header().Set("X-Quota-Snapshot-Premium_interactions", strings.Replace(livePremiumQuotaSnapshot, "rem=0.9", "rem="+remaining.Load().(string), 1))
				w.Header().Set("X-Quota-Snapshot-Chat", "ent=-1&rem=100.0")
				code := int(status.Load())
				w.WriteHeader(code)
				if code != http.StatusOK {
					_, _ = io.WriteString(w, `{"type":"error","error":{"type":"invalid_request_error","message":"quota exceeded"}}`)
					return
				}
				if r.URL.Path == providerEndpointMessages {
					_, _ = io.WriteString(w, `{"id":"msg","type":"message","role":"assistant","model":"claude-opus-5.5","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`)
					return
				}
				_, _ = io.WriteString(w, `{"id":"chat-1","object":"chat.completion","model":"gpt-upstream","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
			}))
			defer upstream.Close()
			h, err := NewProxyHandler(auth.NewTestAuthenticator("test-token"), logger.NewWithWriter(logger.LevelError, io.Discard),
				append([]Option{WithCopilotBaseURL(upstream.URL)}, tt.opts...)...)
			if err != nil {
				t.Fatal(err)
			}
			h.maxRetries = 1
			t.Cleanup(h.BeginShutdown)
			if err := h.ValidateDynamicProviderModels(context.Background()); err != nil {
				t.Fatal(err)
			}
			if quota, _ := readCopilotQuotaStats(t, h); len(quota) != 0 {
				t.Fatalf("copilot_quota before any inference = %#v, want empty", quota)
			}

			send := func() int {
				recorder := httptest.NewRecorder()
				handle := h.HandleAnthropicMessages
				if tt.path == "/v1/chat/completions" {
					handle = h.HandleOpenAIChatCompletions
				}
				handle(recorder, httptest.NewRequest(http.MethodPost, tt.path, strings.NewReader(tt.body)))
				return recorder.Code
			}
			if code := send(); code != http.StatusOK {
				t.Fatalf("status = %d, want 200", code)
			}
			quota, raw := readCopilotQuotaStats(t, h)
			requireCopilotQuota(t, quota, http.StatusOK, 0.9)
			if strings.Contains(raw, "test-token") {
				t.Fatalf("stats JSON leaks the Copilot token: %s", raw)
			}

			for _, code := range []int{http.StatusBadRequest, http.StatusTooManyRequests} {
				status.Store(int32(code))
				remaining.Store(strconv.Itoa(code))
				if got := send(); got != code {
					t.Fatalf("status = %d, want the upstream %d", got, code)
				}
				quota, _ = readCopilotQuotaStats(t, h)
				requireCopilotQuota(t, quota, code, float64(code))
			}
		})
	}
}

func TestStatsJSONIgnoresQuotaHeadersFromNonCopilotProviders(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Quota-Snapshot-Premium_interactions", livePremiumQuotaSnapshot)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"chat-1","object":"chat.completion","model":"gpt-upstream","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
	}))
	defer upstream.Close()
	h := newChatExecutionTestHandler(t, upstream.URL, []string{providerEndpointChatCompletions})
	recorder := httptest.NewRecorder()
	h.HandleOpenAIChatCompletions(recorder, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-public","messages":[{"role":"user","content":"hi"}]}`)))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", recorder.Code, recorder.Body.String())
	}
	if quota, _ := readCopilotQuotaStats(t, h); len(quota) != 0 {
		t.Fatalf("copilot_quota = %#v, want non-Copilot quota headers ignored", quota)
	}
}

func readCopilotQuotaStats(t *testing.T, h *ProxyHandler) ([]copilotQuotaProvider, string) {
	t.Helper()
	w := httptest.NewRecorder()
	h.HandleStatsJSON(w, httptest.NewRequest(http.MethodGet, "/stats.json", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("stats status = %d, body = %s", w.Code, w.Body.String())
	}
	var snapshot struct {
		CopilotQuota []copilotQuotaProvider `json:"copilot_quota"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &snapshot); err != nil {
		t.Fatal(err)
	}
	if snapshot.CopilotQuota == nil {
		t.Fatalf("stats JSON = %s, want a copilot_quota array", w.Body.String())
	}
	return snapshot.CopilotQuota, w.Body.String()
}

func requireCopilotQuota(t *testing.T, quota []copilotQuotaProvider, statusCode int, premiumRemaining float64) {
	t.Helper()
	if len(quota) != 1 || quota[0].StatusCode != statusCode || quota[0].ObservedAt == 0 {
		t.Fatalf("copilot_quota = %#v, want one observation with status %d", quota, statusCode)
	}
	categories := map[string]copilotQuotaSnapshot{}
	for _, snapshot := range quota[0].Snapshots {
		categories[snapshot.Category] = snapshot
	}
	premium, chat := categories["premium_interactions"], categories["chat"]
	if premium.PercentRemaining == nil || *premium.PercentRemaining != premiumRemaining || premium.ResetsAt != "2027-01-01T00:00:00Z" {
		t.Fatalf("premium_interactions = %#v, want %v%% remaining", premium, premiumRemaining)
	}
	if chat.Entitlement == nil || *chat.Entitlement != -1 {
		t.Fatalf("chat = %#v, want the unlimited entitlement", chat)
	}
}

func TestStatsJSONRecordsCopilotQuotaFromFusionTierDiscovery(t *testing.T) {
	upstream := newCopilotFusionTestUpstream(t, "unused")
	upstream.plan.Store(copilotFusionTestPlan("hydrafusion-max", "solo", "generation:chat-model:xhigh"))
	inner := upstream.server.Config.Handler
	upstream.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == copilotEndpointMeta {
			w.Header().Set("X-Quota-Snapshot-Premium_interactions", livePremiumQuotaSnapshot)
			w.Header().Set("X-Quota-Snapshot-Chat", "ent=-1&rem=100.0")
		}
		inner.ServeHTTP(w, r)
	})
	h := newCopilotFusionTestHandler(t, upstream)

	recorder := serveCopilotFusionTestRequest(h.HandleOpenAIChatCompletions, "/v1/chat/completions", `{"model":"copilot-fusion-max","messages":[{"role":"user","content":"design the outbox"}]}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", recorder.Code, recorder.Body.String())
	}
	if upstream.metaCalls.Load() == 0 {
		t.Fatal("tier discovery was not requested")
	}
	quota, _ := readCopilotQuotaStats(t, h)
	requireCopilotQuota(t, quota, http.StatusOK, 0.9)
}
