package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sozercan/vekil/auth"
)

func TestPinnedCopilotRouteHonorsCatalogImageLimit(t *testing.T) {
	images := make(chan int, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == providerEndpointModels {
			_, _ = io.WriteString(w, `{"data":[{"id":"gemini-test","vendor":"Google","supported_endpoints":["/chat/completions"],"capabilities":{"limits":{"vision":{"max_prompt_images":1}}}}]}`)
			return
		}
		body, _ := io.ReadAll(r.Body)
		images <- strings.Count(string(body), `"type":"image_url"`)
		_, _ = io.WriteString(w, `{"id":"c","object":"chat.completion","created":1,"model":"gemini-test","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
	}))
	defer upstream.Close()
	h, err := NewProxyHandler(auth.NewTestAuthenticator("test-token"), nil, WithCopilotBaseURL(upstream.URL), WithProvidersConfig(ProvidersConfig{
		SchemaVersion: ProvidersConfigSchemaVersion2,
		StateBindings: &StateBindingsConfig{Mode: "memory"},
		Providers:     []ProviderConfig{{ID: "copilot", Type: string(providerTypeCopilot), Default: true}},
		ModelRoutes: []ModelRouteConfig{{
			ID: "vision", PublicID: "vision-model", Endpoints: []string{providerEndpointChatCompletions},
			Targets: []ModelRouteTargetConfig{{ID: "gemini", Provider: "copilot", UpstreamModel: "gemini-test"}},
		}},
	}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.BeginShutdown)
	recorder := httptest.NewRecorder()
	h.HandleOpenAIChatCompletions(recorder, httptest.NewRequest(http.MethodPost, providerEndpointChatCompletions, strings.NewReader(
		`{"model":"vision-model","messages":[{"role":"user","content":[`+chatImagePart(1)+`,`+chatImagePart(2)+`,`+chatImagePart(3)+`]}]}`)))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	if got := <-images; got != 1 {
		t.Fatalf("upstream images = %d, want 1", got)
	}
}

func TestChatRouteDiscoveryInstallsOnlyAllowedModels(t *testing.T) {
	catalog := func(ids ...string) *httptest.Server {
		entries := make([]string, 0, len(ids))
		for _, id := range ids {
			entries = append(entries, `{"id":"`+id+`"}`)
		}
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"data":[`+strings.Join(entries, ",")+`]}`)
		}))
	}
	first, second := catalog("only-a", "shared"), catalog("only-b", "shared")
	defer first.Close()
	defer second.Close()
	provider := func(id, url string, isDefault bool) ProviderConfig {
		return ProviderConfig{ID: id, Type: string(providerTypeOpenAICompatible), BaseURL: url, AuthType: "none", ModelDiscovery: "openai", Default: isDefault}
	}
	h, err := NewProxyHandler(auth.NewTestAuthenticator("test-token"), nil,
		WithProvidersConfig(ProvidersConfig{Providers: []ProviderConfig{provider("a", first.URL, true), provider("b", second.URL, false)}}),
		WithAllowedModels("only-a", "only-b"),
		WithDeferredDynamicProviderModelValidation(true),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.BeginShutdown)
	setup := h.providerSetup()
	for _, id := range []string{"a", "b"} {
		if err := h.refreshUnknownChatRouteProvider(t.Context(), setup.providerByID(id)); err != nil {
			t.Fatalf("refresh %s: %v", id, err)
		}
		if _, ok := setup.lookupModel("only-" + id); !ok {
			t.Fatalf("refresh %s did not install its allowed model", id)
		}
	}
	if _, ok := setup.lookupModel("shared"); ok {
		t.Fatal("discovery installed a model outside the allowlist")
	}
}

func TestDiscoveredModelsDoNotDuplicateRenamedDeployment(t *testing.T) {
	for _, tc := range []struct {
		name       string
		discovered []string
		want       map[string]string
	}{
		{"both listed", []string{"small", "big", "other"}, map[string]string{"small": "big", "other": "other"}},
		{"deployment only", []string{"big"}, map[string]string{"small": "big"}},
		{"public name only", []string{"small"}, map[string]string{"small": "big"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider := &providerRuntime{
				id: "a", kind: providerTypeOpenAICompatible, staticOrder: []string{"small"},
				staticConfigs: map[string]ProviderModelConfig{"small": {PublicID: "small", Deployment: "big", Endpoints: []string{providerEndpointChatCompletions}}},
			}
			discovered := make([]providerModel, 0, len(tc.discovered))
			for _, id := range tc.discovered {
				discovered = append(discovered, providerModel{publicID: id, upstreamModel: id, providerID: "a", raw: []byte(`{"id":"` + id + `"}`)})
			}
			got := make(map[string]string)
			for _, model := range mergeDiscoveredProviderModelsWithStaticConfig(provider, discovered) {
				if _, duplicate := got[model.publicID]; duplicate {
					t.Fatalf("model %q was published twice", model.publicID)
				}
				got[model.publicID] = model.upstreamModel
			}
			if len(got) != len(tc.want) {
				t.Fatalf("models = %v, want %v", got, tc.want)
			}
			for id, upstream := range tc.want {
				if got[id] != upstream {
					t.Fatalf("models = %v, want %v", got, tc.want)
				}
			}
		})
	}
}

func TestToolExecutionScopeRecognizesCodexThreadHeaders(t *testing.T) {
	for _, tc := range []struct {
		headers http.Header
		want    string
	}{
		{http.Header{"Session-Id": {"s"}, "Thread-Id": {"t"}}, "session:s"},
		{http.Header{"Session_id": {"s"}}, "session:s"},
		{http.Header{"Thread-Id": {"t"}, "X-Client-Request-Id": {"r"}}, "thread:t"},
		{http.Header{"X-Client-Request-Id": {"r"}}, "client-request:r"},
	} {
		if got := toolExecutionScopeFromHeaders(tc.headers); got != tc.want {
			t.Errorf("scope for %v = %q, want %q", tc.headers, got, tc.want)
		}
	}
}
