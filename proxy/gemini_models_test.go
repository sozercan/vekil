package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestGeminiModelsCanonicalRefresh(t *testing.T) {
	calls := 0
	h := newRoundTripTestProxyHandler(t, func(r *http.Request) (*http.Response, error) {
		calls++
		if r.URL.Path != "/models" || r.URL.RawQuery != "" {
			t.Errorf("unexpected discovery URL %s", r.URL)
		}
		if calls >= 3 && r.Header.Get("If-None-Match") != `"v1"` {
			t.Errorf("missing validator on discovery %d", calls)
		}
		resp := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: http.NoBody}
		switch calls {
		case 1, 4:
			return nil, io.ErrUnexpectedEOF
		case 2:
			resp.Header.Set("ETag", `"v1"`)
			resp.Body = io.NopCloser(strings.NewReader(`{"data":[{"id":"old"}]}`))
		case 3:
			resp.StatusCode = http.StatusNotModified
		case 5:
			resp.Body = io.NopCloser(strings.NewReader(`{"data":[{"id":"new"}]}`))
		default:
			t.Errorf("unexpected discovery %d", calls)
		}
		return resp, nil
	})
	h.maxRetries = 1
	now := time.Now()
	h.models.now = func() time.Time { return now }
	request := func(id string, want int) string {
		t.Helper()
		w := httptest.NewRecorder()
		if id == "" {
			h.HandleGeminiListModels(w, httptest.NewRequest(http.MethodGet, "/models", nil))
		} else {
			h.HandleGeminiGetModel(w, httptest.NewRequest(http.MethodGet, "/models/"+id, nil))
		}
		if w.Code != want {
			t.Fatalf("request %q: status %d, want %d: %s", id, w.Code, want, w.Body)
		}
		return w.Body.String()
	}
	request("", 500)
	request("old", 500)
	now = now.Add(modelsCacheFailureBackoff)
	requestModelsCatalog(t, h, "client_version=1")
	request("new", 404)
	old := request("", 200)
	first := h.models.entries[""].gemini()
	now = now.Add(modelsCacheTTL)
	if got := request("", 200); got != old || h.models.entries[""].gemini() != first {
		t.Fatalf("304 did not reuse the catalog: %s", got)
	}
	now = now.Add(modelsCacheTTL)
	request("old", 200)
	if got := request("", 200); got != old || calls != 4 {
		t.Fatalf("stale fallback: %s after %d discoveries", got, calls)
	}
	now = now.Add(modelsCacheFailureBackoff)
	requestModelsCatalog(t, h, "client_version=2")
	request("new", 200)
	request("old", 404)
	if got := request("", 200); got != strings.ReplaceAll(old, "old", "new") || calls != 5 {
		t.Fatalf("replacement catalog: %s after %d discoveries", got, calls)
	}
}

func TestGeminiModelsConcurrentFirstUsePreservesAliasOrder(t *testing.T) {
	h := newTestProxyHandler(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"data":[{"id":"gemini-2.5-flash","name":" A & B "},{"id":"alpha"}]}`)
	})
	requestModelsCatalog(t, h, "")
	const first = `{"name":"models/gemini-2.5-flash","displayName":"A \u0026 B","description":"A \u0026 B","supportedGenerationMethods":["generateContent","streamGenerateContent","countTokens"]}`
	const second = `{"name":"models/alpha","displayName":"alpha","description":"alpha","supportedGenerationMethods":["generateContent","streamGenerateContent","countTokens"]}`
	start := make(chan struct{})
	var wg sync.WaitGroup
	for range 8 {
		for _, tc := range []struct {
			path   string
			handle http.HandlerFunc
			want   string
		}{
			{"/v1beta/models", h.HandleGeminiListModels, `{"models":[` + first + `,` + second + `]}`},
			{"/models/gemini-3-flash-preview", h.HandleGeminiGetModel, first},
			{"/v1/models/models/chat-compression-3-flash", h.HandleGeminiGetModel, first},
		} {
			wg.Go(func() {
				w := httptest.NewRecorder()
				<-start
				tc.handle(w, httptest.NewRequest(http.MethodGet, tc.path, nil))
				if w.Code != 200 || w.Header().Get("Content-Type") != "application/json" || w.Body.String() != tc.want+"\n" {
					t.Errorf("%s: %d %v %s", tc.path, w.Code, w.Header(), w.Body)
				}
			})
		}
	}
	close(start)
	wg.Wait()
}

func TestGeminiModelsExcludePoliciesAcrossRefresh(t *testing.T) {
	upstream := newCopilotResponsesPolicyUpstream(t, policyClassifierSignals{})
	h := newCatalogTestHandler(t, WithCopilotBaseURL(upstream.server.URL), WithProvidersConfig(directCopilotResponsesPolicyConfig(policyConfigModeEnforce)))
	now := time.Now()
	h.models.now = func() time.Time { return now }
	for range 2 {
		canonical := requestModelsCatalog(t, h, "")
		if !strings.Contains(canonical.Body.String(), `"id":"gpt-5.6-semantic"`) {
			t.Fatal("policy missing from canonical catalog")
		}
		list := httptest.NewRecorder()
		h.HandleGeminiListModels(list, httptest.NewRequest(http.MethodGet, "/models", nil))
		if list.Code != 200 || strings.Contains(list.Body.String(), "gpt-5.6-semantic") {
			t.Fatalf("Gemini list: %d %s", list.Code, list.Body)
		}
		get := httptest.NewRecorder()
		h.HandleGeminiGetModel(get, httptest.NewRequest(http.MethodGet, "/models/gpt-5.6-semantic", nil))
		if get.Code != http.StatusNotFound {
			t.Fatalf("Gemini policy lookup: %d %s", get.Code, get.Body)
		}
		now = now.Add(modelsCacheTTL)
	}
}
