package server

import (
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/sozercan/vekil/proxy"
)

func EnvironmentOptions(invalid func(name, value string)) []Option {
	flag := func(name string, fallback bool) bool {
		return EnvironmentValue(name, fallback, strconv.ParseBool, invalid)
	}
	number := func(name string, fallback int) int {
		return EnvironmentValue(name, fallback, strconv.Atoi, invalid)
	}
	ws := proxy.DefaultResponsesWebSocketConfig()
	ws.Enabled = flag("RESPONSES_WS_ENABLED", false)
	ws.NativeUpstream = flag("RESPONSES_WS_NATIVE_UPSTREAM", true)
	ws.TurnStateDelta = flag("RESPONSES_WS_TURN_STATE_DELTA", false)
	ws.DisableAutoCompact = flag("RESPONSES_WS_DISABLE_AUTO_COMPACT", false)
	ws.AutoCompactMaxItems = number("RESPONSES_WS_AUTO_COMPACT_MAX_ITEMS", ws.AutoCompactMaxItems)
	ws.AutoCompactMaxBytes = number("RESPONSES_WS_AUTO_COMPACT_MAX_BYTES", ws.AutoCompactMaxBytes)
	ws.AutoCompactKeepTail = number("RESPONSES_WS_AUTO_COMPACT_KEEP_TAIL", ws.AutoCompactKeepTail)
	return []Option{
		WithStreamingUpstreamTimeout(EnvironmentValue("STREAMING_UPSTREAM_TIMEOUT", proxy.DefaultStreamingUpstreamTimeout(), time.ParseDuration, invalid)),
		WithCopilotHeaderConfig(proxy.CopilotHeaderConfigFromEnvironment()),
		WithResponsesWebSocketConfig(ws),
		WithCompactUpstreamChunkBytes(number("COMPACT_UPSTREAM_CHUNK_BYTES", 0)),
		WithCompactUpstreamChunkConcurrency(number("COMPACT_UPSTREAM_CHUNK_CONCURRENCY", 0)),
		WithCompactUpstreamMaxAttempts(number("COMPACT_UPSTREAM_MAX_ATTEMPTS", 0)),
	}
}

func EnvironmentValue[T any](name string, fallback T, parse func(string) (T, error), invalid func(name, value string)) T {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return fallback
	}
	parsed, err := parse(value)
	if err != nil {
		invalid(name, value)
		return fallback
	}
	return parsed
}
