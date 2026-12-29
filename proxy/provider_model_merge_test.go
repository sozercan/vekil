package proxy

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sozercan/vekil/auth"
	"github.com/sozercan/vekil/logger"
	"gopkg.in/yaml.v3"
)

func TestMergeDiscoveredProviderModelsWithStaticConfigPerCatalog(t *testing.T) {
	provider := &providerRuntime{
		id: "dynamic", kind: providerTypeOpenAICompatible,
		staticOrder: []string{"z", "hidden", "a"},
		staticConfigs: map[string]ProviderModelConfig{
			"z":      {PublicID: "z", Deployment: "shared"},
			"hidden": {PublicID: "hidden", Deployment: "shared"},
			"a":      {PublicID: "a", Deployment: "shared"},
		},
		excludeModels: map[string]struct{}{"shared": {}, "hidden": {}},
	}
	catalog := []providerModel{
		{publicID: "a", upstreamModel: "a", vendor: "fallback"},
		{publicID: "other", upstreamModel: "other", vendor: "original"},
		{publicID: "shared", upstreamModel: "shared", vendor: "first"},
		{publicID: "shared", upstreamModel: "shared", vendor: "second"},
		{publicID: "z", upstreamModel: "z", vendor: "reserved"},
	}
	check := func(discovered []providerModel, want ...string) {
		t.Helper()
		var got []string
		for _, m := range mergeDiscoveredProviderModelsWithStaticConfig(provider, discovered) {
			got = append(got, m.publicID+"="+m.upstreamModel+":"+m.vendor)
		}
		if !slices.Equal(got, want) {
			t.Errorf("merged models = %v, want %v", got, want)
		}
	}
	check(catalog, "other=other:original", "z=shared:first", "a=shared:first", "z=shared:second", "a=shared:second")
	check(catalog[:2], "a=shared:fallback", "other=other:original")
}

func BenchmarkDynamicProviderModelCatalog(b *testing.B) {
	for _, size := range []struct{ models, aliases int }{{32, 4}, {512, 0}, {512, 8}, {2048, 32}} {
		b.Run(fmt.Sprintf("models=%d/aliases=%d", size.models, size.aliases), func(b *testing.B) {
			cfg := ProviderConfig{
				ID: "local", Type: "openai-compatible", Default: true, BaseURL: "http://local/v1",
				AuthType: "none", ModelDiscovery: "openai", ExcludeModels: []string{"retired-model"},
			}
			modelID := func(i int) string { return fmt.Sprintf("model-chat-%05d", i) }
			rows := make([]string, size.models)
			for i := range rows {
				rows[i] = fmt.Sprintf(`{"created":1731111111,"id":%q,"object":"model","owned_by":"provider"}`, modelID(i))
			}
			body := `{"data":[` + strings.Join(rows, ",") + `],"object":"list"}`
			for i := range size.aliases {
				cfg.Models = append(cfg.Models, ProviderModelConfig{
					PublicID: fmt.Sprintf("alias-%05d", i), Deployment: modelID((2*i + 1) * size.models / (2 * size.aliases)),
					Endpoints: []string{providerEndpointChatCompletions},
				})
			}
			data, err := yaml.Marshal(ProvidersConfig{SchemaVersion: 2, Providers: []ProviderConfig{cfg}})
			if err != nil {
				b.Fatal(err)
			}
			path := filepath.Join(b.TempDir(), "providers.yaml")
			if err := os.WriteFile(path, data, 0600); err != nil {
				b.Fatal(err)
			}
			transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				return &http.Response{Request: req, StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			start := func(b *testing.B) *ProxyHandler {
				providers, err := LoadProvidersConfigFile(path)
				if err != nil {
					b.Fatal(err)
				}
				h, err := NewProxyHandler(auth.NewTestAuthenticator("test"), logger.NewWithWriter(logger.LevelError, io.Discard),
					WithProvidersConfig(providers), WithDeferredDynamicProviderModelValidation(true),
					WithStateBindingsConfig(StateBindingsConfig{Mode: "memory"}), func(h *ProxyHandler) { h.client.Transport = transport })
				if err != nil {
					b.Fatal(err)
				}
				if err := h.ValidateDynamicProviderModels(b.Context()); err != nil {
					b.Fatal(err)
				}
				return h
			}
			stop := func(b *testing.B, h *ProxyHandler) {
				h.BeginShutdown()
				if err := h.WaitLifecycleWorkers(b.Context()); err != nil {
					b.Fatal(err)
				}
			}
			b.Run("Startup", func(b *testing.B) {
				for b.Loop() {
					stop(b, start(b))
				}
			})
			b.Run("Refresh", func(b *testing.B) {
				h := start(b)
				defer stop(b, h)
				for b.Loop() {
					if _, _, err := h.buildMergedModelsEntry(b.Context(), "", nil); err != nil {
						b.Fatal(err)
					}
				}
			})
			b.Run("Merge", func(b *testing.B) {
				provider, err := buildProviderRuntime(cfg, "", nil)
				if err != nil {
					b.Fatal(err)
				}
				discovered, err := decodeProviderModelsFromBody(provider, []byte(body))
				if err != nil {
					b.Fatal(err)
				}
				for b.Loop() {
					if got := mergeDiscoveredProviderModelsWithStaticConfig(provider, discovered); len(got) != size.models {
						b.Fatalf("got %d models, want %d", len(got), size.models)
					}
				}
			})
		})
	}
}
