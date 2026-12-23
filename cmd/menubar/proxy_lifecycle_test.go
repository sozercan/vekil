package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/sozercan/vekil/auth"
	"github.com/sozercan/vekil/logger"
	"github.com/sozercan/vekil/proxy"
	"github.com/sozercan/vekil/server"
)

type fakeMenubarProxyServer struct {
	mu          sync.Mutex
	running     bool
	usesCopilot bool
}

func (s *fakeMenubarProxyServer) Start() error { return nil }

func (s *fakeMenubarProxyServer) Done() <-chan error { return nil }

func (s *fakeMenubarProxyServer) UsesCopilot() bool { return s.usesCopilot }

func (s *fakeMenubarProxyServer) ValidateDynamicProviderModels(context.Context) error { return nil }

func (s *fakeMenubarProxyServer) InitializePolicyRouting(context.Context) error { return nil }

func (s *fakeMenubarProxyServer) Stop(context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.running = false
	return nil
}

func (s *fakeMenubarProxyServer) IsRunning() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.running
}

func TestMenubarProxyLifecycleCancelStartup(t *testing.T) {
	var lifecycle menubarProxyLifecycle
	ctx, generation, ok := lifecycle.beginStartup(t.Context())
	if !ok {
		t.Fatal("beginStartup() = false, want true")
	}
	checkTrayStatus(t, &lifecycle, trayStarting)

	if !lifecycle.cancelStartup(false) {
		t.Fatal("cancelStartup() = false, want true")
	}
	checkTrayStatus(t, &lifecycle, trayStopping)
	select {
	case <-ctx.Done():
	case <-t.Context().Done():
		t.Fatal("startup context was not canceled")
	}
	if got, restart := lifecycle.finishStartup(generation, &fakeMenubarProxyServer{running: true}); got != proxyStartupCanceled || restart {
		t.Fatalf("finishStartup() = (%v, %v), want (canceled, false)", got, restart)
	}
	if lifecycle.isRunning() {
		t.Fatal("canceled startup published a running server")
	}
}

func TestMenubarProxyLifecycleUsesPublishedServerScope(t *testing.T) {
	var lifecycle menubarProxyLifecycle
	_, generation, ok := lifecycle.beginStartup(t.Context())
	if !ok {
		t.Fatal("beginStartup() = false, want true")
	}
	server := &fakeMenubarProxyServer{running: true, usesCopilot: true}
	if got, restart := lifecycle.finishStartup(generation, server); got != proxyStartupCurrent || restart {
		t.Fatalf("finishStartup() = (%v, %v), want (current, false)", got, restart)
	}
	if !lifecycle.usesCopilot() {
		t.Fatal("usesCopilot() = false, want published server scope")
	}
	server.usesCopilot = false
	if lifecycle.usesCopilot() {
		t.Fatal("usesCopilot() = true after runtime scope changed")
	}
}

func TestMenubarProxyLifecycleCanceledStartupBlocksReplacementUntilCleanup(t *testing.T) {
	var lifecycle menubarProxyLifecycle
	firstCtx, firstGeneration, ok := lifecycle.beginStartup(t.Context())
	if !ok {
		t.Fatal("first beginStartup() = false, want true")
	}
	if !lifecycle.cancelStartup(true) {
		t.Fatal("cancelStartup() = false, want true")
	}
	if _, _, ok := lifecycle.beginStartup(t.Context()); ok {
		t.Fatal("replacement startup began before canceled listener cleanup")
	}
	select {
	case <-firstCtx.Done():
	case <-t.Context().Done():
		t.Fatal("startup context was not canceled")
	}

	if got, restart := lifecycle.finishStartup(firstGeneration, &fakeMenubarProxyServer{running: true}); got != proxyStartupCanceled || !restart {
		t.Fatalf("first finishStartup() = (%v, %v), want (canceled, true)", got, restart)
	}
	if lifecycle.isRunning() {
		t.Fatal("canceled startup published a running server")
	}

	_, secondGeneration, ok := lifecycle.beginStartup(t.Context())
	if !ok {
		t.Fatal("replacement beginStartup() = false after cleanup, want true")
	}
	second := &fakeMenubarProxyServer{running: true}
	if got, restart := lifecycle.finishStartup(secondGeneration, second); got != proxyStartupCurrent || restart {
		t.Fatalf("second finishStartup() = (%v, %v), want (current, false)", got, restart)
	}
	if !lifecycle.isRunning() {
		t.Fatal("current startup did not publish the running server")
	}
	if got := lifecycle.beginStop(nil); got != second {
		t.Fatalf("beginStop(nil) = %p, want %p", got, second)
	}
	lifecycle.finishStop()
}

func TestMenubarProxyLifecycleShutdownCancelsStartupAndRejectsCompletion(t *testing.T) {
	var lifecycle menubarProxyLifecycle
	ctx, generation, ok := lifecycle.beginStartup(t.Context())
	if !ok {
		t.Fatal("beginStartup() = false, want true")
	}
	if got := lifecycle.shutdown(); got != nil {
		t.Fatalf("shutdown() server = %v, want nil", got)
	}
	select {
	case <-ctx.Done():
	case <-t.Context().Done():
		t.Fatal("shutdown did not cancel startup context")
	}
	if got, restart := lifecycle.finishStartup(generation, &fakeMenubarProxyServer{running: true}); got != proxyStartupSuperseded || restart {
		t.Fatalf("finishStartup() = (%v, %v), want (superseded, false)", got, restart)
	}
	if _, _, ok := lifecycle.beginStartup(t.Context()); ok {
		t.Fatal("beginStartup() succeeded after shutdown")
	}
}

type blockingPolicyMenubarServer struct {
	preflightStarted chan struct{}
	stopped          chan struct{}
}

func (s *blockingPolicyMenubarServer) Start() error { return nil }

func (s *blockingPolicyMenubarServer) Done() <-chan error { return nil }

func (s *blockingPolicyMenubarServer) UsesCopilot() bool { return false }

func (s *blockingPolicyMenubarServer) ValidateDynamicProviderModels(context.Context) error {
	return nil
}

func (s *blockingPolicyMenubarServer) InitializePolicyRouting(ctx context.Context) error {
	close(s.preflightStarted)
	<-ctx.Done()
	return ctx.Err()
}

func (s *blockingPolicyMenubarServer) Stop(context.Context) error {
	close(s.stopped)
	return nil
}

func (s *blockingPolicyMenubarServer) IsRunning() bool { return true }

func TestInitializeProxyPolicyRoutingCancellationStopsListener(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	current := &blockingPolicyMenubarServer{
		preflightStarted: make(chan struct{}),
		stopped:          make(chan struct{}),
	}
	done := make(chan error, 1)
	go func() {
		done <- initializeProxyPolicyRouting(ctx, current)
	}()

	select {
	case <-current.preflightStarted:
	case <-t.Context().Done():
		t.Fatal("policy preflight did not start")
	}
	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("initializeProxyPolicyRouting() error = %v, want context canceled", err)
		}
	case <-t.Context().Done():
		t.Fatal("policy preflight did not return after cancellation")
	}
	select {
	case <-current.stopped:
	case <-t.Context().Done():
		t.Fatal("canceled startup left the listener running")
	}
}

func startMenubarTestProxy(ctx context.Context, t *testing.T, provider proxy.ProviderConfig) proxyStartResult {
	t.Helper()
	previous := log
	log = logger.NewWithWriter(logger.LevelError, io.Discard)
	t.Cleanup(func() { log = previous })
	provider.ID, provider.Type, provider.Default, provider.AuthType = "local", "openai-compatible", true, "none"
	return runProxyStartupAt(ctx, auth.NewTestAuthenticator("test-token"), proxy.ProvidersConfig{Providers: []proxy.ProviderConfig{provider}}, nil, "127.0.0.1", "0")
}

func TestMenubarStartupCanBeCanceledDuringProviderDiscovery(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	upstream := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		cancel()
		<-r.Context().Done()
	}))
	defer upstream.Close()
	started := time.Now()
	result := startMenubarTestProxy(ctx, t, proxy.ProviderConfig{BaseURL: upstream.URL, ModelDiscovery: "openai", IncludeModels: []string{"m"}})
	if !errors.Is(result.err, context.Canceled) || time.Since(started) > 5*time.Second {
		t.Fatalf("startup error = %v after %s, want prompt cancellation", result.err, time.Since(started))
	}
}

func TestMenubarHonorsResponsesWebSocketEnvironment(t *testing.T) {
	for _, enabled := range []string{"", "true"} {
		t.Setenv("RESPONSES_WS_ENABLED", enabled)
		result := startMenubarTestProxy(t.Context(), t, proxy.ProviderConfig{
			BaseURL: "http://127.0.0.1:9", ModelDiscovery: "static", Models: []proxy.ProviderModelConfig{{PublicID: "m", Endpoints: []string{"/responses"}}},
		})
		if result.err != nil {
			t.Fatal(result.err)
		}
		srv := result.server.(*server.Server)
		t.Cleanup(func() { _ = stopMenubarProxyServer(srv, 5*time.Second) })
		conn, _, err := websocket.DefaultDialer.DialContext(t.Context(), "ws://"+srv.Addr()+"/v1/responses", nil)
		if err == nil {
			_ = conn.Close()
		}
		if (err == nil) != (enabled == "true") {
			t.Fatalf("RESPONSES_WS_ENABLED=%q: websocket error = %v", enabled, err)
		}
	}
}
