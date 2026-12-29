package proxy

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sozercan/vekil/auth"
	"github.com/sozercan/vekil/logger"
	"gopkg.in/yaml.v3"
)

func startupProvider(id string, models ...ProviderModelConfig) ProviderConfig {
	return ProviderConfig{
		ID: id, Type: "openai-compatible", BaseURL: "http://127.0.0.1:9/v1",
		AuthType: "none", ModelDiscovery: "static", Models: models,
	}
}

func TestProviderStartupStaticCatalog(t *testing.T) {
	const first = "claude-sonnet-4-5-20260101"
	const second = "claude-sonnet-4-5-20260202"
	for _, discovery := range []string{"static", "openai"} {
		t.Run(discovery, func(t *testing.T) {
			z := startupProvider("z",
				ProviderModelConfig{PublicID: "shared"},
				ProviderModelConfig{PublicID: first},
				ProviderModelConfig{PublicID: "another"},
			)
			z.Default = true
			z.ExcludeModels = []string{"shared"}
			a := startupProvider("a",
				ProviderModelConfig{PublicID: second},
				ProviderModelConfig{PublicID: "shared", Deployment: "internal", Name: "Custom"},
				ProviderModelConfig{PublicID: "ignored"},
			)
			a.ModelDiscovery = discovery
			a.IncludeModels = []string{"shared", second}
			cfg := ProvidersConfig{Providers: []ProviderConfig{z, a}}
			h := &ProxyHandler{}
			setup, err := h.buildConfiguredProviderSetupWithDynamicValidation(t.Context(), cfg, discovery == "static")
			if err != nil {
				t.Fatal(err)
			}
			var ids []string
			for _, route := range setup.routes.load().legacyOrder {
				ids = append(ids, route.public.id)
			}
			if want := []string{first, "another", second, "shared"}; !slices.Equal(ids, want) {
				t.Fatalf("catalog order = %v, want %v", ids, want)
			}
			assertLegacyAliasProvider(t, setup, "claude-sonnet-4.5", "z", 0)
			model, ok := setup.lookupModel("shared")
			if !ok || model.providerID != "a" || model.upstreamModel != "internal" || !strings.Contains(string(model.raw), `"name":"Custom"`) {
				t.Fatalf("shared model = %+v, ok=%v", model, ok)
			}

			cfg.Providers = append(cfg.Providers, startupProvider("b", ProviderModelConfig{PublicID: "another"}))
			_, err = h.buildConfiguredProviderSetupWithDynamicValidation(t.Context(), cfg, discovery == "static")
			if err == nil || !strings.Contains(err.Error(), `model "another" is exposed by both provider "z" and provider "b"`) {
				t.Fatalf("expected exact ID collision, got %v", err)
			}

			cfg.SchemaVersion = 2
			_, err = h.buildConfiguredProviderSetupWithDynamicValidation(t.Context(), cfg, discovery == "static")
			if err == nil || !strings.Contains(err.Error(), "providers[1].models[0].public_id") || !strings.Contains(err.Error(), "claude-sonnet-4.5") {
				t.Fatalf("expected strict alias collision, got %v", err)
			}
		})
	}
}

func BenchmarkStaticProviderStartup(b *testing.B) {
	for _, tc := range []struct{ models, providers int }{{1, 1}, {16, 2}, {1024, 1}, {1024, 32}, {1024, 128}} {
		b.Run(fmt.Sprintf("models=%d/providers=%d", tc.models, tc.providers), func(b *testing.B) {
			cfg := ProvidersConfig{SchemaVersion: 2}
			for p := range tc.providers {
				provider := startupProvider(fmt.Sprintf("local-%d", p))
				provider.Default = p == 0
				for i := p * tc.models / tc.providers; i < (p+1)*tc.models/tc.providers; i++ {
					provider.Models = append(provider.Models, ProviderModelConfig{
						PublicID: fmt.Sprintf("model-chat-%05d", i), Deployment: fmt.Sprintf("deployment-%05d", i),
						Endpoints: []string{providerEndpointChatCompletions},
					})
				}
				cfg.Providers = append(cfg.Providers, provider)
			}
			raw, err := yaml.Marshal(cfg)
			if err != nil {
				b.Fatal(err)
			}
			path := filepath.Join(b.TempDir(), "providers.yaml")
			if err := os.WriteFile(path, raw, 0600); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			for b.Loop() {
				loaded, err := LoadProvidersConfigFile(path)
				if err != nil {
					b.Fatal(err)
				}
				h, err := NewProxyHandler(
					auth.NewTestAuthenticator("test"), logger.NewWithWriter(logger.LevelError, io.Discard),
					WithProvidersConfig(loaded), WithStateBindingsConfig(StateBindingsConfig{Mode: "memory"}),
				)
				if err != nil {
					b.Fatal(err)
				}
				h.BeginShutdown()
				if err := h.WaitLifecycleWorkers(b.Context()); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
