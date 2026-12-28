package proxy

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/sozercan/vekil/auth"
	"github.com/sozercan/vekil/logger"
)

const toolSearchHistoryInput = `[
	{"type":"message","role":"user","content":"use tool_search_call"},
	{"type":"tool_search_call","call_id":"s1","execution":"client","arguments":{"query":"widget"}},
	{"type":"tool_search_output","call_id":"s1","execution":"client","tools":[]},
	{"type":"function_call","call_id":"c1","name":"tool_2","arguments":"{}"},
	{"type":"function_call_output","call_id":"c1","output":"ok"}
]`

var (
	toolSearchHistoryTypes    = []string{"message", "tool_search_call", "tool_search_output", "function_call", "function_call_output"}
	toolSearchStrippedHistory = []string{"message", "function_call", "function_call_output"}
)

func responsesInputTypes(t *testing.T, body []byte) []string {
	t.Helper()
	var request struct {
		Input []struct {
			Type string `json:"type"`
		} `json:"input"`
	}
	if err := json.Unmarshal(body, &request); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
	var types []string
	for _, item := range request.Input {
		types = append(types, item.Type)
	}
	return types
}

func TestStripUnsupportedResponsesToolSearchHistory(t *testing.T) {
	t.Parallel()
	declared := `,"tools":[{"type":"tool_search","execution":"client"}]`
	inline := `,"tools":[{"type":"function","name":"tool_search"}]`
	lite := strings.Replace(toolSearchHistoryInput, "[", `[{"type":"additional_tools","tools":[{"type":"tool_search"}]},`, 1)
	for _, tt := range []struct {
		name, model, input, extra string
		provider                  *providerRuntime
		stripped                  int
	}{
		{"unsupported copilot model", "gpt-5.4-nano", toolSearchHistoryInput, inline, &providerRuntime{kind: providerTypeCopilot}, 2},
		{"supported copilot model", "gpt-6.3-astra", toolSearchHistoryInput, inline, &providerRuntime{kind: providerTypeCopilot}, 0},
		{"client declares tool search", "gpt-5.4-nano", toolSearchHistoryInput, declared, &providerRuntime{kind: providerTypeCopilot}, 0},
		{"client declares tool search in input", "gpt-5.4-nano", lite, "", &providerRuntime{kind: providerTypeCopilot}, 0},
		{"azure", "gpt-6.3-astra", toolSearchHistoryInput, "", &providerRuntime{kind: providerTypeAzureOpenAI}, 2},
		{"codex", "gpt-6.3-astra", toolSearchHistoryInput, "", &providerRuntime{kind: providerTypeOpenAICodex}, 0},
		{"unresolved provider", "gpt-5.4-nano", toolSearchHistoryInput, "", nil, 0},
		{"text input", "gpt-5.4-nano", `"tool_search_call"`, "", &providerRuntime{kind: providerTypeCopilot}, 0},
		{"no search items", "gpt-5.4-nano", `[{"type":"message","role":"user","content":"tool_search_call"}]`, "", &providerRuntime{kind: providerTypeCopilot}, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			body := []byte(fmt.Sprintf(`{"model":%q,"input":%s%s}`, tt.model, tt.input, tt.extra))
			got, stripped := stripUnsupportedResponsesToolSearchHistory(body, tt.provider, tt.model)
			if stripped != tt.stripped {
				t.Fatalf("stripped = %d, want %d", stripped, tt.stripped)
			}
			if tt.stripped == 0 {
				if string(got) != string(body) {
					t.Fatalf("body changed: %s", got)
				}
				return
			}
			if types := responsesInputTypes(t, got); !slices.Equal(types, toolSearchStrippedHistory) {
				t.Fatalf("input types = %v", types)
			}
		})
	}
}

func TestResponsesToolSearchHistoryFollowsTarget(t *testing.T) {
	received := make(chan []byte, 16)
	var responses atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"gpt-5.4-nano","supported_endpoints":["/responses"]},{"id":"gpt-5.6-nano","supported_endpoints":["/responses"]},{"id":"gpt-6.3-astra","supported_endpoints":["/responses"]},{"id":"gpt-6.2-astra","supported_endpoints":["/responses"]}]}`)
			return
		}
		body, _ := io.ReadAll(r.Body)
		received <- body
		_, _ = fmt.Fprintf(w, `{"id":"r%d","object":"response","status":"completed","output":[]}`, responses.Add(1))
	}))
	t.Cleanup(upstream.Close)
	route := func(id, provider, model string) ModelRouteConfig {
		return ModelRouteConfig{ID: id, PublicID: id, Endpoints: []string{providerEndpointResponses},
			Targets: []ModelRouteTargetConfig{{ID: "primary", Provider: provider, UpstreamModel: model}}}
	}
	h, err := NewProxyHandler(auth.NewTestAuthenticator("test"), logger.New(logger.LevelError),
		withCopilotBaseURLForTest(upstream.URL),
		WithProvidersConfig(ProvidersConfig{
			SchemaVersion: 2, StateBindings: &StateBindingsConfig{Mode: "memory"},
			Providers: []ProviderConfig{
				{ID: "github", Type: "copilot", Default: true},
				{ID: "azure", Type: "azure-openai", BaseURL: upstream.URL + "/openai/v1", APIKey: "test"},
			},
			ModelRoutes: []ModelRouteConfig{
				route("azure-route", "azure", "gpt-6.3-astra"),
				route("nano-route", "github", "gpt-5.6-nano"),
				route("astra-route", "github", "gpt-6.2-astra"),
			},
		}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.BeginShutdown)
	for model, want := range map[string][]string{
		"gpt-5.4-nano":  toolSearchStrippedHistory,
		"nano-route":    toolSearchStrippedHistory,
		"azure-route":   toolSearchStrippedHistory,
		"gpt-6.3-astra": toolSearchHistoryTypes,
		"astra-route":   toolSearchHistoryTypes,
	} {
		t.Run(model, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			h.HandleResponses(recorder, httptest.NewRequest(http.MethodPost, "/v1/responses",
				strings.NewReader(fmt.Sprintf(`{"model":%q,"store":false,"input":%s}`, model, toolSearchHistoryInput))))
			if recorder.Code != http.StatusOK {
				t.Fatalf("status = %d: %s", recorder.Code, recorder.Body)
			}
			if len(received) != 1 {
				t.Fatalf("upstream requests = %d, want 1", len(received))
			}
			if types := responsesInputTypes(t, <-received); !slices.Equal(types, want) {
				t.Fatalf("upstream input types = %v, want %v", types, want)
			}
		})
	}
}

func TestCompactionDropsToolSearchHistory(t *testing.T) {
	t.Parallel()
	fields, removed := normalizeCompactionRequestFields(map[string]json.RawMessage{
		"model": json.RawMessage(`"gpt-6.3-astra"`),
		"input": json.RawMessage(toolSearchHistoryInput),
	})
	if types := responsesInputTypes(t, []byte(`{"input":`+string(fields["input"])+`}`)); !slices.Equal(types, toolSearchStrippedHistory) {
		t.Fatalf("compaction input types = %v, want %v", types, toolSearchStrippedHistory)
	}
	if !slices.Contains(removed, "input[*].tool_search") {
		t.Fatalf("removed fields = %v", removed)
	}
}
