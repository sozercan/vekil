package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gorilla/websocket"
	"github.com/sozercan/vekil/auth"
	"github.com/sozercan/vekil/logger"
)

type livenessNetwork struct {
	conns          chan net.Conn
	done           chan struct{}
	closeOnce      sync.Once
	bytesPerSecond atomic.Int64
	mu             sync.Mutex
	links          []*livenessLink
}

type livenessLink struct {
	dead  atomic.Bool
	conns [4]net.Conn
}

func newLivenessNetwork() *livenessNetwork {
	return &livenessNetwork{conns: make(chan net.Conn), done: make(chan struct{})}
}

func (n *livenessNetwork) Accept() (net.Conn, error) {
	select {
	case conn := <-n.conns:
		return conn, nil
	case <-n.done:
		return nil, net.ErrClosed
	}
}

func (n *livenessNetwork) Addr() net.Addr { return &net.TCPAddr{} }

func (n *livenessNetwork) Close() error {
	n.closeOnce.Do(func() {
		close(n.done)
		n.mu.Lock()
		defer n.mu.Unlock()
		for _, link := range n.links {
			for _, conn := range link.conns {
				_ = conn.Close()
			}
		}
	})
	return nil
}

func (n *livenessNetwork) dial(context.Context, string, string) (net.Conn, error) {
	client, clientEdge := net.Pipe()
	serverEdge, server := net.Pipe()
	link := &livenessLink{conns: [4]net.Conn{client, clientEdge, serverEdge, server}}
	n.mu.Lock()
	n.links = append(n.links, link)
	n.mu.Unlock()
	go link.relay(serverEdge, clientEdge, &n.bytesPerSecond)
	go link.relay(clientEdge, serverEdge, new(atomic.Int64))
	n.conns <- server
	return client, nil
}

func (n *livenessNetwork) cut() {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, link := range n.links {
		link.dead.Store(true)
	}
}

func (l *livenessLink) relay(dst, src net.Conn, bytesPerSecond *atomic.Int64) {
	queue := make(chan []byte, 8192)
	go func() {
		defer close(queue)
		for {
			chunk := make([]byte, 8192)
			count, err := src.Read(chunk)
			if err != nil {
				return
			}
			queue <- chunk[:count]
		}
	}()
	for chunk := range queue {
		if rate := bytesPerSecond.Load(); rate > 0 {
			time.Sleep(time.Duration(len(chunk)) * time.Second / time.Duration(rate))
		}
		if !l.dead.Load() {
			_, _ = dst.Write(chunk)
		}
	}
	if !l.dead.Load() {
		_ = dst.Close()
	}
}

type livenessUpstream struct {
	network     *livenessNetwork
	think       atomic.Int64
	creates     atomic.Int32
	connections atomic.Int32
	pings       atomic.Int32
	serial      bool
	ignorePings bool
	respond     func(*websocket.Conn)
	started     chan recoveryFrame
}

func (u *livenessUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	conn, err := responsesWebSocketUpgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer func() { _ = conn.Close() }()
	connection := u.connections.Add(1)
	pong := conn.PingHandler()
	conn.SetPingHandler(func(data string) error {
		u.pings.Add(1)
		if u.ignorePings {
			return nil
		}
		return pong(data)
	})
	creates := make(chan recoveryFrame, 1)
	read := func() bool {
		var create struct {
			Input              []json.RawMessage `json:"input"`
			PreviousResponseID string            `json:"previous_response_id"`
		}
		if conn.ReadJSON(&create) != nil {
			return false
		}
		u.creates.Add(1)
		creates <- recoveryFrame{connection, create.Input, create.PreviousResponseID}
		return true
	}
	if !u.serial {
		go func() {
			defer close(creates)
			for read() {
			}
		}()
	}
	for {
		if u.serial && !read() {
			return
		}
		create, ok := <-creates
		if !ok {
			return
		}
		u.started <- create
		if u.respond != nil {
			u.respond(conn)
			continue
		}
		time.Sleep(time.Duration(u.think.Load()))
		if conn.WriteJSON(map[string]any{"type": "response.completed", "response": map[string]any{"id": fmt.Sprintf("resp-live-%d", u.creates.Load()), "output": []any{}}}) != nil {
			return
		}
	}
}

func (u *livenessUpstream) start(t *testing.T) *ProxyHandler {
	t.Helper()
	u.network = newLivenessNetwork()
	u.think.Store(int64(time.Second))
	u.started = make(chan recoveryFrame, 128)
	server := &http.Server{Handler: u}
	go func() { _ = server.Serve(u.network) }()
	t.Cleanup(func() {
		_ = u.network.Close()
		_ = server.Close()
	})
	h := &ProxyHandler{
		auth:        auth.NewTestAuthenticator("test-token"),
		client:      &http.Client{Transport: &http.Transport{DialContext: u.network.dial}},
		copilotURL:  "http://upstream.test",
		log:         logger.NewWithWriter(logger.LevelError, io.Discard),
		responsesWS: ResponsesWebSocketConfig{Enabled: true, NativeUpstream: true, DisableAutoCompact: true},
	}
	disableColdChatRouteDiscoveryForLegacyTest(h)
	advertiseNativeWebSocketForTest(h)
	return h
}

func livenessClients(t *testing.T, h *ProxyHandler) func() *websocket.Conn {
	t.Helper()
	network := newLivenessNetwork()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/responses", h.HandleResponsesWebSocket)
	server := &http.Server{Handler: mux}
	go func() { _ = server.Serve(network) }()
	t.Cleanup(func() {
		_ = network.Close()
		_ = server.Close()
	})
	return func() *websocket.Conn {
		t.Helper()
		dialer := websocket.Dialer{NetDialContext: network.dial}
		conn, _, err := dialer.Dial("ws://proxy.test/v1/responses", nil)
		if err != nil {
			t.Fatal(err)
		}
		return conn
	}
}

func livenessTurn(t *testing.T, conn *websocket.Conn, request map[string]any, text string) map[string]any {
	t.Helper()
	request["input"] = []any{userItem(text)}
	if err := conn.WriteJSON(request); err != nil {
		t.Fatal(err)
	}
	frame := mustReadWebSocketJSONSkipMetadata(t, conn, 4*time.Minute)
	if frame["type"] == "response.completed" {
		request["previous_response_id"] = websocketResponseID(t, frame)
	}
	return frame
}

func mustCompleteLivenessTurn(t *testing.T, conn *websocket.Conn, request map[string]any, text string) {
	t.Helper()
	if frame := livenessTurn(t, conn, request, text); frame["type"] != "response.completed" {
		t.Fatalf("turn = %v", frame)
	}
}

func TestResponsesNativeWebSocketDeadConnectionFailsTurnOnce(t *testing.T) {
	for _, cut := range []struct {
		name          string
		afterDispatch time.Duration
		creates       int32
		orderlyClose  bool
	}{
		{name: "between turns", creates: 1},
		{name: "during a turn", afterDispatch: 12 * time.Second, creates: 2},
		{name: "ordinary disconnect", afterDispatch: 12 * time.Second, creates: 2, orderlyClose: true},
	} {
		t.Run(cut.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				upstream := &livenessUpstream{}
				conn := livenessClients(t, upstream.start(t))()
				request := newResponsesWebSocketCreateRequest(nil)
				mustCompleteLivenessTurn(t, conn, request, "first")
				<-upstream.started
				upstream.think.Store(int64(time.Hour))
				cutAt := time.Now().Add(cut.afterDispatch)
				go func() {
					time.Sleep(cut.afterDispatch)
					if cut.orderlyClose {
						_ = upstream.network.links[0].conns[3].Close()
					} else {
						upstream.network.cut()
					}
				}()
				synctest.Wait()
				frame := livenessTurn(t, conn, request, "second")
				elapsed := time.Since(cutAt)
				failure, _ := frame["error"].(map[string]any)
				if frame["type"] != "error" || frame["status_code"] != float64(http.StatusBadGateway) || failure["message"] != "reading SSE stream: "+errResponsesNativeClosed.Error() {
					t.Fatalf("dead connection frame = %v", frame)
				}
				if cut.orderlyClose {
					if elapsed != 0 {
						t.Fatalf("disconnect took %v to surface", elapsed)
					}
				} else if elapsed < 20*time.Second || elapsed > 30*time.Second {
					t.Fatalf("dead connection took %v to surface", elapsed)
				}
				if upstream.creates.Load() != cut.creates || upstream.connections.Load() != 1 {
					t.Fatalf("failed turn was resent: creates=%d connections=%d", upstream.creates.Load(), upstream.connections.Load())
				}
				upstream.think.Store(int64(time.Second))
				for len(upstream.started) > 0 {
					<-upstream.started
				}
				mustCompleteLivenessTurn(t, conn, request, "second")
				if resumed := <-upstream.started; resumed.connection != 2 || resumed.previousID != "" || len(resumed.input) != 2 {
					t.Fatalf("recovery turn = %+v", resumed)
				}
				_ = conn.Close()
				time.Sleep(time.Hour)
			})
		})
	}
}

func TestResponsesNativeWebSocketHealthyConnectionSurvives(t *testing.T) {
	const megabyte = 1 << 20
	for _, tc := range []struct {
		name           string
		serial         bool
		ignorePings    bool
		think          time.Duration
		inputBytes     int
		bytesPerSecond int64
	}{
		{name: "silent turn with pongs", think: 3 * time.Minute},
		{name: "upstream ignores pings", ignorePings: true, think: 3 * time.Minute},
		{name: "upstream reads only between turns", serial: true, think: 3 * time.Minute},
		{name: "large frame on a slow uplink", think: time.Second, inputBytes: 5 * megabyte, bytesPerSecond: 64 << 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				upstream := &livenessUpstream{serial: tc.serial, ignorePings: tc.ignorePings}
				conn := livenessClients(t, upstream.start(t))()
				request := newResponsesWebSocketCreateRequest(nil)
				mustCompleteLivenessTurn(t, conn, request, "first")
				upstream.think.Store(int64(tc.think))
				upstream.network.bytesPerSecond.Store(tc.bytesPerSecond)
				for range 2 {
					mustCompleteLivenessTurn(t, conn, request, "next"+strings.Repeat("x", tc.inputBytes))
				}
				if upstream.connections.Load() != 1 || upstream.creates.Load() != 3 {
					t.Fatalf("healthy connection was replaced: connections=%d creates=%d", upstream.connections.Load(), upstream.creates.Load())
				}
				_ = conn.Close()
			})
		})
	}
}

func TestResponsesNativeWebSocketStalledReaderSurvives(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		upstream := &livenessUpstream{respond: func(conn *websocket.Conn) {
			time.Sleep(time.Second)
			for range 8 {
				_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.output_text.delta","delta":"x"}`))
			}
			time.Sleep(time.Minute + 20*time.Second)
			_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"resp-stalled","output":[]}}`))
		}}
		h := upstream.start(t)
		native := newResponsesNativeUpstream(t.Context())
		defer native.close()
		for turn := range 2 {
			ctx := context.WithValue(t.Context(), responsesNativeRequestContextKey{}, &responsesNativeRequest{upstream: native, model: "gpt-5.4", delta: turn > 0})
			ctx = context.WithValue(ctx, providerRouteContextKey{}, providerRouteInfo{id: "copilot", kind: string(providerTypeCopilot)})
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.copilotURL+"/responses", strings.NewReader(`{"model":"gpt-5.4","input":[]}`))
			if err != nil {
				t.Fatal(err)
			}
			resp, handled, err := h.maybeSendNativeResponses(req)
			if err != nil || !handled || resp.StatusCode != http.StatusOK {
				t.Fatalf("dispatch = %v/%v/%v", resp, handled, err)
			}
			time.Sleep(time.Minute)
			body, err := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if err != nil || strings.Count(string(body), "output_text.delta") != 8 || !strings.Contains(string(body), "response.completed") {
				t.Fatalf("stalled turn = %q, %v", body, err)
			}
		}
	})
}

func TestResponsesNativeWebSocketIdleSessionsAreNotProbed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		upstream := &livenessUpstream{}
		dial := livenessClients(t, upstream.start(t))
		conns := make([]*websocket.Conn, 20)
		for i := range conns {
			conns[i] = dial()
			mustCompleteLivenessTurn(t, conns[i], newResponsesWebSocketCreateRequest(nil), "first")
		}
		synctest.Wait()
		if pings := upstream.pings.Load(); pings != int32(len(conns)) {
			t.Fatalf("one-second turns sent %d pings on %d sessions", pings, len(conns))
		}
		for _, conn := range conns {
			_ = conn.SetReadDeadline(time.Time{})
			go func() { _, _, _ = conn.ReadMessage() }()
		}
		time.Sleep(4 * time.Minute)
		if pings := upstream.pings.Load(); pings != int32(len(conns)) {
			t.Fatalf("idle sessions received %d extra pings", pings-int32(len(conns)))
		}
		for _, conn := range conns {
			_ = conn.Close()
		}
	})
}
