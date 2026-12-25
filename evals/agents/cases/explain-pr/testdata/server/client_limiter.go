package server

import (
	"net/http"
	"strconv"
	"sync"
	"time"
)

const (
	defaultClientBurst  = 20
	defaultClientWindow = 10 * time.Second
	maxTrackedClients   = 4096
)

type clientWindow struct {
	started time.Time
	count   int
}

type ClientLimiter struct {
	mu      sync.Mutex
	burst   int
	window  time.Duration
	clients map[string]clientWindow
	now     func() time.Time
}

func NewClientLimiter(burst int, window time.Duration) *ClientLimiter {
	if burst <= 0 {
		burst = defaultClientBurst
	}
	if window <= 0 {
		window = defaultClientWindow
	}
	return &ClientLimiter{burst: burst, window: window, clients: make(map[string]clientWindow), now: time.Now}
}

func (l *ClientLimiter) allow(client string) (time.Duration, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	current, known := l.clients[client]
	if !known && len(l.clients) >= maxTrackedClients {
		l.evictExpired(now)
		if len(l.clients) >= maxTrackedClients {
			return 0, true
		}
	}
	if !known || now.Sub(current.started) >= l.window {
		l.clients[client] = clientWindow{started: now, count: 1}
		return 0, true
	}
	if current.count >= l.burst {
		return l.window - now.Sub(current.started), false
	}
	current.count++
	l.clients[client] = current
	return 0, true
}

func (l *ClientLimiter) evictExpired(now time.Time) {
	for client, current := range l.clients {
		if now.Sub(current.started) >= l.window {
			delete(l.clients, client)
		}
	}
}

func (l *ClientLimiter) Wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" || r.URL.Path == "/readyz" {
			next.ServeHTTP(w, r)
			return
		}
		wait, ok := l.allow(r.Header.Get("X-Vekil-Client"))
		if !ok {
			w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
			http.Error(w, "too many requests from this client", http.StatusTooManyRequests)
			return
		}
		next.ServeHTTP(w, r)
	})
}
