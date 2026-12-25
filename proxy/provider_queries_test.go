package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/sozercan/vekil/auth"
	"github.com/sozercan/vekil/logger"
)

type providerFleet struct {
	mu       sync.Mutex
	requests map[string]int
	inFlight int
	peak     int
	respond  func(ctx context.Context, provider string) (string, error)
}

func (f *providerFleet) RoundTrip(req *http.Request) (*http.Response, error) {
	provider := req.URL.Hostname()
	f.mu.Lock()
	f.requests[provider]++
	f.inFlight++
	f.peak = max(f.peak, f.inFlight)
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		f.inFlight--
		f.mu.Unlock()
	}()
	body, err := f.respond(req.Context(), provider)
	if err != nil {
		return nil, err
	}
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
}

func (f *providerFleet) counts() (requests map[string]int, inFlight, peak int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests, f.inFlight, f.peak
}

func waitForProvider(ctx context.Context, delay time.Duration) error {
	select {
	case <-time.After(delay):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func providerIndex(provider string) int {
	var index int
	_, _ = fmt.Sscanf(provider, "p%d", &index)
	return index
}

func singleModelCatalog(id string) string {
	return fmt.Sprintf(`{"object":"list","data":[{"id":%q,"object":"model"}]}`, id)
}

func newProviderFleetHandler(tb testing.TB, count int, respond func(context.Context, string) (string, error), options ...Option) (*ProxyHandler, *providerFleet) {
	tb.Helper()
	providers := make([]ProviderConfig, count)
	for i := range providers {
		id := fmt.Sprintf("p%d", i)
		providers[i] = ProviderConfig{ID: id, Type: "openai-compatible", Default: i == 0, BaseURL: "http://" + id, AuthType: "none", ModelDiscovery: "openai"}
	}
	fleet := &providerFleet{requests: make(map[string]int), respond: respond}
	options = append([]Option{
		WithProvidersConfig(ProvidersConfig{Providers: providers}),
		WithDeferredDynamicProviderModelValidation(true),
		func(h *ProxyHandler) { h.client = &http.Client{Transport: fleet} },
	}, options...)
	h, err := NewProxyHandler(auth.NewTestAuthenticator("test"), logger.NewWithWriter(logger.LevelError, io.Discard), options...)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(h.BeginShutdown)
	return h, fleet
}

type providerQueryPath struct {
	name string
	run  func(context.Context, *ProxyHandler) (output string, err error)
}

func providerQueryPaths() []providerQueryPath {
	serve := func(target string, handle func(*ProxyHandler) http.HandlerFunc) func(context.Context, *ProxyHandler) (string, error) {
		return func(ctx context.Context, h *ProxyHandler) (string, error) {
			h.dynamicProviderValidationPending.Store(false)
			recorder := httptest.NewRecorder()
			handle(h)(recorder, httptest.NewRequest(http.MethodGet, target, nil).WithContext(ctx))
			if recorder.Code != http.StatusOK {
				if _, _, err := h.canonicalModelsCacheState(time.Now()); err != nil {
					return "", err
				}
				return "", errors.New(recorder.Body.String())
			}
			return recorder.Body.String(), nil
		}
	}
	return []providerQueryPath{
		{"startup", func(ctx context.Context, h *ProxyHandler) (string, error) {
			return "", h.ValidateDynamicProviderModels(ctx)
		}},
		{"readyz", serve("/readyz", func(h *ProxyHandler) http.HandlerFunc { return h.HandleReadyz })},
		{"models", serve("/v1/models", func(h *ProxyHandler) http.HandlerFunc { return h.HandleModels })},
	}
}

func forEachProviderQueryPath(t *testing.T, test func(*testing.T, providerQueryPath)) {
	for _, path := range providerQueryPaths() {
		t.Run(path.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { test(t, path) })
		})
	}
}

func TestProviderQueriesOverlapWithinBound(t *testing.T) {
	const count, delay = 20, 200 * time.Millisecond
	forEachProviderQueryPath(t, func(t *testing.T, path providerQueryPath) {
		h, fleet := newProviderFleetHandler(t, count, func(ctx context.Context, provider string) (string, error) {
			return singleModelCatalog("model-" + provider), waitForProvider(ctx, delay)
		})
		start := time.Now()
		if _, err := path.run(t.Context(), h); err != nil {
			t.Fatal(err)
		}
		if elapsed := time.Since(start); elapsed != 3*delay {
			t.Errorf("%d providers took %v of virtual time, want %v", count, elapsed, 3*delay)
		}
		requests, inFlight, peak := fleet.counts()
		if peak != providerQueryConcurrency || inFlight != 0 || len(requests) != count {
			t.Errorf("peak %d, in flight %d, providers queried %d; want %d, 0, %d", peak, inFlight, len(requests), providerQueryConcurrency, count)
		}
		for provider, got := range requests {
			if got != 1 {
				t.Errorf("provider %s received %d requests, want 1", provider, got)
			}
		}
	})
}

func TestProviderModelsKeepConfiguredOrderWhenLaterProvidersAnswerFirst(t *testing.T) {
	const count = 12
	synctest.Test(t, func(t *testing.T) {
		h, _ := newProviderFleetHandler(t, count, func(ctx context.Context, provider string) (string, error) {
			delay := time.Duration(count-providerIndex(provider)) * time.Millisecond
			return singleModelCatalog("model-" + provider), waitForProvider(ctx, delay)
		})
		recorder := httptest.NewRecorder()
		h.HandleModels(recorder, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
		var catalog struct{ Data []struct{ ID string } }
		if err := json.Unmarshal(recorder.Body.Bytes(), &catalog); err != nil || len(catalog.Data) != count {
			t.Fatalf("catalog = %s, error = %v", recorder.Body.String(), err)
		}
		for i, model := range catalog.Data {
			if want := fmt.Sprintf("model-p%d", i); model.ID != want {
				t.Errorf("catalog[%d] = %q, want %q", i, model.ID, want)
			}
		}
	})
}

func TestProviderQueriesReportFirstConfiguredFailureAndCancelTheRest(t *testing.T) {
	const count = 20
	forEachProviderQueryPath(t, func(t *testing.T, path providerQueryPath) {
		h, fleet := newProviderFleetHandler(t, count, func(ctx context.Context, provider string) (string, error) {
			switch provider {
			case "p1":
				if err := waitForProvider(ctx, 20*time.Millisecond); err != nil {
					return "", err
				}
				return "", errors.New("refused by " + provider)
			case "p2":
				if err := waitForProvider(ctx, time.Millisecond); err != nil {
					return "", err
				}
				return "", errors.New("refused by " + provider)
			case "p3":
				<-ctx.Done()
				return "", ctx.Err()
			default:
				return singleModelCatalog("model-" + provider), waitForProvider(ctx, 10*time.Millisecond)
			}
		}, func(h *ProxyHandler) { h.maxRetries = 1 })
		start := time.Now()
		_, err := path.run(t.Context(), h)
		if err == nil || !strings.Contains(err.Error(), "refused by p1") {
			t.Fatalf("error = %v, want the failure of p1", err)
		}
		if elapsed := time.Since(start); elapsed != 20*time.Millisecond {
			t.Errorf("failure took %v of virtual time, want 20ms", elapsed)
		}
		requests, inFlight, _ := fleet.counts()
		if inFlight != 0 || len(requests) != providerQueryConcurrency {
			t.Errorf("in flight %d, providers queried %d; want 0, %d", inFlight, len(requests), providerQueryConcurrency)
		}
	})
}

func TestProviderQueriesReportFirstConfiguredCollision(t *testing.T) {
	models := []string{"unique", "early", "early", "late", "late"}
	for _, path := range providerQueryPaths() {
		if path.name == "readyz" {
			continue
		}
		t.Run(path.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h, _ := newProviderFleetHandler(t, len(models), func(ctx context.Context, provider string) (string, error) {
					index := providerIndex(provider)
					return singleModelCatalog(models[index]), waitForProvider(ctx, time.Duration(len(models)-index)*time.Millisecond)
				})
				_, err := path.run(t.Context(), h)
				if err == nil {
					t.Fatal("colliding providers were accepted")
				}
				for _, want := range []string{"early", "p1", "p2"} {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("error = %v, want it to name %q", err, want)
					}
				}
			})
		})
	}
}

func TestProviderQueriesStopWhenCallerCancels(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, fleet := newProviderFleetHandler(t, 20, func(ctx context.Context, provider string) (string, error) {
			<-ctx.Done()
			return "", ctx.Err()
		})
		ctx, cancel := context.WithCancel(t.Context())
		time.AfterFunc(time.Millisecond, cancel)
		if err := h.ValidateDynamicProviderModels(ctx); !errors.Is(err, context.Canceled) {
			t.Errorf("startup error = %v, want context.Canceled", err)
		}
		h.dynamicProviderValidationPending.Store(false)

		ctx, cancel = context.WithCancel(t.Context())
		time.AfterFunc(time.Millisecond, cancel)
		recorder := httptest.NewRecorder()
		h.HandleReadyz(recorder, httptest.NewRequest(http.MethodGet, "/readyz", nil).WithContext(ctx))
		if recorder.Body.Len() != 0 {
			t.Errorf("canceled readiness probe wrote %q", recorder.Body.String())
		}

		time.AfterFunc(time.Millisecond, h.BeginShutdown)
		recorder = httptest.NewRecorder()
		h.HandleModels(recorder, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
		if recorder.Code != http.StatusServiceUnavailable {
			t.Errorf("catalog during shutdown = %d %s, want 503", recorder.Code, recorder.Body.String())
		}
		if _, inFlight, _ := fleet.counts(); inFlight != 0 {
			t.Errorf("%d queries still in flight", inFlight)
		}
	})
}

func TestProviderQueriesRespectAllowedModels(t *testing.T) {
	forEachProviderQueryPath(t, func(t *testing.T, path providerQueryPath) {
		h, fleet := newProviderFleetHandler(t, 3, func(_ context.Context, provider string) (string, error) {
			return singleModelCatalog("model-" + provider), nil
		}, WithAllowedModels("model-p1"), func(h *ProxyHandler) {
			for i := range h.providersConfig.Providers {
				h.providersConfig.Providers[i].IncludeModels = []string{fmt.Sprintf("model-p%d", i)}
			}
		})
		output, err := path.run(t.Context(), h)
		if err != nil {
			t.Fatal(err)
		}
		if requests, _, _ := fleet.counts(); len(requests) != 1 || requests["p1"] != 1 {
			t.Errorf("requests = %v, want only p1", requests)
		}
		if path.name == "models" && !strings.Contains(output, "model-p1") {
			t.Errorf("catalog = %s, want model-p1", output)
		}
	})
}

func TestProviderQueriesShareOneCodexRefresh(t *testing.T) {
	requireOpenAICodexRefresh(t)
	fresh := testOpenAICodexJWT(t, map[string]any{"exp": time.Now().Add(time.Hour).Unix()})
	for name, status := range map[string]int{"accepted": http.StatusOK, "rejected": http.StatusUnauthorized} {
		t.Run(name, func(t *testing.T) {
			const count = 12
			var refreshes atomic.Int32
			release := make(chan struct{})
			refreshServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				refreshes.Add(1)
				select {
				case <-release:
				case <-r.Context().Done():
				}
				w.WriteHeader(status)
				_ = json.NewEncoder(w).Encode(map[string]string{"access_token": fresh, "refresh_token": "next"})
			}))
			t.Cleanup(refreshServer.Close)
			t.Setenv(openAICodexRefreshURLEnv, refreshServer.URL)
			home := t.TempDir()
			t.Setenv("CODEX_HOME", home)
			writeTestOpenAICodexAuth(t, home, testOpenAICodexTokens(t, time.Now().Add(-time.Hour), "acct", false, "old"))

			catalog := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if got := r.Header.Get("Authorization"); got != "Bearer "+fresh {
					t.Errorf("provider received stale credentials")
				}
				_, _ = fmt.Fprint(w, `{"models":[]}`)
			}))
			t.Cleanup(catalog.Close)
			providers := make([]ProviderConfig, count)
			for i := range providers {
				providers[i] = ProviderConfig{ID: fmt.Sprintf("codex-%d", i), Type: "openai-codex", Default: i == 0, BaseURL: catalog.URL}
			}
			h := newCatalogTestHandler(t, WithProvidersConfig(ProvidersConfig{Providers: providers}), WithDeferredDynamicProviderModelValidation(true))
			validated := make(chan error, 1)
			go func() { validated <- h.ValidateDynamicProviderModels(t.Context()) }()
			waitForOpenAICodexRefreshWaiters(t, h.providerSetup().defaultProvider().codexAuth, providerQueryConcurrency)
			close(release)
			err := <-validated
			if status == http.StatusOK && err != nil {
				t.Fatal(err)
			}
			if status != http.StatusOK && (err == nil || !strings.Contains(err.Error(), `"codex-0"`)) {
				t.Fatalf("error = %v, want the refresh failure of codex-0", err)
			}
			if got := refreshes.Load(); got != 1 {
				t.Errorf("token refreshes = %d, want 1", got)
			}
		})
	}
}

type countingAzureCredential struct{ calls atomic.Int32 }

func (c *countingAzureCredential) GetToken(context.Context, policy.TokenRequestOptions) (azcore.AccessToken, error) {
	c.calls.Add(1)
	return azcore.AccessToken{Token: "entra", ExpiresOn: time.Now().Add(time.Hour)}, nil
}

func TestAzureIdentityProvidersShareTokenPerScope(t *testing.T) {
	var credential countingAzureCredential
	var scopes []string
	factory := shareAzureIdentityTokenSources(func(_, scope string) (azureTokenSource, error) {
		scopes = append(scopes, scope)
		return newAzureSDKTokenSource(&credential, scope), nil
	})
	fleet := &providerFleet{requests: make(map[string]int), respond: func(context.Context, string) (string, error) {
		return `{"object":"list","data":[]}`, nil
	}}
	providers := make([]ProviderConfig, 9)
	for i := range providers {
		id := fmt.Sprintf("p%d", i)
		providers[i] = ProviderConfig{ID: id, Type: "azure-openai", Default: i == 0, BaseURL: "http://" + id + "/openai/v1", AuthMode: "azure_identity", Models: []ProviderModelConfig{{PublicID: "model-" + id}}}
	}
	providers[8].TokenScope = "https://other.example/.default"
	h := newCatalogTestHandler(t, WithProvidersConfig(ProvidersConfig{Providers: providers}), withAzureIdentityTokenSourceFactoryForTest(factory), func(h *ProxyHandler) {
		h.client = &http.Client{Transport: fleet}
	})
	recorder := httptest.NewRecorder()
	h.HandleModels(recorder, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("catalog = %d %s", recorder.Code, recorder.Body.String())
	}
	if want := []string{defaultAzureIdentityTokenScope, providers[8].TokenScope}; !slices.Equal(scopes, want) {
		t.Errorf("token source scopes = %q, want %q", scopes, want)
	}
	if got := credential.calls.Load(); got != 2 {
		t.Errorf("token acquisitions = %d, want one per scope", got)
	}
	if requests, _, _ := fleet.counts(); len(requests) != len(providers) {
		t.Errorf("providers queried = %d, want %d", len(requests), len(providers))
	}
}

func BenchmarkProviderQueries(b *testing.B) {
	for _, path := range providerQueryPaths() {
		for _, size := range []struct{ providers, models int }{{1, 100}, {5, 100}, {20, 100}, {20, 1000}} {
			b.Run(fmt.Sprintf("%s/providers=%d/models=%d", path.name, size.providers, size.models), func(b *testing.B) {
				catalogs := make(map[string]string, size.providers)
				for p := range size.providers {
					entries := make([]string, size.models)
					for m := range entries {
						entries[m] = fmt.Sprintf(`{"id":"p%d-m%d","object":"model","name":"Model","supported_endpoints":["/chat/completions"]}`, p, m)
					}
					catalogs[fmt.Sprintf("p%d", p)] = `{"object":"list","data":[` + strings.Join(entries, ",") + `]}`
				}
				h, fleet := newProviderFleetHandler(b, size.providers, func(ctx context.Context, provider string) (string, error) {
					return catalogs[provider], waitForProvider(ctx, 5*time.Millisecond)
				})
				b.ReportAllocs()
				for b.Loop() {
					h.models.mu.Lock()
					h.models.entries = nil
					h.models.mu.Unlock()
					if _, err := path.run(b.Context(), h); err != nil {
						b.Fatal(err)
					}
				}
				requests, _, peak := fleet.counts()
				total := 0
				for _, count := range requests {
					total += count
				}
				b.ReportMetric(float64(total)/float64(b.N), "requests/op")
				b.ReportMetric(float64(peak), "peak-inflight")
			})
		}
	}
}
