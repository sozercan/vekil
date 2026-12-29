package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/sozercan/vekil/logger"
)

func TestHandleResponses_PrecommitFailureTranslation(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name             string
		body             string
		headers          http.Header
		wantStatus       int
		wantContentType  string
		wantRetryAfter   string
		wantErrorType    string
		wantErrorCode    string
		wantErrorParam   string
		wantErrorMessage string
		wantRawBody      string
		assertHeaders    func(t *testing.T, headers http.Header)
	}{
		{
			name: "too_many_requests translates before commit",
			body: "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp-rate-limit\",\"error\":{\"type\":\"server_error\",\"code\":\"too_many_requests\",\"message\":\"try again later\"}}}\n\n",
			headers: http.Header{
				"Content-Type":       []string{"text/event-stream"},
				"retry-after-ms":     []string{"1500"},
				"X-Request-Id":       []string{"req-1"},
				"X-Azure-Request-Id": []string{"az-1"},
				"Openai-Request-Id":  []string{"oa-1"},
			},
			wantStatus:       http.StatusTooManyRequests,
			wantContentType:  "application/json",
			wantRetryAfter:   "2",
			wantErrorType:    "rate_limit_error",
			wantErrorMessage: "try again later",
			assertHeaders: func(t *testing.T, headers http.Header) {
				t.Helper()
				if got := headers.Get("X-Request-Id"); got != "req-1" {
					t.Fatalf("X-Request-Id = %q, want %q", got, "req-1")
				}
				if got := headers.Get("X-Azure-Request-Id"); got != "az-1" {
					t.Fatalf("X-Azure-Request-Id = %q, want %q", got, "az-1")
				}
				if got := headers.Get("Openai-Request-Id"); got != "oa-1" {
					t.Fatalf("Openai-Request-Id = %q, want %q", got, "oa-1")
				}
			},
		},
		{
			name: "model_overloaded uses retry-after seconds",
			body: "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp-overloaded\",\"error\":{\"type\":\"server_error\",\"code\":\"model_overloaded\",\"message\":\"capacity\"}}}\n\n",
			headers: http.Header{
				"Content-Type": []string{"text/event-stream"},
				"Retry-After":  []string{"5"},
			},
			wantStatus:       http.StatusServiceUnavailable,
			wantContentType:  "application/json",
			wantRetryAfter:   "5",
			wantErrorType:    "server_error",
			wantErrorMessage: "capacity",
		},
		{
			name: "response failed overloaded type maps to 503",
			body: "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp-overloaded-type\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"capacity exhausted\"}}}\n\n",
			headers: http.Header{
				"Content-Type": []string{"text/event-stream"},
				"Retry-After":  []string{"4"},
			},
			wantStatus:       http.StatusServiceUnavailable,
			wantContentType:  "application/json",
			wantRetryAfter:   "4",
			wantErrorType:    "server_error",
			wantErrorMessage: "capacity exhausted",
		},
		{
			name: "huge retry-after-ms preserves client delay",
			body: "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp-huge-retry-ms\",\"error\":{\"type\":\"server_error\",\"code\":\"too_many_requests\",\"message\":\"slow down\"}}}\n\n",
			headers: http.Header{
				"Content-Type":   []string{"text/event-stream"},
				"retry-after-ms": []string{"9223372036854775808"},
			},
			wantStatus:       http.StatusTooManyRequests,
			wantContentType:  "application/json",
			wantRetryAfter:   "9223372036854776",
			wantErrorType:    "rate_limit_error",
			wantErrorMessage: "slow down",
		},
		{
			name: "empty code with rate_limit_error still translates",
			body: "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp-rate-limit-type\",\"error\":{\"type\":\"rate_limit_error\",\"message\":\"slow down\"}}}\n\n",
			headers: http.Header{
				"Content-Type": []string{"text/event-stream"},
			},
			wantStatus:       http.StatusTooManyRequests,
			wantContentType:  "application/json",
			wantErrorType:    "rate_limit_error",
			wantErrorMessage: "slow down",
		},
		{
			name: "response failed rate_limit_exceeded type maps to 429",
			body: "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp-rate-limit-exceeded-type\",\"error\":{\"type\":\"rate_limit_exceeded\",\"message\":\"rate limited\"}}}\n\n",
			headers: http.Header{
				"Content-Type": []string{"text/event-stream"},
			},
			wantStatus:       http.StatusTooManyRequests,
			wantContentType:  "application/json",
			wantErrorType:    "rate_limit_error",
			wantErrorMessage: "rate limited",
		},
		{
			name: "top level error event translates before commit",
			body: "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"too_many_requests\",\"code\":\"no_capacity\",\"message\":\"No capacity is available for this model.\",\"param\":\"model\",\"headers\":{\"retry-after-ms\":\"1200\",\"x-request-id\":\"event-req-1\"}}}\n\n",
			headers: http.Header{
				"Content-Type": []string{"text/event-stream"},
			},
			wantStatus:       http.StatusTooManyRequests,
			wantContentType:  "application/json",
			wantRetryAfter:   "2",
			wantErrorType:    "rate_limit_error",
			wantErrorParam:   "model",
			wantErrorMessage: "No capacity is available for this model.",
			assertHeaders: func(t *testing.T, headers http.Header) {
				t.Helper()
				if got := headers.Get("X-Request-Id"); got != "event-req-1" {
					t.Fatalf("X-Request-Id = %q, want event-req-1", got)
				}
			},
		},
		{
			name: "top level rate_limit_exceeded type maps to 429",
			body: "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"rate_limit_exceeded\",\"message\":\"rate limited\"}}\n\n",
			headers: http.Header{
				"Content-Type": []string{"text/event-stream"},
			},
			wantStatus:       http.StatusTooManyRequests,
			wantContentType:  "application/json",
			wantErrorType:    "rate_limit_error",
			wantErrorMessage: "rate limited",
		},
		{
			name: "overloaded_error code maps to 503",
			body: "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp-overload-code\",\"error\":{\"code\":\"overloaded_error\",\"message\":\"capacity exhausted\"}}}\n\n",
			headers: http.Header{
				"Content-Type": []string{"text/event-stream"},
			},
			wantStatus:       http.StatusServiceUnavailable,
			wantContentType:  "application/json",
			wantErrorType:    "server_error",
			wantErrorCode:    "overloaded_error",
			wantErrorMessage: "capacity exhausted",
		},
		{
			name: "service_unavailable code maps to 503",
			body: "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp-service-unavailable-code\",\"error\":{\"code\":\"service_unavailable\",\"message\":\"capacity unavailable\"}}}\n\n",
			headers: http.Header{
				"Content-Type": []string{"text/event-stream"},
			},
			wantStatus:       http.StatusServiceUnavailable,
			wantContentType:  "application/json",
			wantErrorType:    "server_error",
			wantErrorCode:    "service_unavailable",
			wantErrorMessage: "capacity unavailable",
		},
		{
			name: "canonical root error event translates before commit",
			body: "event: error\ndata: {\"type\":\"error\",\"code\":\"rate_limit_exceeded\",\"message\":\"Rate limit reached for this request.\",\"param\":null,\"sequence_number\":1}\n\n",
			headers: http.Header{
				"Content-Type": []string{"text/event-stream"},
			},
			wantStatus:       http.StatusTooManyRequests,
			wantContentType:  "application/json",
			wantErrorType:    "rate_limit_error",
			wantErrorCode:    "rate_limit_exceeded",
			wantErrorMessage: "Rate limit reached for this request.",
		},
		{
			name: "canonical root server error maps to 500",
			body: "event: error\ndata: {\"type\":\"error\",\"code\":\"server_error\",\"message\":\"The server had an error while processing your request.\",\"param\":null,\"sequence_number\":1}\n\n",
			headers: http.Header{
				"Content-Type": []string{"text/event-stream"},
			},
			wantStatus:       http.StatusInternalServerError,
			wantContentType:  "application/json",
			wantErrorType:    "server_error",
			wantErrorCode:    "server_error",
			wantErrorMessage: "The server had an error while processing your request.",
		},
		{
			name: "canonical invalid prompt preserves parameter",
			body: "event: error\ndata: {\"type\":\"error\",\"code\":\"invalid_prompt\",\"message\":\"The prompt is invalid.\",\"param\":\"input\",\"sequence_number\":1}\n\n",
			headers: http.Header{
				"Content-Type": []string{"text/event-stream"},
			},
			wantStatus:       http.StatusBadRequest,
			wantContentType:  "application/json",
			wantErrorType:    "invalid_request_error",
			wantErrorCode:    "invalid_prompt",
			wantErrorParam:   "input",
			wantErrorMessage: "The prompt is invalid.",
		},
		{
			name: "root and nested error headers merge with nested precedence",
			body: "event: error\ndata: {\"type\":\"error\",\"headers\":{\"retry-after-ms\":\"1200\",\"x-ratelimit-remaining-requests\":\"0\",\"x-request-id\":\"root-request-id\"},\"error\":{\"type\":\"server_error\",\"message\":\"Request rate limit exceeded.\",\"headers\":{\"X-Request-Id\":\"nested-request-id\"}}}\n\n",
			headers: http.Header{
				"Content-Type": []string{"text/event-stream"},
			},
			wantStatus:       http.StatusTooManyRequests,
			wantContentType:  "application/json",
			wantRetryAfter:   "2",
			wantErrorType:    "rate_limit_error",
			wantErrorMessage: "Request rate limit exceeded.",
			assertHeaders: func(t *testing.T, headers http.Header) {
				t.Helper()
				if got := headers.Get("X-Request-Id"); got != "nested-request-id" {
					t.Fatalf("X-Request-Id = %q, want nested-request-id", got)
				}
			},
		},
		{
			name: "explicit top level error code remains authoritative with quota headers",
			body: "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"server_error\",\"code\":\"context_length_exceeded\",\"message\":\"Context rate limit exceeded.\"}}\n\n",
			headers: http.Header{
				"Content-Type":                 []string{"text/event-stream"},
				"retry-after-ms":               []string{"1200"},
				"x-ratelimit-remaining-tokens": []string{"0"},
			},
			wantStatus:       http.StatusInternalServerError,
			wantContentType:  "application/json",
			wantErrorType:    "server_error",
			wantErrorCode:    "context_length_exceeded",
			wantErrorMessage: "Context rate limit exceeded.",
		},
		{
			name: "overloaded top level error maps to 503",
			body: "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"Capacity exhausted.\"}}\n\n",
			headers: http.Header{
				"Content-Type": []string{"text/event-stream"},
				"Retry-After":  []string{"4"},
			},
			wantStatus:       http.StatusServiceUnavailable,
			wantContentType:  "application/json",
			wantRetryAfter:   "4",
			wantErrorType:    "server_error",
			wantErrorMessage: "Capacity exhausted.",
		},
		{
			name: "unknown failure fails open",
			body: "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp-unknown\",\"error\":{\"type\":\"server_error\",\"code\":\"context_length_exceeded\",\"message\":\"too long\"}}}\n\n",
			headers: http.Header{
				"Content-Type": []string{"text/event-stream"},
			},
			wantStatus:      http.StatusOK,
			wantContentType: "text/event-stream",
			wantRawBody:     "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp-unknown\",\"error\":{\"type\":\"server_error\",\"code\":\"context_length_exceeded\",\"message\":\"too long\"}}}\n\n",
		},
		{
			name: "explicit unknown failure overrides exhausted quota headers",
			body: "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp-explicit-unknown\"}}\n\nevent: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp-explicit-unknown\",\"error\":{\"type\":\"server_error\",\"code\":\"context_length_exceeded\",\"message\":\"too long\"}}}\n\n",
			headers: http.Header{
				"Content-Type":                 []string{"text/event-stream"},
				"retry-after-ms":               []string{"2169"},
				"x-ratelimit-remaining-tokens": []string{"-36161"},
			},
			wantStatus:      http.StatusOK,
			wantContentType: "text/event-stream",
			wantRawBody:     "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp-explicit-unknown\"}}\n\nevent: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp-explicit-unknown\",\"error\":{\"type\":\"server_error\",\"code\":\"context_length_exceeded\",\"message\":\"too long\"}}}\n\n",
		},
		{
			name: "sentinel quota headers do not classify rate limit message",
			body: "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp-sentinel-rate-limit\",\"error\":{\"message\":\"Your requests have exceeded rate limit.\"}}}\n\n",
			headers: http.Header{
				"Content-Type":                 []string{"text/event-stream"},
				"x-ratelimit-remaining-tokens": []string{"-1"},
				"x-ratelimit-reset-tokens":     []string{"0"},
			},
			wantStatus:      http.StatusOK,
			wantContentType: "text/event-stream",
			wantRawBody:     "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp-sentinel-rate-limit\",\"error\":{\"message\":\"Your requests have exceeded rate limit.\"}}}\n\n",
		},
		{
			name: "exhausted quota without reset still classifies rate limit message",
			body: "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp-no-reset\",\"error\":{\"message\":\"Your requests have exceeded rate limit.\"}}}\n\n",
			headers: http.Header{
				"Content-Type":                 []string{"text/event-stream"},
				"x-ratelimit-remaining-tokens": []string{"0"},
			},
			wantStatus:       http.StatusTooManyRequests,
			wantContentType:  "application/json",
			wantErrorType:    "rate_limit_error",
			wantErrorMessage: "Your requests have exceeded rate limit.",
		},
		{
			name: "duration token reset is normalized",
			body: "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp-duration-reset\",\"error\":{\"message\":\"Your requests have exceeded rate limit.\"}}}\n\n",
			headers: http.Header{
				"Content-Type":                 []string{"text/event-stream"},
				"x-ratelimit-remaining-tokens": []string{"0"},
				"x-ratelimit-reset-tokens":     []string{"1500ms"},
			},
			wantStatus:       http.StatusTooManyRequests,
			wantContentType:  "application/json",
			wantRetryAfter:   "2",
			wantErrorType:    "rate_limit_error",
			wantErrorMessage: "Your requests have exceeded rate limit.",
		},
		{
			name: "maximum duration reset is rounded without overflow",
			body: "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp-max-duration-reset\",\"error\":{\"message\":\"Your requests have exceeded rate limit.\"}}}\n\n",
			headers: http.Header{
				"Content-Type":                 []string{"text/event-stream"},
				"x-ratelimit-remaining-tokens": []string{"0"},
				"x-ratelimit-reset-tokens":     []string{time.Duration(1<<63 - 1).String()},
			},
			wantStatus:       http.StatusTooManyRequests,
			wantContentType:  "application/json",
			wantRetryAfter:   "9223372037",
			wantErrorType:    "rate_limit_error",
			wantErrorMessage: "Your requests have exceeded rate limit.",
		},
		{
			name: "sentinel quota headers do not classify unrelated uncoded failure",
			body: "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp-sentinel\",\"error\":{\"message\":\"upstream failed\"}}}\n\n",
			headers: http.Header{
				"Content-Type":                 []string{"text/event-stream"},
				"x-ratelimit-remaining-tokens": []string{"-1"},
				"x-ratelimit-reset-tokens":     []string{"0"},
			},
			wantStatus:      http.StatusOK,
			wantContentType: "text/event-stream",
			wantRawBody:     "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp-sentinel\",\"error\":{\"message\":\"upstream failed\"}}}\n\n",
		},
		{
			name: "exhausted quota headers without rate limit message fail open",
			body: "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp-unrelated-uncoded\",\"error\":{\"message\":\"upstream failed\"}}}\n\n",
			headers: http.Header{
				"Content-Type":                 []string{"text/event-stream"},
				"x-ratelimit-remaining-tokens": []string{"-3"},
				"x-ratelimit-reset-tokens":     []string{"62"},
			},
			wantStatus:      http.StatusOK,
			wantContentType: "text/event-stream",
			wantRawBody:     "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp-unrelated-uncoded\",\"error\":{\"message\":\"upstream failed\"}}}\n\n",
		},
		{
			name: "request reset ignores unrelated token reset",
			body: "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp-request-only\",\"error\":{\"message\":\"Request rate limit exceeded.\"}}}\n\n",
			headers: http.Header{
				"Content-Type":                   []string{"text/event-stream"},
				"x-ratelimit-remaining-requests": []string{"0"},
				"x-ratelimit-reset-requests":     []string{"7"},
				"x-ratelimit-remaining-tokens":   []string{"500000"},
				"x-ratelimit-reset-tokens":       []string{"300"},
			},
			wantStatus:       http.StatusTooManyRequests,
			wantContentType:  "application/json",
			wantRetryAfter:   "7",
			wantErrorType:    "rate_limit_error",
			wantErrorMessage: "Request rate limit exceeded.",
		},
		{
			name: "uncoded azure rate limit uses token reset when retry-after is absent",
			body: "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp-reset-only\",\"error\":{\"message\":\"Your requests have exceeded rate limit.\"}}}\n\n",
			headers: http.Header{
				"Content-Type":                 []string{"text/event-stream"},
				"x-ratelimit-remaining-tokens": []string{"-37268"},
				"x-ratelimit-reset-tokens":     []string{"62"},
			},
			wantStatus:       http.StatusTooManyRequests,
			wantContentType:  "application/json",
			wantRetryAfter:   "62",
			wantErrorType:    "rate_limit_error",
			wantErrorMessage: "Your requests have exceeded rate limit.",
		},
		{
			name: "uncoded request quota failure uses request reset",
			body: "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp-request-reset\",\"error\":{\"message\":\"Request rate limit exceeded.\"}}}\n\n",
			headers: http.Header{
				"Content-Type":                   []string{"text/event-stream"},
				"x-ratelimit-remaining-requests": []string{"0"},
				"x-ratelimit-reset-requests":     []string{"7"},
			},
			wantStatus:       http.StatusTooManyRequests,
			wantContentType:  "application/json",
			wantRetryAfter:   "7",
			wantErrorType:    "rate_limit_error",
			wantErrorMessage: "Request rate limit exceeded.",
		},
		{
			name: "overflow-sized reset value preserves client delay",
			body: "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp-overflow-reset\",\"error\":{\"message\":\"Request rate limit exceeded.\"}}}\n\n",
			headers: http.Header{
				"Content-Type":                   []string{"text/event-stream"},
				"x-ratelimit-remaining-requests": []string{"0"},
				"x-ratelimit-reset-requests":     []string{"9223372036854775808"},
			},
			wantStatus:       http.StatusTooManyRequests,
			wantContentType:  "application/json",
			wantRetryAfter:   "9223372036854775808",
			wantErrorType:    "rate_limit_error",
			wantErrorMessage: "Request rate limit exceeded.",
		},
		{
			name: "created then uncoded azure rate limit translates from exhausted quota headers",
			body: "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp-azure-uncoded-rate-limit\"}}\n\nevent: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp-azure-uncoded-rate-limit\",\"error\":{\"message\":\"Your requests to gpt-5.6-sol for gpt-5.6-sol in westus3 have exceeded rate limit.\"}}}\n\n",
			headers: http.Header{
				"Content-Type":                 []string{"text/event-stream"},
				"retry-after-ms":               []string{"2169"},
				"x-ratelimit-remaining-tokens": []string{"-36161"},
				"x-ratelimit-reset-tokens":     []string{"62"},
			},
			wantStatus:       http.StatusTooManyRequests,
			wantContentType:  "application/json",
			wantRetryAfter:   "3",
			wantErrorType:    "rate_limit_error",
			wantErrorMessage: "Your requests to gpt-5.6-sol for gpt-5.6-sol in westus3 have exceeded rate limit.",
		},
		{
			name: "overflow-sized retry-after-ms preserves client delay",
			body: "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp-retry-ms-overflow\",\"error\":{\"message\":\"Your requests have exceeded rate limit.\"}}}\n\n",
			headers: http.Header{
				"Content-Type":                 []string{"text/event-stream"},
				"retry-after-ms":               []string{"10000000000"},
				"x-ratelimit-remaining-tokens": []string{"0"},
			},
			wantStatus:       http.StatusTooManyRequests,
			wantContentType:  "application/json",
			wantRetryAfter:   "10000000",
			wantErrorType:    "rate_limit_error",
			wantErrorMessage: "Your requests have exceeded rate limit.",
		},
		{
			name: "generic server error with quota evidence translates",
			body: "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp-generic-rate-limit\"}}\n\nevent: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp-generic-rate-limit\",\"error\":{\"type\":\"server_error\",\"message\":\"Request rate limit exceeded.\"}}}\n\n",
			headers: http.Header{
				"Content-Type":                   []string{"text/event-stream"},
				"retry-after-ms":                 []string{"1800"},
				"x-ratelimit-remaining-requests": []string{"0"},
			},
			wantStatus:       http.StatusTooManyRequests,
			wantContentType:  "application/json",
			wantRetryAfter:   "2",
			wantErrorType:    "rate_limit_error",
			wantErrorMessage: "Request rate limit exceeded.",
		},
		{
			name: "numeric 429 code translates",
			body: "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp-numeric-429\",\"error\":{\"type\":\"server_error\",\"code\":\"429\",\"message\":\"Too many requests.\"}}}\n\n",
			headers: http.Header{
				"Content-Type": []string{"text/event-stream"},
			},
			wantStatus:       http.StatusTooManyRequests,
			wantContentType:  "application/json",
			wantErrorType:    "rate_limit_error",
			wantErrorMessage: "Too many requests.",
		},
		{
			name: "created then immediate rate limit translates before commit",
			body: "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp-created-rate-limit\"}}\n\nevent: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp-created-rate-limit\",\"error\":{\"type\":\"server_error\",\"code\":\"too_many_requests\",\"message\":\"token rate limit exceeded\"}}}\n\n",
			headers: http.Header{
				"Content-Type":                 []string{"text/event-stream"},
				"retry-after-ms":               []string{"2457"},
				"x-ratelimit-remaining-tokens": []string{"-40957"},
				"x-ratelimit-reset-tokens":     []string{"62"},
			},
			wantStatus:       http.StatusTooManyRequests,
			wantContentType:  "application/json",
			wantRetryAfter:   "3",
			wantErrorType:    "rate_limit_error",
			wantErrorMessage: "token rate limit exceeded",
		},
		{
			name: "output before rate limit preserves stream",
			body: "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp-output-rate-limit\"}}\n\nevent: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"response_id\":\"resp-output-rate-limit\",\"delta\":\"partial\"}\n\nevent: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp-output-rate-limit\",\"error\":{\"type\":\"server_error\",\"code\":\"too_many_requests\",\"message\":\"token rate limit exceeded\"}}}\n\n",
			headers: http.Header{
				"Content-Type":                 []string{"text/event-stream"},
				"retry-after-ms":               []string{"2457"},
				"x-ratelimit-remaining-tokens": []string{"-40957"},
			},
			wantStatus:      http.StatusOK,
			wantContentType: "text/event-stream",
			wantRawBody:     "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp-output-rate-limit\"}}\n\nevent: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"response_id\":\"resp-output-rate-limit\",\"delta\":\"partial\"}\n\nevent: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp-output-rate-limit\",\"error\":{\"type\":\"server_error\",\"code\":\"too_many_requests\",\"message\":\"token rate limit exceeded\"}}}\n\n",
		},
		{
			name: "non failed first event stays passthrough",
			body: "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp-1\"}}\n\nevent: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp-1\"}}\n\n",
			headers: http.Header{
				"Content-Type": []string{"text/event-stream"},
			},
			wantStatus:      http.StatusOK,
			wantContentType: "text/event-stream",
			wantRawBody:     "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp-1\"}}\n\nevent: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp-1\"}}\n\n",
		},
		{
			name: "comments and bom preserve raw bytes",
			body: "\xEF\xBB\xBF: keepalive\n\nevent: response.created\ndata: first snowman ☃\ndata: second line\n\n",
			headers: http.Header{
				"Content-Type": []string{"text/event-stream"},
			},
			wantStatus:      http.StatusOK,
			wantContentType: "text/event-stream",
			wantRawBody:     "\xEF\xBB\xBF: keepalive\n\nevent: response.created\ndata: first snowman ☃\ndata: second line\n\n",
		},
		{
			name: "control only message does not consume first semantic event",
			body: "id: msg-1\nretry: 1000\n\nevent: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp-control\",\"error\":{\"type\":\"server_error\",\"code\":\"too_many_requests\",\"message\":\"back off\"}}}\n\n",
			headers: http.Header{
				"Content-Type": []string{"text/event-stream"},
			},
			wantStatus:       http.StatusTooManyRequests,
			wantContentType:  "application/json",
			wantErrorType:    "rate_limit_error",
			wantErrorMessage: "back off",
		},
		{
			name: "crlf framing works",
			body: "event: response.failed\r\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp-crlf\",\"error\":{\"type\":\"server_error\",\"code\":\"bad_gateway\",\"message\":\"gateway\"}}}\r\n\r\n",
			headers: http.Header{
				"Content-Type": []string{"text/event-stream"},
			},
			wantStatus:       http.StatusBadGateway,
			wantContentType:  "application/json",
			wantErrorType:    "server_error",
			wantErrorMessage: "gateway",
		},
		{
			name: "unnamed failed event translates",
			body: "data: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp-unnamed\",\"error\":{\"type\":\"server_error\",\"code\":\"too_many_requests\",\"message\":\"later\"}}}\n\n",
			headers: http.Header{
				"Content-Type":   []string{"text/event-stream"},
				"retry-after-ms": []string{"500"},
			},
			wantStatus:       http.StatusTooManyRequests,
			wantContentType:  "application/json",
			wantRetryAfter:   "1",
			wantErrorType:    "rate_limit_error",
			wantErrorMessage: "later",
		},
		{
			name: "unnamed invalid payload fails open",
			body: "data: not-json\n\n",
			headers: http.Header{
				"Content-Type": []string{"text/event-stream"},
			},
			wantStatus:      http.StatusOK,
			wantContentType: "text/event-stream",
			wantRawBody:     "data: not-json\n\n",
		},
		{
			name: "malformed failed json fails open",
			body: "event: response.failed\ndata: {bad json}\n\n",
			headers: http.Header{
				"Content-Type": []string{"text/event-stream"},
			},
			wantStatus:      http.StatusOK,
			wantContentType: "text/event-stream",
			wantRawBody:     "event: response.failed\ndata: {bad json}\n\n",
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			handler := newRoundTripTestProxyHandler(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     cloneHeader(tt.headers),
					Body:       io.NopCloser(strings.NewReader(tt.body)),
				}, nil
			}))

			req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-5.4","input":"Hello","stream":true}`))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()

			handler.HandleResponses(w, req)

			resp := w.Result()
			if resp.StatusCode != tt.wantStatus {
				body, _ := io.ReadAll(resp.Body)
				t.Fatalf("status = %d, want %d, body=%s", resp.StatusCode, tt.wantStatus, body)
			}
			if got := resp.Header.Get("Content-Type"); got != tt.wantContentType {
				t.Fatalf("Content-Type = %q, want %q", got, tt.wantContentType)
			}
			if got := resp.Header.Get("Retry-After"); got != tt.wantRetryAfter {
				t.Fatalf("Retry-After = %q, want %q", got, tt.wantRetryAfter)
			}
			if tt.assertHeaders != nil {
				tt.assertHeaders(t, resp.Header)
			}

			body, _ := io.ReadAll(resp.Body)
			if tt.wantRawBody != "" {
				if string(body) != tt.wantRawBody {
					t.Fatalf("body = %q, want %q", string(body), tt.wantRawBody)
				}
				return
			}

			var envelope struct {
				Error struct {
					Message string `json:"message"`
					Type    string `json:"type"`
					Code    string `json:"code"`
					Param   string `json:"param"`
				} `json:"error"`
			}
			if err := json.Unmarshal(body, &envelope); err != nil {
				t.Fatalf("decode error envelope: %v; body=%s", err, body)
			}
			if envelope.Error.Type != tt.wantErrorType {
				t.Fatalf("error.type = %q, want %q", envelope.Error.Type, tt.wantErrorType)
			}
			if tt.wantErrorCode != "" && envelope.Error.Code != tt.wantErrorCode {
				t.Fatalf("error.code = %q, want %q", envelope.Error.Code, tt.wantErrorCode)
			}
			if tt.wantErrorParam != "" && envelope.Error.Param != tt.wantErrorParam {
				t.Fatalf("error.param = %q, want %q", envelope.Error.Param, tt.wantErrorParam)
			}
			if envelope.Error.Message != tt.wantErrorMessage {
				t.Fatalf("error.message = %q, want %q", envelope.Error.Message, tt.wantErrorMessage)
			}
		})
	}
}

func TestResponsesOutputHasProgress(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		raw  json.RawMessage
		want bool
	}{
		{name: "absent", raw: nil, want: false},
		{name: "null", raw: json.RawMessage(`null`), want: false},
		{name: "whitespace padded null", raw: json.RawMessage(" \n null\t"), want: false},
		{name: "empty array", raw: json.RawMessage(`[]`), want: false},
		{name: "whitespace padded empty array", raw: json.RawMessage(" \n [ ]\t"), want: false},
		{name: "non-empty array", raw: json.RawMessage(`[{}]`), want: true},
		{name: "object", raw: json.RawMessage(`{}`), want: true},
		{name: "empty string", raw: json.RawMessage(`""`), want: true},
		{name: "whitespace string", raw: json.RawMessage(`"   "`), want: true},
		{name: "non-empty string", raw: json.RawMessage(`"partial"`), want: true},
		{name: "number scalar", raw: json.RawMessage(`0`), want: true},
		{name: "boolean scalar", raw: json.RawMessage(`false`), want: true},
		{name: "whitespace only invalid json", raw: json.RawMessage(" \n\t"), want: true},
		{name: "truncated invalid json", raw: json.RawMessage(`{`), want: true},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := responsesOutputHasProgress(tt.raw); got != tt.want {
				t.Fatalf("responsesOutputHasProgress(%q) = %t, want %t", tt.raw, got, tt.want)
			}
		})
	}
}

func TestExplicitRouteStreamingPreambleProgressDoesNotSwitch(t *testing.T) {
	tests := []struct {
		name          string
		preambleType  string
		responseField string
	}{
		{name: "created with output", preambleType: "response.created", responseField: `"output":[{"type":"message"}]`},
		{name: "created with usage", preambleType: "response.created", responseField: `"usage":{"input_tokens":1,"output_tokens":0,"total_tokens":1}`},
		{name: "created with malformed output", preambleType: "response.created", responseField: `"output":{}`},
		{name: "in progress with output", preambleType: "response.in_progress", responseField: `"output":[{"type":"message"}]`},
		{name: "in progress with usage", preambleType: "response.in_progress", responseField: `"usage":{"input_tokens":1,"output_tokens":0,"total_tokens":1}`},
		{name: "in progress with malformed output", preambleType: "response.in_progress", responseField: `"output":{}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			preamble := fmt.Sprintf("event: %s\ndata: {\"type\":%q,\"response\":{\"id\":\"resp-primary\",%s}}\n\n", tt.preambleType, tt.preambleType, tt.responseField)
			failure := "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp-primary\",\"error\":{\"code\":\"rate_limit_exceeded\",\"message\":\"quota\"}}}\n\n"
			secondary := "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp-secondary\",\"output\":[]}}\n\n"

			var secondaryCalls atomic.Int32
			client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				var body io.ReadCloser
				switch req.URL.Hostname() {
				case "primary.example":
					body = newSplitChunkEOFReadCloser(preamble, failure)
				case "secondary.example":
					secondaryCalls.Add(1)
					body = io.NopCloser(strings.NewReader(secondary))
				default:
					t.Fatalf("unexpected target host %q", req.URL.Hostname())
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       body,
					Request:    req,
				}, nil
			})}

			h, route := explicitRouteTestHandler(t, client, routeModePriorityFailover, 2, 2,
				explicitRouteTestProvider("primary", "https://primary.example", "one"),
				explicitRouteTestProvider("secondary", "https://secondary.example", "two"),
			)
			requestCtx, summary := WithRequestSummary(context.Background())
			ctx := withRouteOperation(requestCtx, newRouteOperation(route, requestCtx))
			resp, err := h.executeExplicitRouteRequest(ctx, route, providerEndpointResponses, []byte(`{"model":"public-model","stream":true}`), nil, "public-model", true)
			if err != nil {
				t.Fatalf("error = %v", err)
			}
			if resp == nil {
				t.Fatal("response = nil, want original primary stream")
			}
			defer func() { _ = resp.Body.Close() }()
			body, readErr := io.ReadAll(resp.Body)
			if readErr != nil {
				t.Fatalf("read response: %v", readErr)
			}
			if !strings.Contains(string(body), "resp-primary") || !strings.Contains(string(body), "response.failed") {
				t.Fatalf("body = %s, want original primary preamble and failure", body)
			}
			if strings.Contains(string(body), "resp-secondary") {
				t.Fatalf("body = %s, unexpectedly contains secondary response", body)
			}
			if got := secondaryCalls.Load(); got != 0 {
				t.Fatalf("secondary calls = %d, want 0", got)
			}
			if got := summary.TargetSwitchCount(); got != 0 {
				t.Fatalf("target switches = %d, want 0", got)
			}
		})
	}
}

func TestExplicitRouteStreamingCleanPreambleStillSwitchesAcrossChunks(t *testing.T) {
	created := "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp-primary\",\"output\":[],\"usage\":{\"input_tokens\":0,\"output_tokens\":0,\"total_tokens\":0}}}\n\n"
	inProgress := "event: response.in_progress\ndata: {\"type\":\"response.in_progress\",\"response\":{\"id\":\"resp-primary\",\"output\":null}}\n\n"
	failure := "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp-primary\",\"error\":{\"code\":\"rate_limit_exceeded\",\"message\":\"quota\"}}}\n\n"
	secondary := "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp-secondary\",\"output\":[]}}\n\n"

	var secondaryCalls atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		var body io.ReadCloser
		switch req.URL.Hostname() {
		case "primary.example":
			body = newSplitChunkEOFReadCloser(created, inProgress, failure)
		case "secondary.example":
			secondaryCalls.Add(1)
			body = io.NopCloser(strings.NewReader(secondary))
		default:
			t.Fatalf("unexpected target host %q", req.URL.Hostname())
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       body,
			Request:    req,
		}, nil
	})}

	h, route := explicitRouteTestHandler(t, client, routeModePriorityFailover, 2, 2,
		explicitRouteTestProvider("primary", "https://primary.example", "one"),
		explicitRouteTestProvider("secondary", "https://secondary.example", "two"),
	)
	requestCtx, summary := WithRequestSummary(context.Background())
	ctx := withRouteOperation(requestCtx, newRouteOperation(route, requestCtx))
	resp, err := h.executeExplicitRouteRequest(ctx, route, providerEndpointResponses, []byte(`{"model":"public-model","stream":true}`), nil, "public-model", true)
	if err != nil {
		t.Fatalf("error = %v", err)
	}
	if resp == nil {
		t.Fatal("response = nil, want secondary stream")
	}
	defer func() { _ = resp.Body.Close() }()
	body, readErr := io.ReadAll(resp.Body)
	if readErr != nil {
		t.Fatalf("read response: %v", readErr)
	}
	if strings.Contains(string(body), "resp-primary") || !strings.Contains(string(body), "resp-secondary") {
		t.Fatalf("body = %s, want only secondary response", body)
	}
	if got := secondaryCalls.Load(); got != 1 {
		t.Fatalf("secondary calls = %d, want 1", got)
	}
	if got := summary.TargetSwitchCount(); got != 1 {
		t.Fatalf("target switches = %d, want 1", got)
	}
}

func TestExplicitRouteStreamingFailureWithNonArrayOutputDoesNotSwitch(t *testing.T) {
	t.Parallel()

	var secondaryCalls atomic.Int32
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"output\":{},\"error\":{\"code\":\"rate_limit_exceeded\",\"message\":\"late quota\"}}}\n\n")
	}))
	defer primary.Close()
	secondary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		secondaryCalls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp-secondary\",\"output\":[]}}\n\n")
	}))
	defer secondary.Close()

	h, route := explicitRouteTestHandler(t, http.DefaultClient, routeModePriorityFailover, 2, 2,
		explicitRouteTestProvider("primary", primary.URL, "one"),
		explicitRouteTestProvider("secondary", secondary.URL, "two"),
	)
	requestCtx, summary := WithRequestSummary(context.Background())
	ctx := withRouteOperation(requestCtx, newRouteOperation(route, requestCtx))
	resp, err := h.executeExplicitRouteRequest(ctx, route, providerEndpointResponses, []byte(`{"model":"public-model","stream":true}`), nil, "public-model", true)
	if err != nil {
		t.Fatalf("error = %v", err)
	}
	if resp == nil {
		t.Fatal("response = nil, want original failed stream")
	}
	defer func() { _ = resp.Body.Close() }()
	body, readErr := io.ReadAll(resp.Body)
	if readErr != nil {
		t.Fatalf("read response: %v", readErr)
	}
	if !strings.Contains(string(body), `"output":{}`) {
		t.Fatalf("body = %s, want original ambiguous output", body)
	}
	if got := secondaryCalls.Load(); got != 0 {
		t.Fatalf("secondary calls = %d, want 0", got)
	}
	if got := summary.TargetSwitchCount(); got != 0 {
		t.Fatalf("target switches = %d, want 0", got)
	}
}

func TestHandleResponses_PrecommitFailureTranslationRecordsUsage(t *testing.T) {
	handler := newRoundTripTestProxyHandler(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header: http.Header{
				"Content-Type": []string{"text/event-stream"},
			},
			Body: io.NopCloser(strings.NewReader("event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp-rate-limit-usage\",\"error\":{\"type\":\"server_error\",\"code\":\"too_many_requests\",\"message\":\"slow down\"},\"usage\":{\"input_tokens\":11,\"output_tokens\":4,\"total_tokens\":15}}}\n\n")),
		}, nil
	}))

	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-5.4","input":"Hello","stream":true}`))
	req.Header.Set("Content-Type", "application/json")
	ctx, summary := WithRequestSummary(req.Context())
	req = req.WithContext(ctx)
	w := httptest.NewRecorder()

	handler.HandleResponses(w, req)

	resp := w.Result()
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusTooManyRequests {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d, want 429, body=%s", resp.StatusCode, body)
	}
	usage := readSummaryForStats(summary)
	if usage.prompt != 11 || usage.completion != 4 || usage.total != 15 {
		t.Fatalf("usage = prompt:%d completion:%d total:%d, want 11/4/15", usage.prompt, usage.completion, usage.total)
	}
}

func TestResponsesFailureHeadersEventValuesReplaceUpstreamCaseInsensitively(t *testing.T) {
	event := responsesWebSocketStreamEvent{Type: "error"}
	event.Error.Headers = map[string]json.RawMessage{
		"Retry-After-Ms": json.RawMessage(`"1200"`),
		"X-Request-Id":   json.RawMessage(`"event-request-id"`),
	}
	upstream := http.Header{
		"retry-after-ms": []string{"9000"},
		"x-request-id":   []string{"upstream-request-id"},
	}

	merged := responsesFailureHeaders(event, upstream)
	if got := headerGetCI(merged, "retry-after-ms"); got != "1200" {
		t.Fatalf("retry-after-ms = %q, want event value 1200; headers=%v", got, merged)
	}
	if got := headerGetCI(merged, "x-request-id"); got != "event-request-id" {
		t.Fatalf("x-request-id = %q, want event value; headers=%v", got, merged)
	}
	for _, name := range []string{"retry-after-ms", "x-request-id"} {
		matchingKeys := 0
		for key := range merged {
			if strings.EqualFold(key, name) {
				matchingKeys++
			}
		}
		if matchingKeys != 1 {
			t.Fatalf("case-insensitive key count for %s = %d, want 1; headers=%v", name, matchingKeys, merged)
		}
	}
}

func TestDecimalMillisecondsToRetryAfterSeconds(t *testing.T) {
	tests := []struct {
		name  string
		value string
		want  string
		ok    bool
	}{
		{name: "empty", value: "", ok: false},
		{name: "zero", value: "000", ok: false},
		{name: "invalid", value: "1000ms", ok: false},
		{name: "subsecond", value: "1", want: "1", ok: true},
		{name: "last subsecond millisecond", value: "999", want: "1", ok: true},
		{name: "exact second", value: "1000", want: "1", ok: true},
		{name: "round up", value: "1001", want: "2", ok: true},
		{name: "carry across prefix", value: "999999", want: "1000", ok: true},
		{name: "leading zeros", value: " 000001001 ", want: "2", ok: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := decimalMillisecondsToRetryAfterSeconds(tt.value)
			if got != tt.want || ok != tt.ok {
				t.Fatalf("decimalMillisecondsToRetryAfterSeconds(%q) = (%q, %v), want (%q, %v)", tt.value, got, ok, tt.want, tt.ok)
			}
		})
	}
}

func TestSelectResponsesRetryAfterPreservesVeryLongDecimalHeaders(t *testing.T) {
	const digits = 64 * 1024

	t.Run("retry-after-ms rounds an arbitrary-length carry", func(t *testing.T) {
		milliseconds := strings.Repeat("9", digits) + "001"
		want := "1" + strings.Repeat("0", digits)
		headers := http.Header{"retry-after-ms": []string{milliseconds}}

		got, source := selectResponsesRetryAfter(headers)
		if got != want || source != "retry-after-ms" {
			t.Fatalf("selectResponsesRetryAfter() returned length/source %d/%q, want %d/%q", len(got), source, len(want), "retry-after-ms")
		}
	})

	t.Run("retry-after seconds strips zeros without a client clamp", func(t *testing.T) {
		want := "8" + strings.Repeat("7", digits-1)
		headers := http.Header{"Retry-After": []string{"000" + want}}

		got, source := selectResponsesRetryAfter(headers)
		if got != want || source != "Retry-After" {
			t.Fatalf("selectResponsesRetryAfter() returned length/source %d/%q, want %d/%q", len(got), source, len(want), "Retry-After")
		}
	})

	t.Run("reset with more digits wins", func(t *testing.T) {
		tokenReset := strings.Repeat("9", digits)
		requestReset := "1" + strings.Repeat("0", digits)
		headers := http.Header{
			"x-ratelimit-remaining-tokens":   []string{"0"},
			"x-ratelimit-reset-tokens":       []string{tokenReset},
			"x-ratelimit-remaining-requests": []string{"0"},
			"x-ratelimit-reset-requests":     []string{"000" + requestReset},
		}

		got, source := selectResponsesRetryAfter(headers)
		if got != requestReset || source != "x-ratelimit-reset-requests" {
			t.Fatalf("selectResponsesRetryAfter() returned length/source %d/%q, want %d/%q", len(got), source, len(requestReset), "x-ratelimit-reset-requests")
		}
	})

	t.Run("lexicographically larger equal-length reset wins", func(t *testing.T) {
		tokenReset := "8" + strings.Repeat("0", digits-1)
		requestReset := "7" + strings.Repeat("9", digits-1)
		headers := http.Header{
			"x-ratelimit-remaining-tokens":   []string{"0"},
			"x-ratelimit-reset-tokens":       []string{tokenReset},
			"x-ratelimit-remaining-requests": []string{"0"},
			"x-ratelimit-reset-requests":     []string{requestReset},
		}

		got, source := selectResponsesRetryAfter(headers)
		if got != tokenReset || source != "x-ratelimit-reset-tokens" {
			t.Fatalf("selectResponsesRetryAfter() returned length/source %d/%q, want %d/%q", len(got), source, len(tokenReset), "x-ratelimit-reset-tokens")
		}
	})
}

func TestDecimalMillisecondsToRetryAfterSecondsVeryLongInputUsesBoundedAllocations(t *testing.T) {
	const digits = 64 * 1024
	value := strings.Repeat("9", digits) + "001"
	want := "1" + strings.Repeat("0", digits)

	var got string
	var ok bool
	allocations := testing.AllocsPerRun(10, func() {
		got, ok = decimalMillisecondsToRetryAfterSeconds(value)
	})
	if !ok || got != want {
		t.Fatalf("very long millisecond conversion returned length/ok %d/%v, want %d/true", len(got), ok, len(want))
	}
	if allocations > 2 {
		t.Fatalf("very long millisecond conversion allocations = %.1f, want at most 2 fixed output allocations", allocations)
	}
}

func TestSelectResponsesRetryAfterRoundsUpHTTPDate(t *testing.T) {
	var now time.Time
	for {
		now = time.Now()
		withinSecond := time.Duration(now.Nanosecond())
		if withinSecond >= 250*time.Millisecond && withinSecond <= 750*time.Millisecond {
			break
		}
		midpoint := now.Truncate(time.Second).Add(500 * time.Millisecond)
		if !midpoint.After(now) {
			midpoint = midpoint.Add(time.Second)
		}
		time.Sleep(time.Until(midpoint))
	}
	retryAt := now.Truncate(time.Second).Add(time.Second)
	headers := http.Header{
		"Retry-After": []string{retryAt.UTC().Format(http.TimeFormat)},
	}

	retryAfter, source := selectResponsesRetryAfter(headers)
	if retryAfter != "1" || source != "Retry-After" {
		t.Fatalf("selectResponsesRetryAfter() = (%q, %q), want (\"1\", \"Retry-After\")", retryAfter, source)
	}
}

var benchmarkRetryAfterSeconds string
var benchmarkRetryAfterOK bool
var benchmarkRetryAfterSource string

func BenchmarkDecimalMillisecondsToRetryAfterSecondsVeryLong(b *testing.B) {
	for _, digits := range []int{1024, 64 * 1024} {
		value := strings.Repeat("9", digits) + "001"
		b.Run(strconv.Itoa(digits)+"-digit-prefix", func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(value)))
			for b.Loop() {
				benchmarkRetryAfterSeconds, benchmarkRetryAfterOK = decimalMillisecondsToRetryAfterSeconds(value)
			}
		})
	}
}

func BenchmarkSelectResponsesRetryAfterVeryLongReset(b *testing.B) {
	for _, digits := range []int{1024, 64 * 1024} {
		tokenReset := "8" + strings.Repeat("0", digits-1)
		requestReset := "7" + strings.Repeat("9", digits-1)
		headers := http.Header{
			"x-ratelimit-remaining-tokens":   []string{"0"},
			"x-ratelimit-reset-tokens":       []string{tokenReset},
			"x-ratelimit-remaining-requests": []string{"0"},
			"x-ratelimit-reset-requests":     []string{requestReset},
		}
		b.Run(strconv.Itoa(digits)+"-digit-resets", func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(tokenReset) + len(requestReset)))
			for b.Loop() {
				benchmarkRetryAfterSeconds, benchmarkRetryAfterSource = selectResponsesRetryAfter(headers)
			}
		})
	}
}

func TestPeekAndForwardResponses_ExhaustedQuotaPreambleCrossesPeekLimitBeforeUncodedFailure(t *testing.T) {
	created := "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp-large-created\",\"metadata\":{\"padding\":\"" + strings.Repeat("x", 96*1024) + "\"}}}\n\n"
	failed := "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp-large-created\",\"error\":{\"message\":\"Your requests have exceeded rate limit.\"}}}\n\n"
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header: http.Header{
			"Content-Type":                 []string{"text/event-stream"},
			"retry-after-ms":               []string{"2169"},
			"x-ratelimit-remaining-tokens": []string{"-36161"},
		},
		Body: io.NopCloser(strings.NewReader(created + failed)),
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"stream":true}`))
	w := httptest.NewRecorder()
	h := &ProxyHandler{log: logger.NewWithWriter(logger.LevelError, io.Discard)}
	peekAndForwardResponsesWithConfig(h, w, req, resp, context.Background(), func() {}, "gpt-5.6-sol", time.Second, responsesPrecommitMaxPeekBytes, "")
	result := w.Result()
	body, _ := io.ReadAll(result.Body)
	if result.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429; body length=%d", result.StatusCode, len(body))
	}
}

func TestPeekAndForwardResponses_ExhaustedQuotaPreambleRetainsHardCap(t *testing.T) {
	created := "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp-capped-created\",\"metadata\":{\"padding\":\"" + strings.Repeat("x", responsesPrecommitHeldPreambleMaxBytes+64*1024) + "\"}}}\n\n"
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header: http.Header{
			"Content-Type":                 []string{"text/event-stream"},
			"retry-after-ms":               []string{"2169"},
			"x-ratelimit-remaining-tokens": []string{"-36161"},
		},
		Body: io.NopCloser(strings.NewReader(created)),
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"stream":true}`))
	w := httptest.NewRecorder()
	h := &ProxyHandler{log: logger.NewWithWriter(logger.LevelError, io.Discard)}
	peekAndForwardResponsesWithConfig(h, w, req, resp, context.Background(), func() {}, "gpt-5.6-sol", time.Second, responsesPrecommitMaxPeekBytes, "")
	result := w.Result()
	body, _ := io.ReadAll(result.Body)
	if result.StatusCode != http.StatusOK || string(body) != created {
		t.Fatalf("status = %d body length=%d, want passthrough 200 body length=%d", result.StatusCode, len(body), len(created))
	}
}

func TestPeekAndForwardResponses_TranslatesFailureAtEOFWithoutSSEDelimiter(t *testing.T) {
	raw := "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp-eof-rate-limit\",\"error\":{\"code\":\"too_many_requests\",\"message\":\"slow down\"}}}"
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(raw)),
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"stream":true}`))
	w := httptest.NewRecorder()
	h := &ProxyHandler{log: logger.NewWithWriter(logger.LevelError, io.Discard)}

	peekAndForwardResponsesWithConfig(h, w, req, resp, context.Background(), func() {}, "gpt-5.6-sol", time.Second, responsesPrecommitMaxPeekBytes, "")

	result := w.Result()
	body, _ := io.ReadAll(result.Body)
	if result.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429; body=%s", result.StatusCode, body)
	}
}

func TestPeekAndForwardResponses_TranslatedFailureRecordsPartialUsage(t *testing.T) {
	raw := "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp-precommit-usage\",\"error\":{\"code\":\"too_many_requests\",\"message\":\"slow down\"},\"usage\":{\"input_tokens\":11,\"output_tokens\":4,\"total_tokens\":15}}}\n\n"
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(raw)),
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"stream":true}`))
	ctx, summary := WithRequestSummary(req.Context())
	req = req.WithContext(ctx)
	w := httptest.NewRecorder()
	h := &ProxyHandler{log: logger.NewWithWriter(logger.LevelError, io.Discard)}

	peekAndForwardResponsesWithConfig(h, w, req, resp, context.Background(), func() {}, "gpt-5.6-sol", time.Second, responsesPrecommitMaxPeekBytes, "")

	if got := w.Result().StatusCode; got != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", got)
	}
	usage := readSummaryForStats(summary)
	if usage.prompt != 11 || usage.completion != 4 || usage.total != 15 {
		t.Fatalf("usage = prompt:%d completion:%d total:%d, want 11/4/15", usage.prompt, usage.completion, usage.total)
	}
}

func TestPeekAndForwardResponses_CompleteFailurePrecedesMaxPeekBytes(t *testing.T) {
	t.Parallel()

	raw := "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"too_many_requests\",\"message\":\"" + strings.Repeat("x", 128) + "\"}}}\n\n"
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(raw)),
	}

	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"stream":true}`))
	w := httptest.NewRecorder()
	h := &ProxyHandler{log: logger.New(logger.LevelInfo)}

	peekAndForwardResponsesWithConfig(h, w, req, resp, context.Background(), func() {}, "gpt-5.4", 50*time.Millisecond, 32, "")

	result := w.Result()
	if result.StatusCode != http.StatusTooManyRequests {
		body, _ := io.ReadAll(result.Body)
		t.Fatalf("status = %d, want 429: %s", result.StatusCode, body)
	}
	body, _ := io.ReadAll(result.Body)
	if !bytes.Contains(body, []byte(`"type":"rate_limit_error"`)) {
		t.Fatalf("translated body = %q, want rate_limit_error", body)
	}
}

func TestPeekAndForwardResponses_FailsOpenOnPeekTimeout(t *testing.T) {
	t.Parallel()

	body := &timeoutReadCloser{}
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       body,
	}

	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"stream":true}`))
	w := httptest.NewRecorder()
	h := &ProxyHandler{log: logger.New(logger.LevelInfo)}

	peekAndForwardResponsesWithConfig(h, w, req, resp, context.Background(), func() {}, "gpt-5.4", 20*time.Millisecond, 1024, "")

	result := w.Result()
	if result.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(result.Body)
		t.Fatalf("status = %d, want 200: %s", result.StatusCode, raw)
	}
	raw, _ := io.ReadAll(result.Body)
	want := ": keepalive\n\nevent: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp-timeout\"}}\n\n"
	if string(raw) != want {
		t.Fatalf("body = %q, want %q", string(raw), want)
	}
}

func TestPeekAndForwardResponses_ClientDisconnectDuringPeekClosesUpstream(t *testing.T) {
	t.Parallel()

	body := newBlockingReadCloser()
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       body,
	}

	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"stream":true}`)).WithContext(ctx)
	w := httptest.NewRecorder()
	h := &ProxyHandler{log: logger.New(logger.LevelInfo)}

	done := make(chan struct{})
	go func() {
		defer close(done)
		peekAndForwardResponsesWithConfig(h, w, req, resp, context.Background(), func() {}, "gpt-5.4", time.Second, 1024, "")
	}()

	cancel()

	select {
	case <-done:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("handler did not return after client disconnect")
	}

	select {
	case <-body.closed:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("upstream body was not closed")
	}
}

func TestResponsesPreparedBodyCloseUnblocksCompletedPumpWithQueuedTrailingData(t *testing.T) {
	prefix := []byte("event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp-1\"}}\n\n" +
		"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp-1\"}}\n\n")
	trailing := append([]byte("data: "), bytes.Repeat([]byte("x"), 1<<20)...)
	trailing = append(trailing, '\n', '\n')

	pr, pw := io.Pipe()
	chunkCh := make(chan responsesPeekChunk, 1)
	chunkCh <- responsesPeekChunk{data: trailing}
	abortCh := make(chan struct{})
	var abortOnce sync.Once
	body := &responsesPreparedBody{
		reader: pr,
		closeFn: func() {
			abortOnce.Do(func() { close(abortCh) })
		},
	}

	pumpDone := make(chan struct{})
	go func() {
		defer close(pumpDone)
		writePrefixAndDrainResponsesStream(pw, prefix, chunkCh, abortCh, false, nil)
	}()

	err := consumeResponsesSSEData(body, func(data string) error {
		if strings.Contains(data, `"type":"response.completed"`) {
			return errResponsesWebSocketStreamTerminal
		}
		return nil
	})
	if !errors.Is(err, errResponsesWebSocketStreamTerminal) {
		t.Fatalf("consumeResponsesSSEData error = %v, want terminal sentinel", err)
	}

	deadline := time.Now().Add(time.Second)
	for len(chunkCh) != 0 {
		if time.Now().After(deadline) {
			t.Fatal("pump did not dequeue separately queued trailing data")
		}
		time.Sleep(time.Millisecond)
	}
	select {
	case <-pumpDone:
		t.Fatal("pump unexpectedly exited before the prepared body was closed")
	default:
	}

	if err := body.Close(); err != nil {
		t.Fatalf("prepared body Close() error = %v", err)
	}
	select {
	case <-pumpDone:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("closing prepared body did not unblock pump blocked in pipe write")
	}
}

func TestRunResponsesPeekPump_CompletedWithQueuedTrailingDataAlwaysExits(t *testing.T) {
	for iteration := range 50 {
		upstream := newCompletedThenTrailingReadCloser()
		pr, pw := io.Pipe()
		peekDone := make(chan peekResult, 1)
		commitCh := make(chan struct{})
		abortCh := make(chan struct{})
		var abortOnce sync.Once
		abort := func() {
			abortOnce.Do(func() {
				close(abortCh)
				_ = upstream.Close()
			})
		}
		body := &responsesPreparedBody{reader: pr, closeFn: abort}
		pumpDone := make(chan struct{})
		go func() {
			defer close(pumpDone)
			runResponsesPeekPump(upstream, pw, http.Header{}, peekDone, newResponsesPeekState(), commitCh, abortCh, make(chan struct{}), responsesPrecommitMaxPeekBytes)
		}()

		select {
		case result := <-peekDone:
			if result.decision != responsesPeekDecisionPassthrough {
				t.Fatalf("iteration %d peek decision = %v, want passthrough", iteration, result.decision)
			}
		case <-time.After(time.Second):
			t.Fatalf("iteration %d timed out waiting for peek decision", iteration)
		}
		select {
		case <-upstream.trailingQueued:
		case <-time.After(time.Second):
			t.Fatalf("iteration %d trailing data was not separately queued", iteration)
		}
		close(commitCh)

		err := consumeResponsesSSEData(body, func(data string) error {
			if strings.Contains(data, `"type":"response.completed"`) {
				return errResponsesWebSocketStreamTerminal
			}
			return nil
		})
		if !errors.Is(err, errResponsesWebSocketStreamTerminal) {
			t.Fatalf("iteration %d consume error = %v, want terminal sentinel", iteration, err)
		}
		if err := body.Close(); err != nil {
			t.Fatalf("iteration %d prepared body Close() error = %v", iteration, err)
		}
		select {
		case <-pumpDone:
		case <-time.After(500 * time.Millisecond):
			t.Fatalf("iteration %d prepared-stream pump did not exit", iteration)
		}
		select {
		case <-upstream.readerDone:
		case <-time.After(500 * time.Millisecond):
			t.Fatalf("iteration %d upstream reader goroutine did not exit", iteration)
		}
	}
}

func cloneHeader(src http.Header) http.Header {
	dst := make(http.Header, len(src))
	for key, values := range src {
		dst[key] = append([]string(nil), values...)
	}
	return dst
}

type timeoutReadCloser struct {
	mu     sync.Mutex
	step   int
	closed chan struct{}
	once   sync.Once
}

func (r *timeoutReadCloser) Read(p []byte) (int, error) {
	r.mu.Lock()
	step := r.step
	r.step++
	if r.closed == nil {
		r.closed = make(chan struct{})
	}
	closed := r.closed
	r.mu.Unlock()

	switch step {
	case 0:
		return copy(p, []byte(": keepalive\n\n")), nil
	case 1:
		timer := time.NewTimer(60 * time.Millisecond)
		defer timer.Stop()
		select {
		case <-timer.C:
			return copy(p, []byte("event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp-timeout\"}}\n\n")), nil
		case <-closed:
			return 0, io.EOF
		}
	default:
		return 0, io.EOF
	}
}

func (r *timeoutReadCloser) Close() error {
	r.once.Do(func() {
		r.mu.Lock()
		if r.closed == nil {
			r.closed = make(chan struct{})
		}
		close(r.closed)
		r.mu.Unlock()
	})
	return nil
}

type blockingReadCloser struct {
	closed chan struct{}
	once   sync.Once
}

type completedThenTrailingReadCloser struct {
	mu             sync.Mutex
	step           int
	closed         chan struct{}
	closeOnce      sync.Once
	trailingQueued chan struct{}
	trailingOnce   sync.Once
	readerDone     chan struct{}
	readerDoneOnce sync.Once
}

func newCompletedThenTrailingReadCloser() *completedThenTrailingReadCloser {
	return &completedThenTrailingReadCloser{
		closed:         make(chan struct{}),
		trailingQueued: make(chan struct{}),
		readerDone:     make(chan struct{}),
	}
}

func (r *completedThenTrailingReadCloser) Read(p []byte) (int, error) {
	r.mu.Lock()
	step := r.step
	r.step++
	r.mu.Unlock()

	switch step {
	case 0:
		return copy(p, []byte("event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp-queued\"}}\n\n"+
			"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp-queued\"}}\n\n")), nil
	case 1:
		return copy(p, []byte("data: trailing-after-completed\n\n")), nil
	default:
		r.trailingOnce.Do(func() { close(r.trailingQueued) })
		<-r.closed
		r.readerDoneOnce.Do(func() { close(r.readerDone) })
		return 0, io.EOF
	}
}

func (r *completedThenTrailingReadCloser) Close() error {
	r.closeOnce.Do(func() { close(r.closed) })
	return nil
}

func newBlockingReadCloser() *blockingReadCloser {
	return &blockingReadCloser{closed: make(chan struct{})}
}

func (r *blockingReadCloser) Read(p []byte) (int, error) {
	<-r.closed
	return 0, io.EOF
}

func (r *blockingReadCloser) Close() error {
	r.once.Do(func() {
		close(r.closed)
	})
	return nil
}

func TestStreamResponsesPipeRecordsUsage(t *testing.T) {
	sse := "event: response.created\n" +
		"data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp-1\"}}\n\n" +
		"event: response.completed\n" +
		"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp-1\"," +
		"\"usage\":{\"input_tokens\":210,\"output_tokens\":75,\"total_tokens\":285," +
		"\"input_tokens_details\":{\"cached_tokens\":40}," +
		"\"output_tokens_details\":{\"reasoning_tokens\":18}}}}\n\n"

	ctx, summary := WithRequestSummary(context.Background())
	rec := httptest.NewRecorder()
	h := &ProxyHandler{log: logger.New(logger.LevelInfo)}

	streamResponsesPipeWithFailureLog(ctx, h, rec, strings.NewReader(sse), http.Header{}, nil, "")

	d := readSummaryForStats(summary)
	if d.prompt != 210 || d.completion != 75 || d.total != 285 {
		t.Fatalf("streamed usage not recorded: prompt=%d completion=%d total=%d", d.prompt, d.completion, d.total)
	}
	if d.cached != 40 || d.reasoning != 18 {
		t.Fatalf("streamed detail usage not recorded: cached=%d reasoning=%d", d.cached, d.reasoning)
	}
	if got := rec.Body.String(); got != sse {
		t.Fatalf("stream body altered.\n got: %q\nwant: %q", got, sse)
	}
}

func TestStreamResponsesPipeCancellationAccounting(t *testing.T) {
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	expired, stop := context.WithTimeout(t.Context(), 0)
	defer stop()
	delta := responsesRouteSSE("response.output_text.delta", `{"type":"response.output_text.delta","delta":"hello"}`)
	for _, tc := range []struct {
		name       string
		ctx        context.Context
		readErr    error
		writer     http.ResponseWriter
		wantStatus int
	}{
		{"disconnect with transport reset", canceled, io.ErrUnexpectedEOF, httptest.NewRecorder(), 499},
		{"deadline with canceled read", expired, context.Canceled, httptest.NewRecorder(), 0},
		{"client write failure", canceled, io.EOF, &chatStreamFailingResponseWriter{writeErr: context.Canceled}, 0},
		{"independent reset", t.Context(), io.ErrUnexpectedEOF, httptest.NewRecorder(), http.StatusBadGateway},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, summary := WithRequestSummary(tc.ctx)
			body := io.MultiReader(strings.NewReader(delta), iotest.ErrReader(tc.readErr))
			streamResponsesPipeWithFailureLog(ctx, nil, tc.writer, body, nil, nil, "")
			if got := summary.FailureStatus(); got != tc.wantStatus {
				t.Fatalf("FailureStatus = %d, want %d", got, tc.wantStatus)
			}
		})
	}
}

func TestStreamResponsesPipeTerminalSurvivesWriteFailure(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	ctx, summary := WithRequestSummary(ctx)
	completed := responsesRouteSSE("response.completed", `{"type":"response.completed","response":{"usage":{"total_tokens":9}}}`)
	lifecycle := streamLifecycleHooks{
		transportCanceled: func() bool { return true },
		suppressStats:     func() { t.Fatal("suppressed a completed stream") },
	}
	streamResponsesPipeWithFailureLog(ctx, nil, &failingResponseWriter{header: make(http.Header)}, strings.NewReader(completed), nil, nil, "", lifecycle)
	if got := readSummaryForStats(summary); got.total != 9 || summary.FailureStatus() != 0 {
		t.Fatalf("usage=%d failure=%d, want 9 and 0", got.total, summary.FailureStatus())
	}
}

func TestStreamResponsesPipeFragmentedTerminalAfterBurst(t *testing.T) {
	const delta = "event: response.output_text.delta\ndata: " + `{"type":"response.output_text.delta","delta":"a"}` + "\n\n"
	burst := strings.Repeat(delta, 32) + "event: response.completed\r\n"
	data := `data: {"type":"response.completed","response":{"usage":{"total_tokens":9}}}`
	for _, tc := range []struct {
		name       string
		end        string
		err        error
		wantStatus int
		wantUsage  int
	}{
		{"split delimiter before reset", "\r\n\r\n", io.ErrUnexpectedEOF, 0, 9},
		{"clean EOF", "", io.EOF, 0, 9},
		{"reset before delimiter", "\r\n\r", io.ErrUnexpectedEOF, http.StatusBadGateway, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, summary := WithRequestSummary(t.Context())
			body := io.MultiReader(strings.NewReader(burst), iotest.OneByteReader(strings.NewReader(data+tc.end)), iotest.ErrReader(tc.err))
			w := httptest.NewRecorder()
			streamResponsesPipeWithFailureLog(ctx, nil, w, body, nil, nil, "")
			if w.Body.String() != burst+data+tc.end || !w.Flushed {
				t.Fatal("fragmented stream not forwarded intact and flushed")
			}
			if got := summary.FailureStatus(); got != tc.wantStatus {
				t.Fatalf("FailureStatus = %d, want %d", got, tc.wantStatus)
			}
			if got := readSummaryForStats(summary).total; got != tc.wantUsage {
				t.Fatalf("total usage = %d, want %d", got, tc.wantUsage)
			}
		})
	}
}

func TestResponsesFailureTapUsageSpansOverflowTransition(t *testing.T) {
	const prefix = "event: response.completed\ndata: " + `{"type":"response.completed","response":{"output":"`
	const partial = `","usage":{"input_tokens":7,`
	ctx, summary := WithRequestSummary(t.Context())
	tap := newResponsesFailureTap(ctx, nil, nil, nil, "")
	_, _ = tap.Write([]byte(prefix + strings.Repeat("x", responsesFailureTapMaxBuffer-len(prefix))))
	_, _ = tap.Write([]byte(partial))
	_, _ = tap.Write([]byte(`"output_tokens":2,"total_tokens":9}}}` + "\r\n\r"))
	_, _ = tap.Write([]byte("\ndata: [DONE]\n\n"))
	usage := readSummaryForStats(summary)
	if !tap.completedCleanly() || usage.prompt != 7 || usage.completion != 2 || usage.total != 9 {
		t.Fatalf("terminal = %t, usage = %d/%d/%d, want completed with 7/2/9", tap.completedCleanly(), usage.prompt, usage.completion, usage.total)
	}
}

func TestStreamResponsesPipeClassifiesUncodedRateLimitFromHeaders(t *testing.T) {
	sse := "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp-late-uncoded-rate-limit\",\"error\":{\"message\":\"Your requests have exceeded rate limit.\"}}}\n\n"
	headers := http.Header{
		"retry-after-ms":               []string{"2169"},
		"x-ratelimit-remaining-tokens": []string{"-36161"},
	}
	ctx, summary := WithRequestSummary(context.Background())
	rec := httptest.NewRecorder()
	streamResponsesPipeWithFailureLog(ctx, &ProxyHandler{log: logger.New(logger.LevelError)}, rec, strings.NewReader(sse), headers, nil, "")
	if got := summary.FailureStatus(); got != http.StatusTooManyRequests {
		t.Fatalf("FailureStatus = %d, want 429", got)
	}
	if got := rec.Body.String(); got != sse {
		t.Fatalf("stream body altered. got %q want %q", got, sse)
	}
}

func TestStreamResponsesPipeClassifiesTopLevelErrorEvent(t *testing.T) {
	sse := "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"partial\"}\n\n" +
		"event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"too_many_requests\",\"code\":\"no_capacity\",\"message\":\"No capacity is available.\",\"headers\":{\"retry-after-ms\":\"1200\"}},\"response\":{\"id\":\"resp-error-usage\",\"usage\":{\"input_tokens\":11,\"output_tokens\":4,\"total_tokens\":15}}}\n\n"
	ctx, summary := WithRequestSummary(context.Background())
	rec := httptest.NewRecorder()
	tap := newResponsesFailureTap(ctx, &ProxyHandler{log: logger.NewWithWriter(logger.LevelError, io.Discard)}, nil, nil, "")

	if _, err := tap.Write([]byte(sse)); err != nil {
		t.Fatalf("tap.Write() error = %v", err)
	}
	if !tap.completedCleanly() {
		t.Fatal("top-level error event was not treated as terminal")
	}
	if got := summary.FailureStatus(); got != http.StatusTooManyRequests {
		t.Fatalf("FailureStatus = %d, want 429", got)
	}
	usage := readSummaryForStats(summary)
	if usage.prompt != 11 || usage.completion != 4 || usage.total != 15 {
		t.Fatalf("tap usage = prompt:%d completion:%d total:%d, want 11/4/15", usage.prompt, usage.completion, usage.total)
	}

	streamCtx, streamSummary := WithRequestSummary(context.Background())
	streamResponsesPipeWithFailureLog(streamCtx, &ProxyHandler{log: logger.NewWithWriter(logger.LevelError, io.Discard)}, rec, strings.NewReader(sse), nil, nil, "")
	if got := streamSummary.FailureStatus(); got != http.StatusTooManyRequests {
		t.Fatalf("stream FailureStatus = %d, want 429", got)
	}
	streamUsage := readSummaryForStats(streamSummary)
	if streamUsage.prompt != 11 || streamUsage.completion != 4 || streamUsage.total != 15 {
		t.Fatalf("stream usage = prompt:%d completion:%d total:%d, want 11/4/15", streamUsage.prompt, streamUsage.completion, streamUsage.total)
	}
	if got, want := rec.Body.String(), sse+responsesFailedTestEvent("no_capacity", "No capacity is available."); got != want {
		t.Fatalf("stream body = %q, want %q", got, want)
	}
}

func TestStreamResponsesPipeNormalizesEventNameForUntypedNestedError(t *testing.T) {
	sse := "event: error\ndata: {\"error\":{\"type\":\"too_many_requests\",\"code\":\"no_capacity\",\"message\":\"No capacity is available.\",\"headers\":{\"retry-after-ms\":\"1200\"}}}\n\n"
	ctx, summary := WithRequestSummary(context.Background())
	rec := httptest.NewRecorder()

	streamResponsesPipeWithFailureLog(ctx, &ProxyHandler{log: logger.NewWithWriter(logger.LevelError, io.Discard)}, rec, strings.NewReader(sse), nil, nil, "")

	if got := summary.FailureStatus(); got != http.StatusTooManyRequests {
		t.Fatalf("FailureStatus = %d, want 429", got)
	}
	if got, want := rec.Body.String(), sse+responsesFailedTestEvent("no_capacity", "No capacity is available."); got != want {
		t.Fatalf("stream body = %q, want %q", got, want)
	}
}

func responsesFailedTestEvent(code, message string) string {
	data, _ := json.Marshal(map[string]any{"type": "response.failed", "response": map[string]any{
		"object": "response", "status": "failed", "output": []any{},
		"error": map[string]string{"code": code, "message": message},
	}})
	return "event: response.failed\ndata: " + string(data) + "\n\n"
}

func TestStreamResponsesPipeFollowsTerminalErrorWithResponseFailed(t *testing.T) {
	const delta = "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"partial\"}\n\n"
	const cyberMessage = "This content was flagged for possible cybersecurity risk. If this seems wrong, try rephrasing your request."
	cyberEvent, _ := json.Marshal(map[string]string{
		"type":    "error",
		"code":    "content_filter",
		"message": `reading responses stream: reading SSE event: {"error":{"message":"` + cyberMessage + `"}}`,
	})
	copilotCyber := delta + "event: error\ndata: " + string(cyberEvent) + "\n\n"
	filtered := delta + "event: error\ndata: {\"type\":\"error\",\"code\":\"content_filter\",\"message\":\"The response was filtered.\"}\n\n"
	oversized := delta + "event: error\ndata: {\"type\":\"error\",\"code\":\"content_filter\",\"message\":\"" + strings.Repeat("x", openAIStreamScannerMaxBuffer+4096) + "\"}\n\n"

	tests := []struct {
		name string
		body io.Reader
		want string
	}{
		{
			name: "copilot cybersecurity flag becomes cyber_policy",
			body: strings.NewReader(copilotCyber),
			want: copilotCyber + responsesFailedTestEvent("cyber_policy", cyberMessage),
		},
		{
			name: "other content filters keep their code and message",
			body: strings.NewReader(filtered),
			want: filtered + responsesFailedTestEvent("content_filter", "The response was filtered."),
		},
		{
			name: "transport reset after the error event",
			body: io.MultiReader(strings.NewReader(filtered), iotest.ErrReader(errors.New("connection reset"))),
			want: filtered + responsesFailedTestEvent("content_filter", "The response was filtered."),
		},
		{
			name: "upstream response.failed after the error event is not duplicated",
			body: strings.NewReader(filtered + responsesFailedTestEvent("content_filter", "The response was filtered.")),
			want: filtered + responsesFailedTestEvent("content_filter", "The response was filtered."),
		},
		{
			name: "unterminated upstream response.failed at EOF is not duplicated",
			body: strings.NewReader(filtered + strings.TrimSuffix(responsesFailedTestEvent("content_filter", "The response was filtered."), "\n\n")),
			want: filtered + strings.TrimSuffix(responsesFailedTestEvent("content_filter", "The response was filtered."), "\n\n"),
		},
		{
			name: "oversized error event passes through without a failure built from fragments",
			body: strings.NewReader(oversized),
			want: oversized,
		},
		{
			name: "unterminated upstream response.completed at EOF is not followed by a failure",
			body: strings.NewReader(filtered + `data: {"type":"response.completed","response":{"id":"resp_fake","status":"completed","output":[]}}`),
			want: filtered + `data: {"type":"response.completed","response":{"id":"resp_fake","status":"completed","output":[]}}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			streamResponsesPipeWithFailureLog(context.Background(), &ProxyHandler{log: logger.NewWithWriter(logger.LevelError, io.Discard)}, rec, tt.body, nil, nil, "")
			if got := rec.Body.String(); got != tt.want {
				t.Fatalf("stream body = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestStreamResponsesPipeFinalizesTerminalAtEOFWithoutDelimiter(t *testing.T) {
	tests := []struct {
		name       string
		sse        string
		wantStatus int
		wantUsage  responsesUsage
	}{
		{
			name:      "completed",
			sse:       "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp-eof-completed\",\"usage\":{\"input_tokens\":7,\"output_tokens\":3,\"total_tokens\":10}}}",
			wantUsage: responsesUsage{InputTokens: 7, OutputTokens: 3, TotalTokens: 10},
		},
		{
			name:       "failed",
			sse:        "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp-eof-failed\",\"error\":{\"type\":\"server_error\",\"code\":\"too_many_requests\",\"message\":\"slow down\"}}}",
			wantStatus: http.StatusTooManyRequests,
		},
		{
			name:       "incomplete",
			sse:        "event: response.incomplete\ndata: {\"type\":\"response.incomplete\",\"response\":{\"id\":\"resp-eof-incomplete\",\"incomplete_details\":{\"reason\":\"max_output_tokens\"}}}",
			wantStatus: http.StatusConflict,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, summary := WithRequestSummary(context.Background())
			rec := httptest.NewRecorder()
			streamResponsesPipeWithFailureLog(ctx, &ProxyHandler{log: logger.NewWithWriter(logger.LevelError, io.Discard)}, rec, strings.NewReader(tt.sse), nil, nil, "")

			if got := summary.FailureStatus(); got != tt.wantStatus {
				t.Fatalf("FailureStatus = %d, want %d", got, tt.wantStatus)
			}
			if got := rec.Body.String(); got != tt.sse {
				t.Fatalf("stream body altered. got %q want %q", got, tt.sse)
			}
			if !tt.wantUsage.isZero() {
				usage := readSummaryForStats(summary)
				if usage.prompt != tt.wantUsage.InputTokens || usage.completion != tt.wantUsage.OutputTokens || usage.total != tt.wantUsage.TotalTokens {
					t.Fatalf("usage = prompt:%d completion:%d total:%d, want %d/%d/%d", usage.prompt, usage.completion, usage.total, tt.wantUsage.InputTokens, tt.wantUsage.OutputTokens, tt.wantUsage.TotalTokens)
				}
			}
		})
	}
}

func TestStreamResponsesPipeRecordsUsageFromFailedAndIncomplete(t *testing.T) {
	for _, tt := range []struct {
		name       string
		event      string
		wantStatus int
	}{
		{
			name:       "failed",
			event:      `{"type":"response.failed","response":{"id":"resp-failed-usage","error":{"type":"server_error","code":"too_many_requests","message":"slow down"},"usage":{"input_tokens":11,"output_tokens":4,"total_tokens":15}}}`,
			wantStatus: http.StatusTooManyRequests,
		},
		{
			name:       "incomplete",
			event:      `{"type":"response.incomplete","response":{"id":"resp-incomplete-usage","incomplete_details":{"reason":"max_output_tokens"},"usage":{"input_tokens":13,"output_tokens":5,"total_tokens":18}}}`,
			wantStatus: http.StatusConflict,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			sse := "event: response." + tt.name + "\ndata: " + tt.event + "\n\n"
			ctx, summary := WithRequestSummary(context.Background())
			rec := httptest.NewRecorder()
			streamResponsesPipeWithFailureLog(ctx, &ProxyHandler{log: logger.New(logger.LevelError)}, rec, strings.NewReader(sse), nil, nil, "")

			usage := readSummaryForStats(summary)
			if usage.prompt == 0 || usage.completion == 0 || usage.total == 0 {
				t.Fatalf("terminal usage was not recorded: prompt=%d completion=%d total=%d", usage.prompt, usage.completion, usage.total)
			}
			if got := summary.FailureStatus(); got != tt.wantStatus {
				t.Fatalf("FailureStatus = %d, want %d", got, tt.wantStatus)
			}
		})
	}
}

func TestPeekAndForwardResponses_ChunkingIndependentNormalWireFormatStress(t *testing.T) {
	created := "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp-normal-split\"}}\n\n"
	failed := "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp-normal-split\",\"error\":{\"type\":\"server_error\",\"code\":\"too_many_requests\",\"message\":\"slow down\"}}}\n\n"
	wantBody := created + failed
	deliveries := []struct {
		name string
		body func() io.ReadCloser
	}{
		{name: "coalesced", body: func() io.ReadCloser { return io.NopCloser(strings.NewReader(wantBody)) }},
		{name: "split", body: func() io.ReadCloser { return newSplitChunkEOFReadCloser(created, failed) }},
	}
	for _, delivery := range deliveries {
		t.Run(delivery.name, func(t *testing.T) {
			for i := 0; i < 50; i++ {
				resp := &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       delivery.body(),
				}
				req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"stream":true}`))
				w := httptest.NewRecorder()
				h := &ProxyHandler{log: logger.NewWithWriter(logger.LevelError, io.Discard)}

				peekAndForwardResponsesWithConfig(h, w, req, resp, context.Background(), func() {}, "gpt-5.4", 50*time.Millisecond, responsesPrecommitMaxPeekBytes, "")

				result := w.Result()
				body, _ := io.ReadAll(result.Body)
				_ = result.Body.Close()
				if result.StatusCode != http.StatusOK || string(body) != wantBody {
					t.Fatalf("iteration %d produced status=%d body=%q, want SSE 200 body=%q", i, result.StatusCode, body, wantBody)
				}
			}
		})
	}
}

type splitChunkEOFReadCloser struct {
	chunks [][]byte
	index  int
	offset int
}

func newSplitChunkEOFReadCloser(chunks ...string) *splitChunkEOFReadCloser {
	r := &splitChunkEOFReadCloser{}
	for _, chunk := range chunks {
		r.chunks = append(r.chunks, []byte(chunk))
	}
	return r
}

func (r *splitChunkEOFReadCloser) Read(p []byte) (int, error) {
	if r.index >= len(r.chunks) {
		return 0, io.EOF
	}
	chunk := r.chunks[r.index]
	n := copy(p, chunk[r.offset:])
	r.offset += n
	if r.offset == len(chunk) {
		r.index++
		r.offset = 0
	}
	return n, nil
}

func (r *splitChunkEOFReadCloser) Close() error { return nil }

func TestPeekAndForwardResponses_LifecycleCancellationWakesPrecommitAwait(t *testing.T) {
	run := func(t *testing.T, prefix string, cancelNearTimeout bool) {
		t.Helper()
		upstreamCtx, cancelUpstream := context.WithCancelCause(context.Background())
		defer cancelUpstream(context.Canceled)
		body := newLifecyclePeekBlockBody(upstreamCtx, prefix)
		h := &ProxyHandler{}
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"stream":true}`))
		ctx, summary := WithRequestSummary(req.Context())
		req = req.WithContext(ctx)
		w := httptest.NewRecorder()
		if !cancelNearTimeout {
			body.onBlocked = func() { cancelUpstream(errProxyLifecycleShutdown) }
		}
		done := make(chan struct{})
		start := time.Now()
		go func() {
			defer close(done)
			peekAndForwardResponsesWithConfig(
				h,
				w,
				req,
				&http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: newLifecycleAwareReadCloser(body, upstreamCtx)},
				upstreamCtx,
				func() {},
				"gpt-5.4",
				100*time.Millisecond,
				responsesPrecommitMaxPeekBytes,
				"",
				streamLifecycleHooks{
					transportCanceled: func() bool { return false },
					suppressStats:     func() { suppressRequestStats(ctx) },
					writePrecommitShutdown: func() {
						h.WriteShutdownServiceUnavailable(w, req)
					},
				},
			)
		}()
		<-body.blocked
		if cancelNearTimeout {
			time.Sleep(80 * time.Millisecond)
			cancelStarted := time.Now()
			cancelUpstream(errProxyLifecycleShutdown)
			select {
			case <-done:
				if elapsed := time.Since(cancelStarted); elapsed > 75*time.Millisecond {
					t.Fatalf("cancellation wake elapsed = %v, want prompt return before timeout path", elapsed)
				}
			case <-time.After(time.Second):
				t.Fatal("timed out waiting for precommit cancellation")
			}
		} else {
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("timed out waiting for initial-event cancellation")
			}
		}
		if w.Result().StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503: %s", w.Result().StatusCode, w.Body.String())
		}
		if !summary.StatsSuppressed() {
			t.Fatal("precommit lifecycle cancellation was not stats-suppressed")
		}
		if cancelNearTimeout && time.Since(start) >= 200*time.Millisecond {
			t.Fatalf("total elapsed = %v, cancellation did not wake precommit await", time.Since(start))
		}
	}

	t.Run("cancellation just before peek timeout", func(t *testing.T) {
		run(t, "", true)
	})
	t.Run("initial event then blocked read", func(t *testing.T) {
		run(t, "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp-initial-only\"}}\n\n", false)
	})
}

func TestPeekAndForwardResponses_PrecommitAwaitTerminationOverHTTP(t *testing.T) {
	type handlerResult struct {
		status  int
		summary *RequestSummary
	}
	type requestControl struct {
		body          *precommitBlockingReadCloser
		cancel        context.CancelFunc
		cancelInbound context.CancelFunc
	}

	run := func(t *testing.T, mode string) (*http.Response, handlerResult, statsSnapshot, string, error) {
		t.Helper()

		var logs bytes.Buffer
		h := &ProxyHandler{
			log:   logger.NewWithWriter(logger.LevelDebug, &logs),
			stats: newStatsCollector(),
		}
		controlCh := make(chan requestControl, 1)
		resultCh := make(chan handlerResult, 1)
		downstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			timeout := time.Hour
			if mode == "deadline" {
				timeout = 50 * time.Millisecond
			}
			upstreamCtx, upstreamCancel := h.newLifecycleUpstreamContext(timeout)
			body := newPrecommitBlockingReadCloser()
			inboundCtx, cancelInbound := context.WithCancel(r.Context())
			defer cancelInbound()
			controlCh <- requestControl{body: body, cancel: upstreamCancel, cancelInbound: cancelInbound}

			ctx, summary := WithRequestSummary(inboundCtx)
			summary.setRoute("responses", "gpt-5.4", true)
			summary.setProvider("copilot", "copilot")
			r = r.WithContext(ctx)
			tracked := &precommitStatusResponseWriter{ResponseWriter: w}
			lifecycleBody := newLifecycleAwareReadCloser(body, upstreamCtx)
			peekAndForwardResponsesWithConfig(
				h,
				tracked,
				r,
				&http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       lifecycleBody,
				},
				upstreamCtx,
				upstreamCancel,
				"gpt-5.4",
				time.Second,
				responsesPrecommitMaxPeekBytes,
				"",
				h.lifecycleStreamHooks(ctx, lifecycleBody.canceledAtFailure, func() {
					h.WriteShutdownServiceUnavailable(tracked, r)
				}),
			)

			status := tracked.status
			if status == 0 {
				status = http.StatusOK
			}
			statsStatus := status
			if failure := summary.FailureStatus(); failure != 0 {
				statsStatus = failure
			}
			h.RecordRequest(summary, statsStatus, "responses-precommit-test", time.Millisecond)
			resultCh <- handlerResult{status: status, summary: summary}
		}))
		t.Cleanup(downstream.Close)

		requestCtx, cancelRequest := context.WithCancel(context.Background())
		t.Cleanup(cancelRequest)
		req, err := http.NewRequestWithContext(requestCtx, http.MethodPost, downstream.URL, strings.NewReader(`{"stream":true}`))
		if err != nil {
			t.Fatalf("NewRequestWithContext() error = %v", err)
		}
		req.Header.Set("Content-Type", "application/json")

		type clientResult struct {
			resp *http.Response
			err  error
		}
		clientDone := make(chan clientResult, 1)
		go func() {
			resp, err := downstream.Client().Do(req)
			clientDone <- clientResult{resp: resp, err: err}
		}()

		var control requestControl
		select {
		case control = <-controlCh:
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for precommit request setup")
		}
		select {
		case <-control.body.readStarted:
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for prepared stream read")
		}

		var client clientResult
		clientFinished := false
		switch mode {
		case "deadline":
		case "upstream_cancel":
			control.cancel()
		case "shutdown":
			h.BeginShutdown()
		case "client_cancel":
			cancelRequest()
			select {
			case client = <-clientDone:
				clientFinished = true
			case <-time.After(time.Second):
				t.Fatal("timed out waiting for HTTP client cancellation")
			}
			control.cancelInbound()
		default:
			t.Fatalf("unknown mode %q", mode)
		}

		if !clientFinished {
			select {
			case client = <-clientDone:
			case <-time.After(time.Second):
				t.Fatal("timed out waiting for HTTP client result")
			}
		}
		var result handlerResult
		select {
		case result = <-resultCh:
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for HTTP handler result")
		}
		return client.resp, result, h.stats.snapshot(), logs.String(), client.err
	}

	t.Run("upstream deadline", func(t *testing.T) {
		resp, result, stats, logs, err := run(t, "deadline")
		if err != nil {
			t.Fatalf("HTTP request error = %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusGatewayTimeout || result.status != http.StatusGatewayTimeout {
			t.Fatalf("status = client:%d handler:%d, want 504; body=%s", resp.StatusCode, result.status, body)
		}
		if !strings.Contains(resp.Header.Get("Content-Type"), "application/json") || !bytes.Contains(body, []byte(`"type":"server_error"`)) {
			t.Fatalf("gateway-timeout response is not an OpenAI JSON error: headers=%v body=%s", resp.Header, body)
		}
		if result.summary.StatsSuppressed() || result.summary.FailureStatus() != http.StatusGatewayTimeout {
			t.Fatalf("deadline accounting = suppressed:%v failure:%d, want false/504", result.summary.StatsSuppressed(), result.summary.FailureStatus())
		}
		if stats.Totals.Requests != 1 || stats.Totals.Errors != 1 || !statsHasStatusCode(stats, http.StatusGatewayTimeout, 1) {
			t.Fatalf("deadline stats = requests:%d errors:%d status_codes:%v, want 1/1 with 504", stats.Totals.Requests, stats.Totals.Errors, stats.StatusCodes)
		}
		if !strings.Contains(logs, `"msg":"upstream request failed"`) || !strings.Contains(logs, `"status":504`) || !strings.Contains(logs, `"endpoint":"responses_precommit"`) {
			t.Fatalf("deadline failure log missing status/endpoint: %s", logs)
		}
	})

	t.Run("ordinary upstream cancellation", func(t *testing.T) {
		resp, result, stats, logs, err := run(t, "upstream_cancel")
		if err != nil {
			t.Fatalf("HTTP request error = %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusBadGateway || result.status != http.StatusBadGateway {
			body, _ := io.ReadAll(resp.Body)
			t.Fatalf("status = client:%d handler:%d, want 502; body=%s", resp.StatusCode, result.status, body)
		}
		if result.summary.StatsSuppressed() || result.summary.FailureStatus() != http.StatusBadGateway {
			t.Fatalf("upstream-cancel accounting = suppressed:%v failure:%d, want false/502", result.summary.StatsSuppressed(), result.summary.FailureStatus())
		}
		if stats.Totals.Requests != 1 || stats.Totals.Errors != 1 || !statsHasStatusCode(stats, http.StatusBadGateway, 1) {
			t.Fatalf("upstream-cancel stats = requests:%d errors:%d status_codes:%v, want 1/1 with 502", stats.Totals.Requests, stats.Totals.Errors, stats.StatusCodes)
		}
		if !strings.Contains(logs, `"msg":"upstream request failed"`) || !strings.Contains(logs, `"status":502`) {
			t.Fatalf("upstream-cancel failure log missing 502: %s", logs)
		}
	})

	t.Run("lifecycle shutdown", func(t *testing.T) {
		resp, result, stats, logs, err := run(t, "shutdown")
		if err != nil {
			t.Fatalf("HTTP request error = %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusServiceUnavailable || result.status != http.StatusServiceUnavailable {
			body, _ := io.ReadAll(resp.Body)
			t.Fatalf("status = client:%d handler:%d, want 503; body=%s", resp.StatusCode, result.status, body)
		}
		if !result.summary.StatsSuppressed() || result.summary.FailureStatus() != 0 {
			t.Fatalf("shutdown accounting = suppressed:%v failure:%d, want true/0", result.summary.StatsSuppressed(), result.summary.FailureStatus())
		}
		if stats.Totals.Requests != 0 || stats.Totals.Errors != 0 {
			t.Fatalf("shutdown stats = requests:%d errors:%d, want 0/0", stats.Totals.Requests, stats.Totals.Errors)
		}
		if strings.Contains(logs, `"msg":"upstream request failed"`) {
			t.Fatalf("shutdown emitted provider failure log: %s", logs)
		}
	})

	t.Run("inbound client cancellation", func(t *testing.T) {
		resp, result, stats, logs, err := run(t, "client_cancel")
		if resp != nil {
			_ = resp.Body.Close()
			t.Fatalf("client cancellation unexpectedly received HTTP %d", resp.StatusCode)
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("HTTP request error = %v, want context.Canceled", err)
		}
		if result.summary.StatsSuppressed() || result.summary.FailureStatus() != 0 {
			t.Fatalf("client-cancel accounting = suppressed:%v failure:%d, want false/0", result.summary.StatsSuppressed(), result.summary.FailureStatus())
		}
		if stats.Totals.Errors != 0 {
			t.Fatalf("client cancellation provider errors = %d, want 0", stats.Totals.Errors)
		}
		if strings.Contains(logs, `"msg":"upstream request failed"`) {
			t.Fatalf("client cancellation emitted provider failure log: %s", logs)
		}
	})
}

type precommitStatusResponseWriter struct {
	http.ResponseWriter
	status int
}

func (w *precommitStatusResponseWriter) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *precommitStatusResponseWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(p)
}

func (w *precommitStatusResponseWriter) Flush() {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

type precommitBlockingReadCloser struct {
	readStarted chan struct{}
	closed      chan struct{}
	startOnce   sync.Once
	closeOnce   sync.Once
}

func newPrecommitBlockingReadCloser() *precommitBlockingReadCloser {
	return &precommitBlockingReadCloser{
		readStarted: make(chan struct{}),
		closed:      make(chan struct{}),
	}
}

func (b *precommitBlockingReadCloser) Read([]byte) (int, error) {
	b.startOnce.Do(func() { close(b.readStarted) })
	<-b.closed
	return 0, context.Canceled
}

func (b *precommitBlockingReadCloser) Close() error {
	b.closeOnce.Do(func() { close(b.closed) })
	return nil
}

func statsHasStatusCode(stats statsSnapshot, status int, count int64) bool {
	want := strconv.Itoa(status)
	for _, row := range stats.StatusCodes {
		if row.Label == want && row.Count == count {
			return true
		}
	}
	return false
}

type lifecyclePeekBlockBody struct {
	ctx       context.Context
	prefix    *strings.Reader
	blocked   chan struct{}
	blockOnce sync.Once
	onBlocked func()
}

func newLifecyclePeekBlockBody(ctx context.Context, prefix string) *lifecyclePeekBlockBody {
	return &lifecyclePeekBlockBody{ctx: ctx, prefix: strings.NewReader(prefix), blocked: make(chan struct{})}
}

func (b *lifecyclePeekBlockBody) Read(p []byte) (int, error) {
	if b.prefix.Len() > 0 {
		return b.prefix.Read(p)
	}
	b.blockOnce.Do(func() { close(b.blocked) })
	if b.onBlocked != nil {
		b.onBlocked()
	}
	<-b.ctx.Done()
	return 0, context.Canceled
}

func (b *lifecyclePeekBlockBody) Close() error { return nil }

func TestResponsesPeekPumpObservesTerminalAfterCommittedWriterBlocks(t *testing.T) {
	completed := "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp-observe-only\",\"usage\":{\"input_tokens\":4,\"output_tokens\":1,\"total_tokens\":5}}}\n\n"
	body := newGatedResponsesFailureBody(completed, nil)
	pr, pw := io.Pipe()
	defer func() { _ = pr.Close() }()
	peekDone := make(chan peekResult, 1)
	peekState := newResponsesPeekState()
	commitCh := make(chan struct{})
	abortCh := make(chan struct{})
	observeOnlyCh := make(chan struct{})
	go runResponsesPeekPump(body, pw, http.Header{}, peekDone, peekState, commitCh, abortCh, observeOnlyCh, responsesPrecommitMaxPeekBytes)

	select {
	case result := <-peekDone:
		if result.terminal != nil {
			t.Fatalf("initial peek unexpectedly terminal: %+v", result)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for initial response.created peek")
	}
	close(commitCh)
	close(observeOnlyCh)
	body.releaseSecond()

	select {
	case <-peekState.terminalDone:
		terminal, ok := peekState.terminalResult()
		if !ok || terminal.terminal == nil || terminal.terminal.Type != "response.completed" {
			t.Fatalf("terminal result = %+v, want response.completed", terminal)
		}
		if got := terminal.terminal.Response.Usage.TotalTokens; got != 5 {
			t.Fatalf("terminal usage total = %d, want 5", got)
		}
	case <-time.After(time.Second):
		t.Fatal("terminal was not observed after committed pipe writer blocked")
	}
	close(abortCh)
}

func TestResponsesTerminalObserverHandlesBoundedCompletedAndRejectsOversizedFragments(t *testing.T) {
	for _, tt := range []struct {
		name         string
		outputSize   int
		total        int
		wantTerminal bool
	}{
		{name: "large valid terminal", outputSize: 2 << 20, total: 17, wantTerminal: true},
		{name: "oversized fragment reconstruction is not authoritative", outputSize: openAIStreamScannerMaxBuffer + 4096, total: 23},
	} {
		t.Run(tt.name, func(t *testing.T) {
			state := newResponsesPeekState()
			observer := newResponsesTerminalObserver(nil, state)
			payload := fmt.Sprintf(`{"type":"response.completed","response":{"id":"resp-large","output":"%s","usage":{"input_tokens":%d,"output_tokens":1,"total_tokens":%d}}}`, strings.Repeat("x", tt.outputSize), tt.total-1, tt.total)
			stream := []byte("event: response.completed\ndata: " + payload + "\n\n")
			for len(stream) > 0 {
				n := min(len(stream), responsesPeekReadChunkSize)
				observer.Write(stream[:n])
				stream = stream[n:]
			}

			terminal, ok := state.terminalResult()
			if !tt.wantTerminal {
				if ok {
					t.Fatalf("terminal = %+v, want no authoritative oversized fragment result", terminal)
				}
				return
			}
			if !ok || terminal.terminal == nil || terminal.terminal.Type != "response.completed" {
				t.Fatalf("terminal = %+v, want response.completed", terminal)
			}
			if got := terminal.terminal.Response.ID; got != "resp-large" {
				t.Fatalf("terminal response id = %q, want resp-large", got)
			}
			if got := terminal.terminal.Response.Usage.TotalTokens; got != tt.total {
				t.Fatalf("terminal total tokens = %d, want %d", got, tt.total)
			}
		})
	}
}

func TestResponsesTerminalObserverFinalizesTerminalAtEOFWithoutDelimiter(t *testing.T) {
	state := newResponsesPeekState()
	observer := newResponsesTerminalObserver(nil, state)
	observer.Write([]byte("event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp-eof\",\"usage\":{\"input_tokens\":2,\"output_tokens\":1,\"total_tokens\":3}}}"))
	observer.FinalizeEOF()

	terminal, ok := state.terminalResult()
	if !ok || terminal.terminal == nil || terminal.terminal.Type != "response.completed" {
		t.Fatalf("terminal = %+v, want response.completed", terminal)
	}
	if got := terminal.terminal.Response.Usage.TotalTokens; got != 3 {
		t.Fatalf("terminal total tokens = %d, want 3", got)
	}
}

func TestResponsesTerminalObserverFirstTerminalWinsAndInfersEventType(t *testing.T) {
	state := newResponsesPeekState()
	observer := newResponsesTerminalObserver(nil, state)
	observer.Write([]byte("event: response.completed\ndata: {\"response\":{\"id\":\"resp-first\",\"usage\":{\"input_tokens\":3,\"output_tokens\":1,\"total_tokens\":4}}}\n\n"))
	observer.Write([]byte("event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"too_many_requests\",\"message\":\"late\"}}}\n\n"))

	terminal, ok := state.terminalResult()
	if !ok || terminal.terminal == nil {
		t.Fatal("terminal result missing")
	}
	if terminal.terminal.Type != "response.completed" {
		t.Fatalf("terminal type = %q, want inferred response.completed", terminal.terminal.Type)
	}
	if terminal.decision != responsesPeekDecisionPassthrough || terminal.terminal.Response.Usage.TotalTokens != 4 {
		t.Fatalf("terminal result = %+v, want first completed outcome", terminal)
	}
}

func TestPrepareResponsesStreamPreservesTerminalWhenInboundCancellationWins(t *testing.T) {
	stream := "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp-cancel-race\",\"usage\":{\"input_tokens\":2,\"output_tokens\":1,\"total_tokens\":3}}}\n\n"
	for i := 0; i < 20; i++ {
		waitCtx, cancelWait := context.WithCancel(context.Background())
		cancelWait()
		resp, result, _, err := prepareResponsesStreamAttemptWithGrace(nil, waitCtx, context.Background(), 100*time.Millisecond, func() (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(stream)),
			}, nil
		})
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		if err != nil || result == nil || result.terminal == nil || result.terminal.Type != "response.completed" {
			t.Fatalf("iteration %d result = resp:%v result:%+v err:%v, want completed terminal", i, resp != nil, result, err)
		}
	}
}

func TestResponsesTerminalObserverDoesNotClassifyOversizedFailureFragments(t *testing.T) {
	state := newResponsesPeekState()
	observer := newResponsesTerminalObserver(nil, state)
	payload := fmt.Sprintf(`{"type":"response.failed","response":{"id":"resp-large-failure","output":"%s","error":{"type":"server_error","code":"too_many_requests","message":"slow down"},"usage":{"input_tokens":9,"output_tokens":2,"total_tokens":11}}}`, strings.Repeat("x", openAIStreamScannerMaxBuffer+4096))
	stream := []byte("event: response.failed\r\ndata: " + payload + "\r\n\r\n")
	for len(stream) > 0 {
		n := min(len(stream), responsesPeekReadChunkSize)
		observer.Write(stream[:n])
		stream = stream[n:]
	}
	if terminal, ok := state.terminalResult(); ok {
		t.Fatalf("terminal = %+v, want no authoritative oversized fragment result", terminal)
	}
}

func TestPrepareResponsesStreamPropagatesSalvagedTerminalWithoutResponse(t *testing.T) {
	stream := "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp-wrapper-cancel\",\"usage\":{\"input_tokens\":2,\"output_tokens\":1,\"total_tokens\":3}}}\n\n"
	sawNilResponse := false
	for i := 0; i < 20; i++ {
		waitCtx, cancelWait := context.WithCancel(context.Background())
		cancelWait()
		h := &ProxyHandler{log: logger.NewWithWriter(logger.LevelError, io.Discard)}
		resp, result, _, err := h.prepareResponsesStreamWithGrace(waitCtx, context.Background(), "gpt-5.4", 100*time.Millisecond, func() (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(stream)),
			}, nil
		})
		if resp == nil {
			sawNilResponse = true
		} else if resp.Body != nil {
			_ = resp.Body.Close()
		}
		if err != nil || result == nil || result.terminal == nil || result.terminal.Type != "response.completed" {
			t.Fatalf("iteration %d result = resp:%v result:%+v err:%v, want propagated completed terminal", i, resp != nil, result, err)
		}
	}
	if !sawNilResponse {
		t.Fatal("test never exercised the salvaged-terminal path with a nil response")
	}
}

type delayedResponsesOutcomeReadCloser struct {
	steps []responsesOutcomeReadStep
	index int
	delay time.Duration
}

type responsesOutcomeReadStep struct {
	data string
	err  error
}

func (r *delayedResponsesOutcomeReadCloser) Read(p []byte) (int, error) {
	if r.index >= len(r.steps) {
		return 0, io.EOF
	}
	if r.delay > 0 {
		time.Sleep(r.delay)
	}
	step := r.steps[r.index]
	r.index++
	return copy(p, step.data), step.err
}

func (r *delayedResponsesOutcomeReadCloser) Close() error { return nil }

func TestPrepareResponsesStreamAttemptPreservesIndependentReadOutcomeOverCancellation(t *testing.T) {
	resetErr := errors.New("upstream reset")
	for _, tt := range []struct {
		name        string
		steps       []responsesOutcomeReadStep
		wantBody    string
		wantReadErr error
	}{
		{name: "EOF without bytes", steps: []responsesOutcomeReadStep{{err: io.EOF}}},
		{name: "EOF with same-read bytes", steps: []responsesOutcomeReadStep{{data: ": keepalive\n\n", err: io.EOF}}, wantBody: ": keepalive\n\n"},
		{name: "reset without bytes", steps: []responsesOutcomeReadStep{{err: resetErr}}, wantReadErr: resetErr},
		{name: "reset after separate bytes", steps: []responsesOutcomeReadStep{{data: ": keepalive\n\n"}, {err: resetErr}}, wantBody: ": keepalive\n\n", wantReadErr: resetErr},
	} {
		t.Run(tt.name, func(t *testing.T) {
			waitCtx, cancelWait := context.WithCancel(context.Background())
			cancelWait()
			resp, result, _, err := prepareResponsesStreamAttempt(waitCtx, context.Background(), func() (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body: &delayedResponsesOutcomeReadCloser{
						steps: tt.steps,
						delay: time.Millisecond,
					},
				}, nil
			})
			if err != nil {
				t.Fatalf("prepareResponsesStreamAttempt() error = %v, want preserved response", err)
			}
			if result != nil {
				t.Fatalf("result = %+v, want no terminal result", result)
			}
			if resp == nil || resp.Body == nil {
				t.Fatal("response body missing after independent read outcome")
			}
			body, readErr := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if string(body) != tt.wantBody {
				t.Fatalf("body = %q, want %q", body, tt.wantBody)
			}
			if !errors.Is(readErr, tt.wantReadErr) {
				t.Fatalf("read error = %v, want %v", readErr, tt.wantReadErr)
			}
		})
	}
}

func TestResponsesTerminalObserverDoesNotFinalizeTruncatedOversizedTerminalAtEOF(t *testing.T) {
	state := newResponsesPeekState()
	observer := newResponsesTerminalObserver(nil, state)
	payload := fmt.Sprintf(`{"type":"response.completed","response":{"id":"resp-truncated-large","output":"%s","usage":{"input_tokens":7,"output_tokens":2,"total_tokens":9}}}`, strings.Repeat("x", openAIStreamScannerMaxBuffer+4096))
	observer.Write([]byte("event: response.completed\ndata: " + payload + "\n"))
	observer.FinalizeEOF()

	if terminal, ok := state.terminalResult(); ok {
		t.Fatalf("terminal = %+v, want no authoritative terminal without explicit SSE boundary", terminal)
	}
	if usage, ok := state.recoveredUsageResult(); !ok || usage.TotalTokens != 9 {
		t.Fatalf("recovered usage = %+v ok=%v, want terminal usage 9 at EOF", usage, ok)
	}
	if len(observer.line) > openAIStreamScannerMaxBuffer || len(observer.data) > openAIStreamScannerMaxBuffer || len(observer.usageTail) > responsesFailureTapOverflowTail {
		t.Fatalf("observer retained unbounded state: line=%d data=%d tail=%d", len(observer.line), len(observer.data), len(observer.usageTail))
	}
}

func TestResponsesTerminalObserverDoesNotClassifyOversizedDataOnlyFragments(t *testing.T) {
	for _, typeName := range []string{"response.completed", "response.failed", "response.incomplete"} {
		t.Run(typeName, func(t *testing.T) {
			state := newResponsesPeekState()
			observer := newResponsesTerminalObserver(nil, state)
			payload := fmt.Sprintf(`{"type":%q,"response":{"id":"resp-data-only","output":"%s","usage":{"input_tokens":8,"output_tokens":3,"total_tokens":11}}}`, typeName, strings.Repeat("x", openAIStreamScannerMaxBuffer+4096))
			stream := []byte("data: " + payload + "\r\n\r\n")
			for len(stream) > 0 {
				n := min(len(stream), responsesPeekReadChunkSize)
				observer.Write(stream[:n])
				stream = stream[n:]
			}
			if terminal, ok := state.terminalResult(); ok {
				t.Fatalf("terminal = %+v, want no authoritative oversized fragment result", terminal)
			}
		})
	}
}

func TestResponsesSSEBoundaryEndAcrossAllChunkSplits(t *testing.T) {
	for _, boundary := range []string{"\n\n", "\n\r\n", "\r\n\n", "\r\n\r\n"} {
		for split := 0; split <= len(boundary); split++ {
			t.Run(fmt.Sprintf("%q/split-%d", boundary, split), func(t *testing.T) {
				tail := []byte("payload")
				seen := false
				for _, chunk := range [][]byte{[]byte(boundary[:split]), []byte(boundary[split:])} {
					if len(chunk) == 0 {
						continue
					}
					combined := append(append([]byte(nil), trailingBytes(tail, 3)...), chunk...)
					if responsesSSEBoundaryEnd(combined) > 0 {
						seen = true
						break
					}
					tail = trailingBytes(combined, 3)
				}
				if !seen {
					t.Fatalf("boundary %q was not detected across split %d", boundary, split)
				}
			})
		}
	}
}

func TestExtractResponsesTerminalTypeIgnoresEscapedNestedText(t *testing.T) {
	buf := []byte(`data: {"type":"response.output_item.done","item":{"text":"quoted \\"type\\":\\"response.failed\\" text"}}`)
	if got := extractResponsesTerminalType(buf); got != "" {
		t.Fatalf("terminal type = %q, want none from escaped output text", got)
	}
	buf = []byte("data: {\"response\":{}, \"type\" : \"response.incomplete\"}")
	if got := extractResponsesTerminalType(buf); got != "response.incomplete" {
		t.Fatalf("terminal type = %q, want response.incomplete", got)
	}
}

func TestStreamResponsesPipeHandlesOversizedTerminalFraming(t *testing.T) {
	payload := fmt.Sprintf(`{"type":"response.completed","response":{"id":"resp-http-truncated","output":"%s","usage":{"input_tokens":7,"output_tokens":2,"total_tokens":9}}}`, strings.Repeat("x", responsesFailureTapMaxBuffer+4096))
	for _, tt := range []struct {
		name        string
		delimiter   string
		wantFailure int
	}{
		{name: "EOF without boundary", delimiter: "\n", wantFailure: http.StatusBadGateway},
		{name: "explicit SSE boundary", delimiter: "\n\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			wire := "data: " + payload + tt.delimiter
			ctx, summary := WithRequestSummary(context.Background())
			recorder := httptest.NewRecorder()
			streamResponsesPipeWithFailureLog(ctx, &ProxyHandler{log: logger.NewWithWriter(logger.LevelError, io.Discard)}, recorder, strings.NewReader(wire), nil, nil, "")

			if got := summary.FailureStatus(); got != tt.wantFailure {
				t.Fatalf("FailureStatus = %d, want %d", got, tt.wantFailure)
			}
			usage := readSummaryForStats(summary)
			if usage.prompt != 7 || usage.completion != 2 || usage.total != 9 {
				t.Fatalf("usage = prompt:%d completion:%d total:%d, want retained 7/2/9", usage.prompt, usage.completion, usage.total)
			}
			if got := recorder.Body.String(); got != wire {
				t.Fatalf("forwarded body changed: got %d bytes, want %d", len(got), len(wire))
			}
		})
	}
}

func TestResponsesPreparedBodyTerminalResultReturnsWhenReadOutcomeEnds(t *testing.T) {
	state := newResponsesPeekState()
	state.publishOutcome(responsesPeekReadOutcome{err: io.EOF})
	observed := false
	body := &responsesPreparedBody{
		peekState: state,
		observeOnlyFn: func() {
			observed = true
		},
	}
	start := time.Now()
	if terminal, ok := body.terminalResultWithin(500 * time.Millisecond); ok {
		t.Fatalf("unexpected terminal result: %+v", terminal)
	}
	if !observed {
		t.Fatal("terminal observation did not switch the reader to observe-only mode")
	}
	if elapsed := time.Since(start); elapsed > 50*time.Millisecond {
		t.Fatalf("known EOF waited for terminal grace: %v", elapsed)
	}
}

func TestPrepareResponsesStreamAttemptCommitsUpstreamCanceledTerminal(t *testing.T) {

	streamCtx, cancelStream := context.WithCancel(context.Background())
	cancelStream()
	stream := "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp-upstream-cancel\",\"output\":[{\"type\":\"message\"}],\"usage\":{\"input_tokens\":2,\"output_tokens\":1,\"total_tokens\":3}}}\n\n"
	resp, result, _, err := prepareResponsesStreamAttemptWithGrace(nil, context.Background(), streamCtx, 100*time.Millisecond, func() (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body: &delayedResponsesOutcomeReadCloser{
				steps: []responsesOutcomeReadStep{{data: stream, err: io.EOF}},
				delay: 50 * time.Millisecond,
			},
		}, nil
	})
	if err != nil {
		t.Fatalf("prepareResponsesStreamAttempt error = %v", err)
	}
	if resp == nil || resp.Body == nil {
		t.Fatal("upstream-canceled terminal did not retain the prepared response")
	}
	defer func() { _ = resp.Body.Close() }()
	if result == nil || result.terminal == nil || result.terminal.Type != "response.completed" {
		t.Fatalf("terminal result = %+v, want response.completed", result)
	}
	body, readErr := io.ReadAll(resp.Body)
	if readErr != nil {
		t.Fatalf("read committed terminal body: %v", readErr)
	}
	if string(body) != stream {
		t.Fatalf("committed terminal body changed: got %q want %q", body, stream)
	}
}

func TestResponsesFailureTapResumesAfterOversizedNonterminalEvent(t *testing.T) {
	oversized := fmt.Sprintf("event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"message\",\"text\":\"%s\"}}\n\n", strings.Repeat("x", responsesFailureTapMaxBuffer+4096))
	completed := "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp-after-oversize\",\"usage\":{\"input_tokens\":2,\"output_tokens\":1,\"total_tokens\":3}}}\n\n"
	wire := oversized + completed
	ctx, summary := WithRequestSummary(context.Background())
	recorder := httptest.NewRecorder()
	streamResponsesPipeWithFailureLog(ctx, &ProxyHandler{log: logger.NewWithWriter(logger.LevelError, io.Discard)}, recorder, strings.NewReader(wire), nil, nil, "")

	if got := summary.FailureStatus(); got != 0 {
		t.Fatalf("FailureStatus = %d, want successful terminal after oversized nonterminal", got)
	}
	usage := readSummaryForStats(summary)
	if usage.total != 3 {
		t.Fatalf("total usage = %d, want 3 from final completed event", usage.total)
	}
	if recorder.Body.String() != wire {
		t.Fatal("forwarded stream changed")
	}
}

func TestResponsesFailureTapParsesNearLimitTerminalBeforeFollowingEvent(t *testing.T) {
	prefix := `event: response.completed
data: {"type":"response.completed","response":{"id":"resp-near-limit","output":"`
	suffix := `","usage":{"input_tokens":5,"output_tokens":2,"total_tokens":7}}}

`
	outputBytes := responsesFailureTapMaxBuffer - len(prefix) - len(suffix) - 1
	if outputBytes <= 0 {
		t.Fatal("invalid near-limit test sizing")
	}
	completed := prefix + strings.Repeat("x", outputBytes) + suffix
	if len(completed) >= responsesFailureTapMaxBuffer {
		t.Fatalf("completed event bytes = %d, want below %d", len(completed), responsesFailureTapMaxBuffer)
	}
	wire := completed + "data: [DONE]\n\n"
	if len(wire) <= responsesFailureTapMaxBuffer {
		t.Fatalf("combined wire bytes = %d, want above %d", len(wire), responsesFailureTapMaxBuffer)
	}

	ctx, summary := WithRequestSummary(context.Background())
	recorder := httptest.NewRecorder()
	streamResponsesPipeWithFailureLog(ctx, &ProxyHandler{log: logger.NewWithWriter(logger.LevelError, io.Discard)}, recorder, strings.NewReader(wire), nil, nil, "")
	if got := summary.FailureStatus(); got != 0 {
		t.Fatalf("FailureStatus = %d, want near-limit completed event to remain successful", got)
	}
	usage := readSummaryForStats(summary)
	if usage.prompt != 5 || usage.completion != 2 || usage.total != 7 {
		t.Fatalf("usage = prompt:%d completion:%d total:%d, want 5/2/7", usage.prompt, usage.completion, usage.total)
	}
	if recorder.Body.String() != wire {
		t.Fatal("forwarded near-limit stream changed")
	}
}

func TestResponsesTerminalObserverIgnoresOversizedNonterminalUsage(t *testing.T) {
	state := newResponsesPeekState()
	observer := newResponsesTerminalObserver(nil, state)
	payload := fmt.Sprintf(`{"type":"response.output_item.done","item":{"type":"message","output":"%s","usage":{"input_tokens":900,"output_tokens":80,"total_tokens":980}}}`, strings.Repeat("x", openAIStreamScannerMaxBuffer+4096))
	stream := []byte("event: response.output_item.done\ndata: " + payload + "\n\n")
	for len(stream) > 0 {
		n := min(len(stream), responsesPeekReadChunkSize)
		observer.Write(stream[:n])
		stream = stream[n:]
	}
	if terminal, ok := state.terminalResult(); ok {
		t.Fatalf("terminal = %+v, want no terminal from output_item.done", terminal)
	}
	if usage, ok := state.recoveredUsageResult(); ok {
		t.Fatalf("recovered usage = %+v, want none from nonterminal event", usage)
	}
}

func TestResponsesTerminalObserverDoesNotRecoverUsageFromNonterminalOverflow(t *testing.T) {
	state := newResponsesPeekState()
	observer := newResponsesTerminalObserver(nil, state)
	payload := fmt.Sprintf(`{"type":"response.output_item.done","item":{"type":"message","content":"%s","usage":{"input_tokens":99,"output_tokens":1,"total_tokens":100}}}`, strings.Repeat("x", openAIStreamScannerMaxBuffer+4096))
	stream := []byte("event: response.output_item.done\ndata: " + payload + "\n\n")
	for len(stream) > 0 {
		n := min(len(stream), responsesPeekReadChunkSize)
		observer.Write(stream[:n])
		stream = stream[n:]
	}
	if usage, ok := state.recoveredUsageResult(); ok {
		t.Fatalf("nonterminal overflow recovered usage %+v", usage)
	}
	if terminal, ok := state.terminalResult(); ok {
		t.Fatalf("nonterminal overflow published terminal %+v", terminal)
	}
}

func TestClassifyResponsesPeekMessage_IncompleteIsTerminalWithoutFailure(t *testing.T) {
	result := classifyResponsesPeekMessage(responsesSSEMessage{
		event:    "response.incomplete",
		data:     `{"type":"response.incomplete","response":{"id":"resp-incomplete","incomplete_details":{"reason":"max_output_tokens"}}}`,
		semantic: true,
	}, nil)

	if result.decision != responsesPeekDecisionPassthrough {
		t.Fatalf("decision = %v, want passthrough", result.decision)
	}
	if result.terminal == nil || result.terminal.Type != "response.incomplete" {
		t.Fatalf("terminal = %+v, want response.incomplete", result.terminal)
	}
	if result.failure != nil {
		t.Fatalf("failure = %+v, want nil for a resumable incomplete terminal", result.failure)
	}
}

func TestResponsesPreparedStreamCanDisableTerminalObservation(t *testing.T) {
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader("event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp-http\"}}\n\n")),
	}
	prepared := newResponsesPreparedStream(resp, responsesPrecommitMaxPeekBytes, false)
	if prepared.peekState.observeTerminal {
		t.Fatal("HTTP prepared stream unexpectedly enabled terminal observation")
	}
	result, _, _, err := prepared.await(context.Background(), context.Background(), time.Second)
	if err != nil {
		t.Fatalf("prepared await error: %v", err)
	}
	if result.terminal == nil || result.terminal.Type != "response.completed" {
		t.Fatalf("precommit parser result = %+v, want completed decision", result)
	}
	committed := prepared.commitResponse()
	_, _ = io.Copy(io.Discard, committed.Body)
	_ = committed.Body.Close()
}

func TestResponsesTerminalObserverStopsAtDoneMarker(t *testing.T) {
	state := newResponsesPeekState()
	observer := newResponsesTerminalObserver(nil, state)
	observer.Write([]byte("data: [DONE]\n\nevent: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp-after-done\",\"usage\":{\"input_tokens\":9,\"output_tokens\":1,\"total_tokens\":10}}}\n\n"))
	if terminal, ok := state.terminalResult(); ok {
		t.Fatalf("terminal = %+v, want [DONE] to stop observation", terminal)
	}
	if usage, ok := state.recoveredUsageResult(); ok {
		t.Fatalf("recovered usage = %+v, want none after [DONE]", usage)
	}
}
