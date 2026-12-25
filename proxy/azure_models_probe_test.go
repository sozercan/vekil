package proxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sozercan/vekil/auth"
	"github.com/sozercan/vekil/logger"
)

func newAzureModelsProbeHandler(t *testing.T, azureStatus int, tokenSource azureTokenSource, azureModels ...ProviderModelConfig) (*ProxyHandler, *atomic.Int32) {
	t.Helper()
	copilot := newAuxiliaryCopilotCatalog(t)
	azureGETs := &atomic.Int32{}
	azure := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/openai/v1/models" {
			t.Errorf("Azure request = %s %s, want GET /openai/v1/models", r.Method, r.URL.Path)
		}
		azureGETs.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(azureStatus)
		_, _ = io.WriteString(w, `{"object":"list","data":[]}`)
	}))
	t.Cleanup(azure.Close)

	config := ProvidersConfig{
		SchemaVersion: ProvidersConfigSchemaVersion2,
		StateBindings: &StateBindingsConfig{Mode: "memory"},
		Providers:     []ProviderConfig{{ID: "copilot", Type: "copilot", Default: true}},
	}
	for _, id := range []string{"azure-a", "azure-b"} {
		config.Providers = append(config.Providers, ProviderConfig{
			ID: id, Type: "azure-openai", BaseURL: azure.URL + "/openai/v1", AuthMode: "azure_identity",
		})
		config.ModelRoutes = append(config.ModelRoutes, ModelRouteConfig{
			ID:        id + "-route",
			PublicID:  id + "-model",
			Endpoints: []string{providerEndpointResponses},
			Targets:   []ModelRouteTargetConfig{{ID: id + "-target", Provider: id, UpstreamModel: "deployment"}},
		})
	}
	config.Providers[1].Models = azureModels

	h, err := NewProxyHandler(
		auth.NewTestAuthenticator("test-token"),
		logger.NewWithWriter(logger.LevelError, io.Discard),
		WithCopilotBaseURL(copilot.URL),
		WithDeferredDynamicProviderModelValidation(true),
		WithProvidersConfig(config),
		withAzureIdentityTokenSourceFactoryForTest(func(string, string) (azureTokenSource, error) {
			return tokenSource, nil
		}),
	)
	if err != nil {
		t.Fatalf("NewProxyHandler() error = %v", err)
	}
	t.Cleanup(h.BeginShutdown)
	h.retryBaseDelay = time.Millisecond
	return h, azureGETs
}

func TestHandleModelsSkipsAzureProbeForRouteOnlyProviders(t *testing.T) {
	static := ProviderModelConfig{PublicID: "azure-static", Deployment: "static-deployment", Endpoints: []string{providerEndpointResponses}}
	for _, tc := range []struct {
		name        string
		azureStatus int
		tokenErr    error
		models      []ProviderModelConfig
		wantGETs    int32
	}{
		{name: "route-only", azureStatus: http.StatusOK},
		{name: "route-only upstream unavailable", azureStatus: http.StatusServiceUnavailable},
		{name: "route-only token unavailable", azureStatus: http.StatusOK, tokenErr: errors.New("identity unavailable")},
		{name: "configured models", azureStatus: http.StatusOK, models: []ProviderModelConfig{static}, wantGETs: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tokenSource := &staticAzureTokenSource{token: "entra-token", err: tc.tokenErr}
			h, azureGETs := newAzureModelsProbeHandler(t, tc.azureStatus, tokenSource, tc.models...)

			recorder := httptest.NewRecorder()
			h.HandleModels(recorder, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
			if recorder.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200: %s", recorder.Code, recorder.Body.String())
			}
			wantIDs := []string{"azure-a-model", "azure-b-model", "claude-opus-5.5"}
			for _, model := range tc.models {
				wantIDs = append(wantIDs, model.PublicID)
			}
			for _, id := range wantIDs {
				if !strings.Contains(recorder.Body.String(), fmt.Sprintf(`"id":%q`, id)) {
					t.Errorf("/v1/models is missing %q: %s", id, recorder.Body.String())
				}
			}
			if got := azureGETs.Load(); got != tc.wantGETs {
				t.Errorf("Azure /models requests = %d, want %d", got, tc.wantGETs)
			}
			if got := tokenSource.calls.Load(); got != 2 {
				t.Errorf("token source calls = %d, want one per Azure provider", got)
			}
		})
	}
}

func TestFetchProviderModelsRouteOnlyAzurePropagatesCancellation(t *testing.T) {
	for _, duringToken := range []bool{false, true} {
		t.Run(fmt.Sprintf("during token=%t", duringToken), func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			h, azureGETs := newAzureModelsProbeHandler(t, http.StatusOK, azureRetryTokenSourceFunc(func(ctx context.Context) (string, error) {
				cancel()
				return "", ctx.Err()
			}))
			if !duringToken {
				cancel()
			}

			_, err := h.fetchProviderModels(ctx, h.providerSetup().providerByID("azure-a"), "", "")
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("fetchProviderModels() error = %v, want context.Canceled", err)
			}
			if got := azureGETs.Load(); got != 0 {
				t.Fatalf("Azure /models requests = %d, want 0", got)
			}
		})
	}
}
