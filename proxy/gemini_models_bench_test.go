package proxy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sozercan/vekil/auth"
)

func BenchmarkGeminiModels(b *testing.B) {
	for _, n := range []int{32, 2048} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			var calls atomic.Int64
			h := newGeminiModelsBenchmarkHandler(b, n, &calls)
			defer h.BeginShutdown()
			now := time.Now()
			h.models.now = func() time.Time { return now }
			for _, tc := range []struct {
				name, path string
				handle     http.HandlerFunc
				status     int
				refresh    bool
			}{
				{"List", "/models", h.HandleGeminiListModels, 200, false},
				{"GetLast", fmt.Sprintf("/models/model-chat-%05d", n-1), h.HandleGeminiGetModel, 200, false},
				{"Missing", "/models/not-listed", h.HandleGeminiGetModel, 404, false},
				{"ClientVersion", "/v1/models?client_version=1", h.HandleModels, 200, false},
				{"RefreshList", "/models", h.HandleGeminiListModels, 200, true},
			} {
				b.Run(tc.name, func(b *testing.B) {
					req := httptest.NewRequest(http.MethodGet, tc.path, nil)
					warm := httptest.NewRecorder()
					tc.handle(warm, req)
					before := calls.Load()
					b.ReportAllocs()
					for b.Loop() {
						if tc.refresh {
							now = now.Add(modelsCacheTTL)
						}
						w := httptest.NewRecorder()
						tc.handle(w, req)
						if w.Code != tc.status || w.Body.Len() != warm.Body.Len() {
							b.Fatalf("status %d, body length %d", w.Code, w.Body.Len())
						}
					}
					want := int64(0)
					if tc.refresh {
						want = int64(b.N)
					}
					if got := calls.Load() - before; got != want {
						b.Fatalf("discovery requests = %d, want %d", got, want)
					}
					b.ReportMetric(float64(warm.Body.Len()), "response-B")
				})
			}
		})
	}
}

func newGeminiModelsBenchmarkHandler(b *testing.B, n int, calls *atomic.Int64) *ProxyHandler {
	b.Helper()
	fixture, err := os.ReadFile("testdata/codex_models_upstream.json")
	if err != nil {
		b.Fatal(err)
	}
	var catalog struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(fixture, &catalog); err != nil {
		b.Fatal(err)
	}
	rows := make([]map[string]any, n)
	for i := range rows {
		rows[i] = maps.Clone(catalog.Data[i%len(catalog.Data)])
		rows[i]["id"] = fmt.Sprintf("model-chat-%05d", i)
	}
	body, err := json.Marshal(map[string]any{"object": "list", "data": rows})
	if err != nil {
		b.Fatal(err)
	}
	h, err := NewProxyHandler(auth.NewTestAuthenticator("fixture-token"), nil, func(h *ProxyHandler) {
		h.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			data := body
			switch r.URL.Path {
			case copilotEndpointMeta:
				data = []byte(`{"auto":{"tiers":[]}}`)
			case providerEndpointModels:
				calls.Add(1)
			default:
				return nil, fmt.Errorf("unexpected path %s", r.URL.Path)
			}
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(data))}, nil
		})
	})
	if err != nil {
		b.Fatal(err)
	}
	return h
}
