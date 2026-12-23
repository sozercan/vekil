package server

import (
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/sozercan/vekil/proxy"
)

type environmentReader struct {
	invalid func(name, value string)
}

func EnvironmentOptions(invalid func(name, value string)) []Option {
	env := environmentReader{invalid: invalid}
	ws := proxy.DefaultResponsesWebSocketConfig()
	ws.Enabled = env.boolean("RESPONSES_WS_ENABLED", false)
	ws.NativeUpstream = env.boolean("RESPONSES_WS_NATIVE_UPSTREAM", true)
	ws.TurnStateDelta = env.boolean("RESPONSES_WS_TURN_STATE_DELTA", false)
	ws.DisableAutoCompact = env.boolean("RESPONSES_WS_DISABLE_AUTO_COMPACT", false)
	ws.AutoCompactMaxItems = env.integer("RESPONSES_WS_AUTO_COMPACT_MAX_ITEMS", ws.AutoCompactMaxItems)
	ws.AutoCompactMaxBytes = env.integer("RESPONSES_WS_AUTO_COMPACT_MAX_BYTES", ws.AutoCompactMaxBytes)
	ws.AutoCompactKeepTail = env.integer("RESPONSES_WS_AUTO_COMPACT_KEEP_TAIL", ws.AutoCompactKeepTail)
	return []Option{
		WithStreamingUpstreamTimeout(env.duration("STREAMING_UPSTREAM_TIMEOUT", proxy.DefaultStreamingUpstreamTimeout())),
		WithCopilotHeaderConfig(proxy.CopilotHeaderConfigFromEnvironment()),
		WithResponsesWebSocketConfig(ws),
		WithCompactUpstreamChunkBytes(env.integer("COMPACT_UPSTREAM_CHUNK_BYTES", 0)),
		WithCompactUpstreamChunkConcurrency(env.integer("COMPACT_UPSTREAM_CHUNK_CONCURRENCY", 0)),
		WithCompactUpstreamMaxAttempts(env.integer("COMPACT_UPSTREAM_MAX_ATTEMPTS", 0)),
	}
}

func (e environmentReader) reject(name, value string) {
	if e.invalid != nil {
		e.invalid(name, value)
	}
}

func (e environmentReader) boolean(name string, fallback bool) bool {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return fallback
	}
	parsed, err := strconv.ParseBool(value)
	if err != nil {
		e.reject(name, value)
		return fallback
	}
	return parsed
}

func (e environmentReader) integer(name string, fallback int) int {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return fallback
	}
	parsed, err := strconv.Atoi(value)
	if err != nil {
		e.reject(name, value)
		return fallback
	}
	return parsed
}

func (e environmentReader) duration(name string, fallback time.Duration) time.Duration {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return fallback
	}
	parsed, err := time.ParseDuration(value)
	if err != nil {
		e.reject(name, value)
		return fallback
	}
	return parsed
}
