package proxy

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sozercan/vekil/auth"
	"github.com/sozercan/vekil/logger"
)

func requestModelsCatalog(t *testing.T, h *ProxyHandler, query string) *httptest.ResponseRecorder {
	t.Helper()
	target := "/v1/models"
	if query != "" {
		target += "?" + query
	}
	recorder := httptest.NewRecorder()
	h.HandleModels(recorder, httptest.NewRequest(http.MethodGet, target, nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("GET %s status = %d, want 200: %s", target, recorder.Code, recorder.Body.String())
	}
	return recorder
}

func TestHandleModels_ClientVersionSharesCanonicalCopilotCatalog(t *testing.T) {
	for _, tc := range []struct{ name, etag string }{
		{name: "without upstream ETag"},
		{name: "with upstream ETag", etag: `"catalog-1"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var queries, validators []string
			handler := newTestProxyHandler(t, func(w http.ResponseWriter, r *http.Request) {
				queries = append(queries, r.URL.RawQuery)
				validators = append(validators, r.Header.Get("If-None-Match"))
				if tc.etag != "" {
					w.Header().Set("ETag", tc.etag)
					if r.Header.Get("If-None-Match") == tc.etag {
						w.WriteHeader(http.StatusNotModified)
						return
					}
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"model-a","object":"model","owned_by":"copilot"}]}`)
			})
			now := time.Now()
			handler.models.now = func() time.Time { return now }

			first := requestModelsCatalog(t, handler, "client_version=1.0.0")
			for _, query := range []string{"", "client_version=1.0.0", "client_version=2.0.0"} {
				next := requestModelsCatalog(t, handler, query)
				if !bytes.Equal(next.Body.Bytes(), first.Body.Bytes()) || next.Header().Get("ETag") != tc.etag {
					t.Fatalf("query %q returned ETag %q body %s, want ETag %q body %s", query, next.Header().Get("ETag"), next.Body, tc.etag, first.Body)
				}
			}
			if want := []string{""}; !reflect.DeepEqual(queries, want) {
				t.Fatalf("upstream queries within the TTL = %q, want %q", queries, want)
			}

			now = now.Add(modelsCacheTTL + time.Nanosecond)
			refreshed := requestModelsCatalog(t, handler, "client_version=1.0.0")
			if !bytes.Equal(refreshed.Body.Bytes(), first.Body.Bytes()) {
				t.Fatalf("refreshed body = %s, want %s", refreshed.Body, first.Body)
			}
			if want := []string{"", ""}; !reflect.DeepEqual(queries, want) {
				t.Fatalf("upstream queries after the TTL = %q, want %q", queries, want)
			}
			if want := []string{"", tc.etag}; !reflect.DeepEqual(validators, want) {
				t.Fatalf("upstream If-None-Match = %q, want %q", validators, want)
			}
		})
	}
}

func TestHandleModels_ClientVersionForwardingFollowsProviderScope(t *testing.T) {
	codexHome := t.TempDir()
	writeTestOpenAICodexAuth(t, codexHome, testOpenAICodexTokens(t, time.Now().Add(time.Hour), "acct-123", false, "refresh-token"))
	t.Setenv("CODEX_HOME", codexHome)
	t.Setenv("TEST_AZURE_API_KEY", "azure-test-key")

	copilot := ProviderConfig{ID: "copilot", Type: "copilot", Default: true}
	codex := ProviderConfig{ID: "peer", Type: "openai-codex"}
	excludedCodex := codex
	excludedCodex.IncludeModels = []string{"peer-model"}
	generic := ProviderConfig{ID: "peer", Type: "openai-compatible", AuthType: "none", ModelDiscovery: "openai"}
	static := ProviderConfig{ID: "peer", Type: "openai-compatible", AuthType: "none", ModelDiscovery: "static", Models: []ProviderModelConfig{{PublicID: "peer-model"}}}
	azure := ProviderConfig{ID: "peer", Type: "azure-openai", Default: true, APIKeyEnv: "TEST_AZURE_API_KEY", Models: []ProviderModelConfig{{PublicID: "peer-model", Deployment: "peer-model"}}}
	const defaultCodexQuery = "client_version=" + defaultOpenAICodexClientVersion

	for _, tc := range []struct {
		name        string
		providers   []ProviderConfig
		allowed     []string
		query       string
		wantCopilot []string
		wantPeer    []string
	}{
		{name: "copilot", providers: []ProviderConfig{copilot}, query: "client_version=x", wantCopilot: []string{""}},
		{name: "copilot and static provider", providers: []ProviderConfig{copilot, static}, query: "client_version=x", wantCopilot: []string{""}},
		{name: "azure only", providers: []ProviderConfig{azure}, query: "client_version=x", wantPeer: []string{""}},
		{name: "codex outside the allowed scope", providers: []ProviderConfig{copilot, excludedCodex}, allowed: []string{"model-a"}, query: "client_version=x", wantCopilot: []string{""}},
		{name: "copilot and codex", providers: []ProviderConfig{copilot, codex}, query: "client_version=x", wantCopilot: []string{"", "client_version=x"}, wantPeer: []string{defaultCodexQuery, "client_version=x"}},
		{name: "copilot and generic discovery", providers: []ProviderConfig{copilot, generic}, query: "client_version=x", wantCopilot: []string{"", "client_version=x"}, wantPeer: []string{"", "client_version=x"}},
		{name: "mixed query", providers: []ProviderConfig{copilot}, query: "client_version=x&view=y", wantCopilot: []string{"", "client_version=x&view=y"}},
		{name: "malformed query", providers: []ProviderConfig{copilot}, query: "client_version=%zz", wantCopilot: []string{"", "client_version=%zz"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var copilotQueries, peerQueries []string
			record := func(queries *[]string, body string) *httptest.Server {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if !strings.HasSuffix(r.URL.Path, providerEndpointModels) {
						w.WriteHeader(http.StatusNotFound)
						return
					}
					*queries = append(*queries, r.URL.RawQuery)
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, body)
				}))
				t.Cleanup(server.Close)
				return server
			}
			copilotServer := record(&copilotQueries, `{"object":"list","data":[{"id":"model-a","object":"model","owned_by":"copilot"}]}`)
			peerServer := record(&peerQueries, `{"object":"list","data":[{"id":"peer-model","object":"model","owned_by":"peer"}],"models":[{"slug":"peer-model","visibility":"list","supported_in_api":true}]}`)

			providers := append([]ProviderConfig(nil), tc.providers...)
			for i := range providers {
				switch providers[i].Type {
				case "copilot":
				case "azure-openai":
					providers[i].BaseURL = peerServer.URL + "/openai/v1"
				default:
					providers[i].BaseURL = peerServer.URL
				}
			}
			handler, err := NewProxyHandler(auth.NewTestAuthenticator("test-token"), logger.NewWithWriter(logger.LevelError, io.Discard),
				WithCopilotBaseURL(copilotServer.URL), WithDeferredDynamicProviderModelValidation(true),
				WithProvidersConfig(ProvidersConfig{Providers: providers}), WithAllowedModels(tc.allowed...))
			if err != nil {
				t.Fatalf("NewProxyHandler() error = %v", err)
			}
			t.Cleanup(handler.BeginShutdown)

			requestModelsCatalog(t, handler, tc.query)
			if !reflect.DeepEqual(copilotQueries, tc.wantCopilot) {
				t.Errorf("Copilot queries = %q, want %q", copilotQueries, tc.wantCopilot)
			}
			if !reflect.DeepEqual(peerQueries, tc.wantPeer) {
				t.Errorf("peer queries = %q, want %q", peerQueries, tc.wantPeer)
			}
		})
	}
}

func TestHandleModels_ClientVersionServesStaleCanonicalCatalogOnRefreshFailure(t *testing.T) {
	var outage atomic.Bool
	var hits atomic.Int32
	handler := newTestProxyHandler(t, func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		if outage.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"model-a","object":"model","owned_by":"copilot"}]}`)
	})
	handler.maxRetries = 1
	now := time.Now()
	handler.models.now = func() time.Time { return now }

	seed := requestModelsCatalog(t, handler, "")
	now = now.Add(modelsCacheTTL + time.Nanosecond)
	outage.Store(true)
	stale := requestModelsCatalog(t, handler, "client_version=x")
	if !bytes.Equal(stale.Body.Bytes(), seed.Body.Bytes()) {
		t.Fatalf("stale body = %s, want %s", stale.Body, seed.Body)
	}
	if got := hits.Load(); got != 2 {
		t.Fatalf("upstream hits = %d, want seed plus one failed refresh", got)
	}
}
