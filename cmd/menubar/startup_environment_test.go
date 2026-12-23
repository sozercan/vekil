package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/sozercan/vekil/auth"
	"github.com/sozercan/vekil/logger"
	"github.com/sozercan/vekil/proxy"
	"github.com/sozercan/vekil/server"
)

func quietMenubarLog(t *testing.T) {
	t.Helper()
	previous := log
	log = logger.NewWithWriter(logger.LevelError, io.Discard)
	t.Cleanup(func() { log = previous })
}

func TestMenubarStartupCanBeCanceledDuringProviderDiscovery(t *testing.T) {
	quietMenubarLog(t)
	requested := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		close(requested)
		<-r.Context().Done()
	}))
	defer upstream.Close()
	cfg := proxy.ProvidersConfig{Providers: []proxy.ProviderConfig{{
		ID: "local", Type: "openai-compatible", Default: true, BaseURL: upstream.URL, AuthType: "none", ModelDiscovery: "openai", IncludeModels: []string{"m"},
	}}}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan proxyStartResult, 1)
	go func() {
		done <- runProxyStartupAt(ctx, auth.NewTestAuthenticator("test-token"), cfg, nil, "127.0.0.1", "0")
	}()
	select {
	case <-requested:
	case <-time.After(5 * time.Second):
		t.Fatal("provider discovery never started")
	}
	cancel()
	select {
	case result := <-done:
		if !errors.Is(result.err, context.Canceled) {
			t.Fatalf("startup error = %v, want context canceled", result.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("startup ignored cancellation during provider discovery")
	}
}

func TestMenubarHonorsResponsesWebSocketEnvironment(t *testing.T) {
	quietMenubarLog(t)
	cfg := proxy.ProvidersConfig{Providers: []proxy.ProviderConfig{{
		ID: "local", Type: "openai-compatible", Default: true, BaseURL: "http://127.0.0.1:9", AuthType: "none", ModelDiscovery: "static",
		Models: []proxy.ProviderModelConfig{{PublicID: "m", Endpoints: []string{"/responses"}}},
	}}}
	for _, enabled := range []string{"", "true"} {
		t.Run("RESPONSES_WS_ENABLED="+enabled, func(t *testing.T) {
			t.Setenv("RESPONSES_WS_ENABLED", enabled)
			result := runProxyStartupAt(t.Context(), auth.NewTestAuthenticator("test-token"), cfg, nil, "127.0.0.1", "0")
			if result.err != nil {
				t.Fatal(result.err)
			}
			srv := result.server.(*server.Server)
			t.Cleanup(func() { _ = stopMenubarProxyServer(srv, 5*time.Second) })
			conn, resp, err := websocket.DefaultDialer.DialContext(t.Context(), "ws://"+srv.Addr()+"/v1/responses", nil)
			if resp != nil && resp.Body != nil {
				_ = resp.Body.Close()
			}
			if conn != nil {
				_ = conn.Close()
			}
			if connected := err == nil; connected != (enabled == "true") {
				t.Fatalf("websocket connected = %v, err = %v", connected, err)
			}
		})
	}
}
